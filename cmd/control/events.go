package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/model"
)

const (
	eventUsage = `usage: control event emit TYPE [JSON|@file] [--node NAME] [--id ID]
       control event read NODE [--cursor C] [--type PATTERN]... [--limit N] [--max-age DURATION]
       control event follow [--node NAME]... [--type PATTERN]... [--cursor C] [--json]
       control event share NODE JSON|@file
       control event shares NODE
       control event unshare NODE ID
       control event subscribe NODE JSON|@file [--no-share]
         Stops if someone else changes the rule or its share meanwhile, or a
         node does not confirm a change, and prints what it saw of each. Repeat
         it only after looking at both.
       control event subscriptions NODE
       control event unsubscribe|pause|resume NODE ID`
	monitorUsage = `usage: control monitor set NODE JSON|@file
       control monitor list NODE
       control monitor remove|pause|resume NODE ID`
)

// eventCLI runs the event and monitor commands for the account client and for
// the vault frontend, which differ in routing, output and input.
type eventCLI struct {
	events client.Events
	// local addresses this host's own node.
	local    func() (client.Events, error)
	follow   func(context.Context, client.EventFollowQuery, bool) error
	print    func(any) error
	readJSON func(context.Context, string) (json.RawMessage, error)
}

func newEventCLI(c client.Client) eventCLI {
	return eventCLI{
		events: c.Events(),
		local:  func() (client.Events, error) { return c.LocalNode().Events(), nil },
		follow: func(ctx context.Context, q client.EventFollowQuery, asJSON bool) error {
			return followEvents(ctx, c, q, asJSON, os.Stdout, os.Stderr)
		},
		print:    func(value any) error { return printEventJSON(os.Stdout, value) },
		readJSON: func(_ context.Context, value string) (json.RawMessage, error) { return readJSON(value) },
	}
}

func (cli eventCLI) printed(value any, err error) error {
	if err != nil {
		return err
	}
	return cli.print(value)
}

// parseMixed accepts flags before, between and after positional arguments.
func parseMixed(f *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := f.Parse(args); err != nil {
			return nil, err
		}
		if f.NArg() == 0 {
			return positional, nil
		}
		positional = append(positional, f.Arg(0))
		args = f.Args()[1:]
	}
}

// eventFlags returns a flag set and a function that parses args and checks the
// number of positional ones.
func eventFlags(name, usage string) (*flag.FlagSet, func(args []string, minimum, maximum int) ([]string, error)) {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	return f, func(args []string, minimum, maximum int) ([]string, error) {
		positional, err := parseMixed(f, args)
		if err != nil {
			return nil, err
		}
		if len(positional) < minimum || len(positional) > maximum {
			return nil, errors.New(usage)
		}
		return positional, nil
	}
}

// appendTo collects the values of a repeatable flag.
func appendTo(values *[]string) func(string) error {
	return func(value string) error {
		if value == "" {
			return errors.New("must not be empty")
		}
		*values = append(*values, value)
		return nil
	}
}

func eventHelp(args []string, usage string) bool {
	if len(args) != 0 && args[0] != "help" && args[0] != "-h" && args[0] != "--help" {
		return false
	}
	fmt.Println(usage)
	return true
}

func (cli eventCLI) event(ctx context.Context, args []string) error {
	if eventHelp(args, eventUsage) {
		return nil
	}
	return eventCLIError(cli.eventCommand(ctx, args[0], args[1:]))
}

// eventCLIError makes text from other machines safe to print.
func eventCLIError(err error) error {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return printableError{err}
}

type printableError struct{ error }

func (e printableError) Error() string { return printable(e.error.Error()) }
func (e printableError) Unwrap() error { return e.error }

// printEventJSON writes indented JSON whose strings cannot control a terminal.
func printEventJSON(w io.Writer, value any) error {
	b, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	lines := strings.Split(string(b), "\n") // JSON strings contain no raw newline.
	for i, line := range lines {
		lines[i] = printable(line)
	}
	_, err = fmt.Fprintln(w, strings.Join(lines, "\n"))
	return err
}

func (cli eventCLI) eventCommand(ctx context.Context, command string, args []string) error {
	f, parse := eventFlags("event "+command, eventUsage)
	switch command {
	case "emit":
		return cli.emit(ctx, f, args, parse)
	case "read":
		cursor := f.String("cursor", "", "position returned by an earlier read; empty starts at the current position")
		var types []string
		f.Func("type", "event type, prefix.* or *; repeatable", appendTo(&types))
		limit := f.Int("limit", model.DefaultEventReadLimit, fmt.Sprintf("maximum events, 1..%d", model.MaxEventReadLimit))
		maxAge := f.Duration("max-age", 0, "read retained events up to this age, and skip older ones when a cursor is set")
		node, err := parse(args, 1, 1)
		if err != nil {
			return err
		}
		if *maxAge < 0 || *maxAge%time.Second != 0 || *limit < 1 {
			return errors.New("use a positive --limit and whole seconds for --max-age")
		}
		return cli.printed(cli.events.Read(ctx, node[0], model.EventReadRequest{
			Cursor: *cursor, Types: types, Limit: *limit, MaxAgeSeconds: int(*maxAge / time.Second),
		}))
	case "follow":
		var nodes, types []string
		f.Func("node", "machine name or stable ID; repeatable. Default is the whole fleet: up to 256 machines that offer events, without System companions", appendTo(&nodes))
		f.Func("type", "event type, prefix.* or *; repeatable", appendTo(&types))
		cursor := f.String("cursor", "", "position printed by an earlier follow; empty starts at the current position")
		asJSON := f.Bool("json", false, "print one JSON object per event, each with the cursor to continue after it")
		if _, err := parse(args, 0, 0); err != nil {
			return err
		}
		if cli.follow == nil {
			return errors.New("event follow is unavailable in vault mode: it holds a gateway session open; use event read")
		}
		return cli.follow(ctx, client.EventFollowQuery{Nodes: nodes, Types: types, Cursor: *cursor}, *asJSON)
	case "share":
		target, err := parse(args, 2, 2)
		if err != nil {
			return err
		}
		var share model.EventShare
		if err := cli.definition(ctx, target[1], &share); err != nil {
			return err
		}
		return cli.printed(cli.events.Share(ctx, target[0], share))
	case "subscribe":
		noShare := f.Bool("no-share", false, "do not share the types on the source, because they already are")
		target, err := parse(args, 2, 2)
		if err != nil {
			return err
		}
		var subscription model.EventSubscription
		if err := cli.definition(ctx, target[1], &subscription); err != nil {
			return err
		}
		return cli.rule(cli.events.Subscribe(ctx, client.EventSubscribeRequest{Node: target[0], Subscription: subscription, NoShare: *noShare}))
	case "shares", "subscriptions":
		target, err := parse(args, 1, 1)
		if err != nil {
			return err
		}
		if command == "shares" {
			return cli.printed(cli.events.Shares(ctx, target[0]))
		}
		return cli.printed(cli.events.Subscriptions(ctx, target[0]))
	case "unshare", "unsubscribe", "pause", "resume":
		target, err := parse(args, 2, 2)
		if err != nil {
			return err
		}
		switch command {
		case "unshare":
			return cli.printed(cli.events.Unshare(ctx, target[0], target[1]))
		case "unsubscribe":
			return cli.rule(cli.events.Unsubscribe(ctx, target[0], target[1]))
		}
		return cli.printed(cli.events.Pause(ctx, target[0], target[1], command == "pause"))
	}
	return errors.New(eventUsage)
}

func (cli eventCLI) monitor(ctx context.Context, args []string) error {
	if eventHelp(args, monitorUsage) {
		return nil
	}
	return eventCLIError(cli.monitorCommand(ctx, args))
}

func (cli eventCLI) monitorCommand(ctx context.Context, args []string) error {
	command := args[0]
	_, parse := eventFlags("monitor "+command, monitorUsage)
	count := 2
	switch command {
	case "list":
		count = 1
	case "set", "remove", "pause", "resume":
	default:
		return errors.New(monitorUsage)
	}
	target, err := parse(args[1:], count, count)
	if err != nil {
		return err
	}
	switch command {
	case "set":
		var monitor model.EventMonitor
		if err := cli.definition(ctx, target[1], &monitor); err != nil {
			return err
		}
		return cli.printed(cli.events.SetMonitor(ctx, target[0], monitor))
	case "list":
		return cli.printed(cli.events.Monitors(ctx, target[0]))
	case "remove":
		return cli.printed(cli.events.RemoveMonitor(ctx, target[0], target[1]))
	}
	return cli.printed(cli.events.PauseMonitor(ctx, target[0], target[1], command == "pause"))
}

// definition refuses unknown fields: a misspelled limit in a standing rule
// must not silently take its default.
func (cli eventCLI) definition(ctx context.Context, value string, rule any) error {
	raw, err := cli.readJSON(ctx, value)
	if err != nil {
		return err
	}
	if err := model.DecodeParams(raw, rule); err != nil {
		return fmt.Errorf("invalid definition; nothing was sent: %w", err)
	}
	return nil
}

func (cli eventCLI) emit(ctx context.Context, f *flag.FlagSet, args []string, parse func([]string, int, int) ([]string, error)) error {
	node := f.String("node", "", "record the event on this machine instead of this host's own node")
	id := f.String("id", "", "event ID; a repeat returns the stored event only while the node still retains it, and is a new event after that")
	values, err := parse(args, 1, 2)
	if err != nil {
		return err
	}
	q := model.EventEmitRequest{Type: values[0], ID: *id}
	if q.Hops, err = eventHops(os.Getenv(model.EventHopsEnv)); err != nil {
		return err
	}
	if len(values) == 2 {
		if q.Data, err = cli.readJSON(ctx, values[1]); err != nil {
			return err
		}
	}
	events := cli.events
	if *node == "" {
		if events, err = cli.local(); err != nil {
			return err
		}
	}
	return cli.printed(events.Emit(ctx, *node, q))
}

// eventHops reads how deep in a chain of events this command runs. Ignoring an
// unreadable value would turn off the guard against event loops.
func eventHops(value string) (int, error) {
	if value == "" {
		return 0, nil
	}
	hops, err := strconv.Atoi(value)
	if err != nil || hops < 0 {
		return 0, fmt.Errorf("%s must be a number set by a subscription; no event was emitted", model.EventHopsEnv)
	}
	return hops, nil
}

// rule prints what is known about a subscription and its shares, also when the
// request failed: after a lost reply nothing else tells which share to look at.
func (cli eventCLI) rule(report client.EventSubscriptionReport, err error) error {
	if report.ID == "" {
		return err
	}
	if printErr := cli.print(report); printErr != nil {
		return errors.Join(err, printErr)
	}
	if err == nil && report.Incomplete() {
		return errors.New("a share still grants more than it should; see its detail")
	}
	return err
}

// followEvents prints one line per event until interrupted. Everything else,
// including the position to continue from, goes to stderr.
func followEvents(ctx context.Context, c client.Client, q client.EventFollowQuery, asJSON bool, stdout, stderr io.Writer) error {
	cursor, err := c.EventsFollow(ctx, q, func(u client.EventUpdate) error {
		name := u.NodeName
		if name == "" {
			name = u.NodeID
		}
		switch u.Kind {
		case client.EventsReady:
			if u.Coverage.Partial() {
				_, _ = fmt.Fprintln(stderr, "control:", u.Coverage)
			}
			if u.Truncated {
				_, _ = fmt.Fprintln(stderr, "control: some events after the given cursor may no longer be retained")
			}
		case client.EventsTruncated:
			_, _ = fmt.Fprintf(stderr, "control: %s may no longer have some events that were not read\n", printable(name))
		case client.EventsUnavailable:
			_, _ = fmt.Fprintf(stderr, "control: %s; retrying\n", printable(u.Err.Error()))
		case client.EventReceived:
			return printEvent(stdout, u, name, asJSON)
		}
		return nil
	})
	if client.ValidEventCursor(cursor) {
		_, _ = fmt.Fprintln(stderr, "cursor", cursor)
	}
	if ctx.Err() != nil {
		return nil // Interrupted, the ordinary way to stop.
	}
	return err
}

func printEvent(w io.Writer, u client.EventUpdate, name string, asJSON bool) error {
	if asJSON {
		_, err := fmt.Fprintln(w, printable(string(model.JSON(struct {
			client.PolledEvent
			Cursor string `json:"cursor"`
		}{client.PolledEvent{Event: u.Event, SourceName: u.NodeName, Epoch: u.Epoch}, u.Cursor()}))))
		return err
	}
	line := u.Event.Time.Local().Format("2006-01-02 15:04:05") + "  " + name + "  " + u.Event.Type
	if len(u.Event.Data) != 0 {
		line += "  " + string(u.Event.Data)
	}
	_, err := fmt.Fprintln(w, printable(line))
	return err
}

// printable escapes characters that could move the cursor or reorder text in a
// terminal. Event data is chosen by other machines. JSON allows such characters
// only inside strings, where the escape means the same.
func printable(text string) string {
	var b strings.Builder
	for _, r := range text {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			if r > 0xffff {
				r1, r2 := utf16.EncodeRune(r)
				fmt.Fprintf(&b, `\u%04x\u%04x`, r1, r2)
			} else {
				fmt.Fprintf(&b, `\u%04x`, r)
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
