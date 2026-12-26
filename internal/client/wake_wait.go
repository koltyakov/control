package client

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/koltyakov/control/internal/model"
)

const (
	// MaxWakeWaitSeconds covers a cold boot of a slow machine.
	MaxWakeWaitSeconds = 600
	// The gateway announces machines that leave, not ones that return, so the
	// wait reads the target's own record at this interval.
	wakePollInterval = 2 * time.Second
	// A machine that was ever disabled confirms its policy just after it
	// connects. The wait allows this many further reads for that.
	wakePolicyReads = 5
)

// WakeReport adds what a requested wait observed to the packets that were sent.
type WakeReport struct {
	model.WakeResult
	*WakeWait
}

// WakeWait is one bounded observation of the woken machine's directory record.
// Online false means only that it was not seen online in time.
type WakeWait struct {
	Online        bool    `json:"online"`
	AlreadyOnline bool    `json:"alreadyOnline,omitempty"`
	WaitedSeconds float64 `json:"waitedSeconds"`
	// Ready means the machine is online and its policy admits new work.
	Ready          bool `json:"ready"`
	Disabled       bool `json:"disabled,omitempty"`
	ControlPending bool `json:"controlPending,omitempty"`
	// LastError means the latest directory read failed, so the state is unknown.
	LastError string `json:"lastError,omitempty"`
}

func wakeSeconds(d time.Duration) float64 { return math.Round(d.Seconds()*10) / 10 }

func (w *WakeWait) observe(n model.Node) {
	w.Online = true
	w.Disabled, w.ControlPending = n.Disabled, n.ControlPending
	w.Ready = !n.Disabled && !n.ControlPending
}

// Wake sends the packets once and optionally waits until the target is online.
// A machine that does not appear in time is no error: the packets were sent,
// and nothing here sends them again, changes the sender or starts work.
func (c Client) Wake(ctx context.Context, spec WakeSpec) (WakeReport, error) {
	var report WakeReport
	if spec.WaitOnlineSeconds < 0 || spec.WaitOnlineSeconds > MaxWakeWaitSeconds {
		return report, model.OperationError(fmt.Errorf("wake waitOnlineSeconds must be 1..%d", MaxWakeWaitSeconds), "not_sent")
	}
	ctx, closeLifetime := c.lifetimeContext(ctx)
	defer closeLifetime()
	target, result, err := c.sendWake(ctx, spec)
	report.WakeResult = result
	if spec.WaitOnlineSeconds == 0 {
		return report, err
	}
	if errors.Is(err, errWakeOnline) {
		report.Target = target.ID
		report.WakeWait = &WakeWait{AlreadyOnline: true}
		report.observe(target)
		return report, nil
	}
	if err != nil {
		return report, err
	}
	peer, err := c.backend(ctx)
	if err != nil {
		return report, err
	}
	// The name can move to another machine meanwhile; the ID cannot.
	wait, err := awaitOnline(ctx, peer, target.ID, time.Duration(spec.WaitOnlineSeconds)*time.Second, wakePollInterval)
	report.WakeWait = &wait
	if err != nil {
		err = fmt.Errorf("%d wake packet(s) were sent, but the wait for the machine stopped: %w", result.Packets, err)
	}
	return report, err
}

// wakeDirectory is the part of the transport that a wait reads.
type wakeDirectory interface {
	Lookup(context.Context, string) (model.Node, error)
	Nodes(context.Context) ([]model.Node, error)
}

// awaitOnline polls until the machine with this ID is online or limit passes.
// It fails only when ctx ends first.
func awaitOnline(ctx context.Context, directory wakeDirectory, id string, limit, interval time.Duration) (WakeWait, error) {
	wait := WakeWait{LastError: "no directory read finished in time"}
	started := time.Now()
	deadline, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	ticks := time.NewTicker(interval)
	defer ticks.Stop()
	for pending := 0; ; {
		n, err := onlineRecord(deadline, directory, id)
		switch {
		case err != nil && deadline.Err() == nil:
			// The gateway may be restarting; the next read decides.
			wait.LastError = err.Error()
		case err != nil:
			// The wait ended during a read; the earlier ones stand.
		case !n.Online:
			wait = WakeWait{} // Also when it was online for a moment.
		default:
			if !wait.Online {
				wait.WaitedSeconds = wakeSeconds(time.Since(started))
			}
			wait.LastError = ""
			wait.observe(n)
			if pending++; !n.ControlPending || pending > wakePolicyReads {
				return wait, nil
			}
		}
		select {
		case <-deadline.Done():
			if !wait.Online {
				wait.WaitedSeconds = wakeSeconds(time.Since(started))
			}
			return wait, ctx.Err()
		case <-ticks.C:
		}
	}
}

// onlineRecord reads the small record of one machine first. Only the directory
// says whether its policy is pending, so an online machine is read there.
func onlineRecord(ctx context.Context, directory wakeDirectory, id string) (model.Node, error) {
	n, err := directory.Lookup(ctx, id)
	if err != nil || !n.Online {
		return n, err
	}
	nodes, err := directory.Nodes(ctx)
	if err != nil {
		return model.Node{}, err
	}
	for _, n := range nodes {
		if n.ID == id {
			return n, nil
		}
	}
	return model.Node{}, fmt.Errorf("machine %s is no longer registered", id)
}
