package node

import (
	"time"

	"github.com/koltyakov/control/internal/model"
)

// progress reports how much the provider has written to the task log, including
// bytes beyond the retained ranges, and how long it has been silent.
// It does not take w.mu, which a stalled disk write can hold indefinitely.
func (w *limitedLog) progress(now time.Time) *model.OutputProgress {
	silent := now.Sub(w.started) - time.Duration(w.lastWrite.Load())
	return &model.OutputProgress{Bytes: w.written.Load(), SilentSeconds: max(0, int64(silent/time.Second))}
}

// withOutputProgress adds the live output observation to a task response, and
// a log failure that the record itself only gets when execution ends. It is
// never stored: only a task whose provider is running right now has one.
func (n *Node) withOutputProgress(task model.Task) model.Task {
	if task.Terminal() {
		return task
	}
	n.mu.Lock()
	notifier := n.notifiers[task.ID]
	n.mu.Unlock()
	if notifier == nil {
		return task
	}
	if live := notifier.live.Load(); live != nil {
		task.OutputProgress, task.LogError = live.progress(time.Now()), live.logError()
	}
	return task
}
