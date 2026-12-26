package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/koltyakov/control/internal/client"
)

func wakeCLI(ctx context.Context, c client.Client, args []string) error {
	const usage = "usage: control wake NODE [--from WORKER|local] [--wait-online DURATION] [--json]"
	if len(args) == 0 || args[0] == "" {
		return errors.New(usage)
	}
	f := flag.NewFlagSet("wake", flag.ContinueOnError)
	from := f.String("from", "", "sender worker or local; omitted automatically selects a verified same-LAN sender")
	wait := f.Duration("wait-online", 0, "wait until the machine is online, 1s to 10m; packets are sent only once")
	jsonOutput := f.Bool("json", false, "print packet-send metadata and the result of the wait")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected wake arguments")
	}
	if *wait != 0 && (*wait < time.Second || *wait > client.MaxWakeWaitSeconds*time.Second) {
		return errors.New("--wait-online must be between 1s and 10m; nothing was sent")
	}
	report, err := c.Wake(ctx, client.WakeSpec{Node: args[0], From: *from, WaitOnlineSeconds: int(*wait / time.Second)})
	return finishWake(os.Stdout, args[0], *wait, *jsonOutput, report, err)
}

// finishWake prints every known fact, also when the machine did not appear or
// the wait was interrupted, which both fail the command.
func finishWake(w io.Writer, name string, limit time.Duration, jsonOutput bool, report client.WakeReport, err error) error {
	if err != nil && report.WakeWait == nil {
		return err
	}
	if jsonOutput {
		b, _ := json.MarshalIndent(report, "", "  ")
		_, _ = fmt.Fprintln(w, string(b))
	} else {
		printWake(w, name, report)
	}
	if err == nil && report.WakeWait != nil && !report.Online {
		return fmt.Errorf("%s was not seen online within %s; the packets were sent, so check control machines before sending more", name, limit)
	}
	return err
}

func printWake(w io.Writer, name string, report client.WakeReport) {
	wait := report.WakeWait
	if wait == nil || !wait.AlreadyOnline {
		_, _ = fmt.Fprintf(w, "Sent %d Wake-on-LAN packet(s) via %s.", report.Packets, report.Source)
		if wait == nil {
			_, _ = fmt.Fprint(w, " Wake-up is not confirmed.")
		}
		_, _ = fmt.Fprintln(w)
	}
	switch {
	case wait == nil:
		return
	case wait.AlreadyOnline:
		_, _ = fmt.Fprintf(w, "%s was already online; no packet was sent.\n", name)
	case wait.Online:
		_, _ = fmt.Fprintf(w, "%s came online after %.1f seconds.\n", name, wait.WaitedSeconds)
	default:
		_, _ = fmt.Fprintf(w, "%s was not seen online after %.1f seconds.\n", name, wait.WaitedSeconds)
	}
	switch {
	case wait.LastError != "":
		_, _ = fmt.Fprintln(w, "The fleet directory could not be read, so its state is unknown:", wait.LastError)
	case wait.Disabled:
		_, _ = fmt.Fprintln(w, "It is disabled and accepts no work.")
	case wait.ControlPending:
		_, _ = fmt.Fprintln(w, "It has not confirmed its current policy and accepts no work yet.")
	case wait.Ready:
		_, _ = fmt.Fprintln(w, "It is ready for work.")
	}
}
