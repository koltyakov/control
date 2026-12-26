package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/koltyakov/control/internal/client"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
)

func taskStartCLI(ctx context.Context, c client.Client, args []string) error {
	const usage = "usage: control task start NODE JSON|@file [--wait] [--spec] [--check]"
	if len(args) < 2 {
		return errors.New(usage)
	}
	f := flag.NewFlagSet("task start", flag.ContinueOnError)
	wait := f.Bool("wait", false, "wait for the task result after durable acceptance")
	includeSpec := f.Bool("spec", false, "include the submitted specification in the printed task")
	check := f.Bool("check", false, "report whether the node would accept the specification, without submitting it")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() == 0 {
		return errors.New(usage)
	}
	value := f.Arg(0)
	// Accept flags before or after the specification without interpreting JSON.
	if err := f.Parse(f.Args()[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New(usage)
	}
	b, err := readJSON(value)
	if err != nil {
		return err
	}
	spec, err := client.DecodeTaskSpec(b)
	if err != nil {
		return err
	}
	if *check {
		if *wait || *includeSpec {
			return errors.New("--check submits nothing and cannot be combined with --wait or --spec")
		}
		return checkTaskCLI(ctx, c, args[0], spec)
	}
	return submit(ctx, c, args[0], spec, *wait, *includeSpec)
}

// startTaskCall sends a generic tasks.start call as task start does: its ID is
// chosen and printed before sending, so a lost reply can be reconciled.
func startTaskCall(ctx context.Context, start func(context.Context, string, model.TaskSpec, any) (string, error), target string, params json.RawMessage, stderr io.Writer) (json.RawMessage, error) {
	spec, err := client.DecodeTaskSpec(params)
	if err != nil {
		return nil, err
	}
	if spec.ID == "" {
		spec.ID = identity.NewID()
	}
	if model.TaskIDPattern.MatchString(spec.ID) {
		_, _ = fmt.Fprintln(stderr, "task", spec.ID)
	}
	var result json.RawMessage
	_, err = start(ctx, target, spec, &result)
	return result, err
}

// checkTaskCLI prints the advisory preflight report. A failing check exits
// nonzero; nothing is submitted either way.
func checkTaskCLI(ctx context.Context, c client.Client, target string, spec model.TaskSpec) error {
	report, err := c.CheckTask(ctx, target, spec)
	if err != nil {
		return err
	}
	printJSON(report)
	if !report.OK {
		return errors.New("task check failed; nothing was submitted, and the report is advisory")
	}
	return nil
}

// execFailureStatus separates a failure of Control, a lost worker or a timeout
// from the command's own exit status. SSH uses the same value.
const execFailureStatus = 255

// execFailure ends exec --raw and --follow when there is no exit status to report.
type execFailure struct{ err error }

func (e execFailure) Error() string { return e.err.Error() }
func (e execFailure) Unwrap() error { return e.err }

// maxExecStdin leaves room for JSON escaping within the 8 MiB message limit.
const maxExecStdin = 1 << 20

func readExecStdin(r io.Reader) (string, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxExecStdin+1))
	if err != nil {
		return "", fmt.Errorf("read stdin: %w", err)
	}
	if len(b) > maxExecStdin {
		return "", errors.New("--stdin accepts at most 1 MiB; upload a file instead")
	}
	if !utf8.Valid(b) {
		return "", errors.New("--stdin accepts UTF-8 text only; upload a file instead")
	}
	return string(b), nil
}

// execOutput runs a submitted command like a local one: its output goes to
// stdout and stderr and its exit status becomes the returned error.
func execOutput(ctx context.Context, c client.Client, target string, spec model.TaskSpec, follow bool, stdout, stderr io.Writer) error {
	if spec.ID == "" {
		spec.ID = identity.NewID()
	}
	if !model.TaskIDPattern.MatchString(spec.ID) {
		return execFailure{fmt.Errorf("invalid task ID %q: use 1-128 letters, digits, '_' or '-'; nothing was submitted", spec.ID)}
	}
	_, _ = fmt.Fprintln(stderr, "task", spec.ID)
	ctx, err := c.PinSubmission(ctx, target)
	if err != nil {
		return execFailure{err}
	}
	prepare, stopPrepare := context.WithCancel(ctx)
	defer stopPrepare()
	go c.PrepareTaskWait(prepare, target)
	var task model.Task
	if _, err = c.StartTask(ctx, target, spec, &task); err != nil {
		return execFailure{err}
	}
	var omitted int64
	if follow {
		task, omitted, err = c.FollowSubmitted(ctx, target, task, stdout)
	} else if !task.Terminal() {
		task, err = c.WaitSubmitted(ctx, target, task)
	}
	if err != nil {
		return execFailure{fmt.Errorf("wait for task %s; it may still be running, so query this ID before proceeding: %w", spec.ID, err)}
	}
	// The output was already printed and success needs no exit status, so a
	// result that cannot be read must not turn into a failure.
	var raw json.RawMessage
	if !follow || task.State != "succeeded" {
		if raw, err = c.TaskResult(ctx, task); err != nil {
			return execFailure{fmt.Errorf("task %s %s, but its result could not be read: %w", task.ID, task.State, err)}
		}
	}
	var result struct {
		ExitCode  *int   `json:"exitCode"`
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		Truncated bool   `json:"truncated"`
	}
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &result); err != nil {
			return execFailure{fmt.Errorf("read the result of task %s: %w", task.ID, err)}
		}
	}
	if !follow {
		if _, err := io.WriteString(stdout, result.Stdout); err != nil {
			return execFailure{err}
		}
		_, _ = io.WriteString(stderr, result.Stderr)
	}
	switch {
	case task.Pruned:
		_, _ = fmt.Fprintf(stderr, prunedOutput, task.ID)
	case omitted == client.OmittedUnknown:
		_, _ = fmt.Fprintf(stderr, "control: could not check whether all output was shown; compare with: control task logs %s %s --tail\n", target, task.ID)
	case omitted > 0:
		_, _ = fmt.Fprintf(stderr, "control: %d more bytes of output were not shown; read the end with: control task logs %s %s --tail\n", omitted, target, task.ID)
	case !follow && result.Truncated:
		_, _ = fmt.Fprintf(stderr, "control: the middle of the output was omitted; read more with: control task logs %s %s --follow\n", target, task.ID)
	}
	if follow && task.LogError != "" {
		_, _ = fmt.Fprintln(stderr, "control: the worker could not keep the whole log:", task.LogError)
	}
	switch {
	case task.State == "succeeded":
		return nil
	case task.State == "failed" && result.ExitCode != nil && *result.ExitCode > 0:
		return shellExitStatus(*result.ExitCode)
	}
	return execFailure{fmt.Errorf("task %s %s: %s", task.ID, task.State, task.Error)}
}

func execCLI(ctx context.Context, c client.Client, args []string) error {
	if len(args) < 2 {
		return errors.New("usage: control exec NODE [--detach | --raw | --follow] [--stdin] [--id ID] [--timeout DURATION] [--] COMMAND [ARG...]")
	}
	f := flag.NewFlagSet("exec", flag.ContinueOnError)
	raw := f.Bool("raw", false, "print only the command's stdout and stderr when it ends, and exit with its status")
	follow := f.Bool("follow", false, "print the command's combined output on stdout while it runs, and exit with its status")
	stdin := f.Bool("stdin", false, "read up to 1 MiB of UTF-8 text from stdin and pass it to the command")
	detach := f.Bool("detach", false, "return after durable acceptance instead of waiting")
	id := f.String("id", "", "stable task ID for submission recovery")
	timeout := f.Duration("timeout", time.Hour, "task timeout including queue/input time, up to 24h")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() == 0 || *timeout < time.Second || *timeout > 24*time.Hour {
		return errors.New("provide a command and a timeout between 1s and 24h")
	}
	if *raw && *follow || *detach && (*raw || *follow) {
		return errors.New("--detach, --raw and --follow exclude each other")
	}
	command := f.Args()
	params := map[string]any{"command": command[0], "args": command[1:]}
	if *stdin {
		text, err := readExecStdin(os.Stdin)
		if err != nil {
			return err
		}
		params["stdin"] = text
	}
	spec := model.TaskSpec{ID: *id, Capability: "exec.run", TimeoutSeconds: int(*timeout / time.Second), Args: model.JSON(params)}
	if *raw || *follow {
		return execOutput(ctx, c, args[0], spec, *follow, os.Stdout, os.Stderr)
	}
	return submit(ctx, c, args[0], spec, !*detach, false)
}

func logsCLI(ctx context.Context, c client.Client, target string, args []string) error {
	f := flag.NewFlagSet("task logs", flag.ContinueOnError)
	follow := f.Bool("follow", false, "stream logs until completion or cancellation")
	offset := f.Int64("offset", 0, "starting byte offset")
	tail := f.Bool("tail", false, "read the retained end of a log that exceeded the head limit, by absolute offset")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 || *offset < 0 || (*tail && *follow) {
		return errors.New("usage: control task logs NODE ID [--follow | --tail] [--offset BYTES]")
	}
	if *follow {
		return followLogs(ctx, c, target, args[0], *offset, os.Stdout, os.Stderr)
	}
	params := map[string]any{"id": args[0], "offset": *offset}
	if *tail {
		// Older workers ignore this field and return an ordinary head read.
		params["tail"] = true
	}
	var logs json.RawMessage
	if err := c.Call(ctx, target, "tasks.logs", params, &logs); err != nil {
		return err
	}
	printJSON(logs)
	warnPrunedLog(logs, args[0], os.Stderr)
	return nil
}

// logReader is what reading task logs needs from a client or a vault.
type logReader interface {
	PinTarget(ctx context.Context, target string) (context.Context, error)
	Call(ctx context.Context, target, method string, params, result any) error
	FollowLogs(ctx context.Context, target, id string, offset int64, dest io.Writer) error
}

// followLogs streams a task's log. When nothing arrives it asks whether the
// worker has already removed the output, which the stream does not say.
func followLogs(ctx context.Context, c logReader, target, id string, offset int64, stdout, stderr io.Writer) error {
	ctx, err := c.PinTarget(ctx, target)
	if err != nil {
		return err
	}
	out := &countingWriter{w: stdout}
	if err := c.FollowLogs(ctx, target, id, offset, out); err != nil || out.n != 0 {
		return err
	}
	var logs json.RawMessage
	if err := c.Call(ctx, target, "tasks.logs", map[string]any{"id": id, "offset": offset}, &logs); err == nil {
		warnPrunedLog(logs, id, stderr)
	}
	return nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (w *countingWriter) Write(b []byte) (int, error) {
	n, err := w.w.Write(b)
	w.n += int64(n)
	return n, err
}

func warnPrunedLog(logs json.RawMessage, id string, stderr io.Writer) {
	var read struct {
		Pruned bool `json:"pruned"`
	}
	if json.Unmarshal(logs, &read) == nil && read.Pruned {
		_, _ = fmt.Fprintf(stderr, prunedOutput, id)
	}
}

const prunedOutput = "control: task %s ended earlier and its output is no longer kept\n"

func tunnelCLI(ctx context.Context, c client.Client, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "start", "list", "dispose", "stop":
			return persistentTunnelCLI(ctx, c, args)
		}
	}
	const usage = "usage: control tunnel NODE HOST:PORT [--reverse] [--listen ADDRESS], or control tunnel NODE (--socks | --https-proxy) [--listen ADDRESS] [--max-connections N]"
	if len(args) < 2 {
		return errors.New(usage)
	}
	// Proxy modes have no destination argument; flags follow NODE directly.
	address, flags := args[1], args[2:]
	if strings.HasPrefix(address, "-") {
		address, flags = "", args[1:]
	}
	f := flag.NewFlagSet("tunnel", flag.ContinueOnError)
	listen := f.String("listen", "127.0.0.1:0", "listen address, on the remote machine with --reverse")
	reverse := f.Bool("reverse", false, "forward a remote listener to HOST:PORT on this machine")
	socks := f.Bool("socks", false, "run a local SOCKS5 proxy; NODE resolves and dials each requested host")
	httpsProxy := f.Bool("https-proxy", false, "run a loopback HTTPS proxy using HTTP/2 CONNECT")
	maxConnections := f.Int("max-connections", 0, fmt.Sprintf("proxy connection limit (1..%d; zero selects %d)", client.MaxProxyConnections, client.DefaultProxyConnections))
	allowNonLoopback := f.Bool("allow-non-loopback", false, "permit a non-loopback --socks listener, an unauthenticated open proxy into the fleet")
	if err := f.Parse(flags); err != nil {
		return err
	}
	if f.NArg() != 0 || (address == "") != (*socks || *httpsProxy) {
		return errors.New(usage)
	}
	forward, err := c.StartForward(ctx, client.ForwardSpec{Node: args[0], Address: address, Listen: *listen, Reverse: *reverse, SOCKS: *socks, HTTPSProxy: *httpsProxy, AllowNonLoopback: *allowNonLoopback, MaxConnections: *maxConnections})
	if err != nil {
		return err
	}
	defer func() {
		forward.Close()
		if rejected := forward.Info().CapacityRejections; rejected != 0 {
			fmt.Fprintln(os.Stderr, "Proxy capacity rejections:", rejected)
		}
	}()
	if *httpsProxy {
		info := forward.Info()
		fmt.Fprintf(os.Stderr, "HTTPS proxy listening on %s through %s (HTTP/2, connection limit %d)\n", info.ProxyURL, args[0], info.ConnectionLimit)
		fmt.Fprintln(os.Stderr, "Proxy SPKI SHA-256:", info.ProxySPKI)
	} else if *socks {
		info := forward.Info()
		fmt.Fprintf(os.Stderr, "SOCKS5 proxy listening on %s through %s (connection limit %d)\n", info.Listen, args[0], info.ConnectionLimit)
	} else if *reverse {
		fmt.Fprintln(os.Stderr, "listening on", args[0], forward.Info().Listen, "forwarding to local", args[1])
	} else {
		fmt.Fprintln(os.Stderr, "listening on", forward.Info().Listen)
	}
	select {
	case <-ctx.Done():
		return nil
	case <-forward.Done():
		if err := forward.Info().LastError; err != "" {
			return errors.New(err)
		}
		return nil
	}
}

func persistentTunnelCLI(ctx context.Context, c client.Client, args []string) error {
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return errors.New("usage: control tunnel list")
		}
		infos, err := c.PersistentTunnels(ctx)
		if err != nil {
			return err
		}
		printJSON(infos)
		return nil
	case "dispose", "stop":
		if len(args) != 2 {
			return errors.New("usage: control tunnel dispose ID")
		}
		if err := c.DisposePersistentTunnel(ctx, args[1]); err != nil {
			return err
		}
		printJSON(map[string]any{"id": args[1], "disposed": true})
		return nil
	case "start":
		if len(args) < 3 {
			return errors.New("usage: control tunnel start NODE HOST:PORT --listen HOST:PORT [--reverse] [--id ID] [--ttl DURATION]")
		}
		f := flag.NewFlagSet("tunnel start", flag.ContinueOnError)
		listen := f.String("listen", "", "fixed listener address, on the remote machine with --reverse")
		reverse := f.Bool("reverse", false, "forward a remote listener to HOST:PORT on this machine")
		id := f.String("id", "", "stable tunnel ID for reconciliation")
		ttl := f.Duration("ttl", 0, "expire after this duration; zero keeps the tunnel until disposed")
		if err := f.Parse(args[3:]); err != nil {
			return err
		}
		if f.NArg() != 0 || *ttl < 0 || (*ttl != 0 && (*ttl < time.Second || *ttl%time.Second != 0)) {
			return errors.New("unexpected arguments or TTL; use whole seconds, or zero for no expiry")
		}
		if *id == "" {
			*id = identity.NewID()
		}
		fmt.Fprintln(os.Stderr, "tunnel", *id)
		info, err := c.StartPersistentTunnel(ctx, client.PersistentTunnelSpec{ID: *id, TTLSeconds: int64(*ttl / time.Second), ForwardSpec: client.ForwardSpec{Node: args[1], Address: args[2], Listen: *listen, Reverse: *reverse}})
		if err != nil {
			return fmt.Errorf("start tunnel %s; list tunnels to reconcile before retrying: %w", *id, err)
		}
		printJSON(info)
		return nil
	default:
		return errors.New("unknown persistent tunnel command")
	}
}
