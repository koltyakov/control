package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltyakov/control/internal/model"
)

func everyEvent() (eventAccess, error) { return eventAccess{types: []string{"*"}}, nil }

func testEventLog(t *testing.T) *eventLog {
	t.Helper()
	return openEventLog(filepath.Join(t.TempDir(), "events", "log.jsonl"), "source")
}

// fastEventLog skips syncs and rate limiting for tests that fill the log.
func fastEventLog(t *testing.T) *eventLog {
	t.Helper()
	l := testEventLog(t)
	l.writeFile = func(path string, data []byte, mode os.FileMode) error { return os.WriteFile(path, data, mode) }
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	l.appendFile = func(_ string, data []byte) error { _, err := f.Write(data); return err }
	return l
}

func logEvent(t *testing.T, l *eventLog, typ, id string, data any) model.Event {
	t.Helper()
	l.mu.Lock()
	l.tokens = eventBurst
	l.mu.Unlock()
	event := model.Event{Type: typ, ID: id, Origin: "api"}
	if data != nil {
		var err error
		if event.Data, err = model.NormalizeEventData(model.JSON(data)); err != nil {
			t.Fatal(err)
		}
	}
	event, _, err := l.emit(t.Context(), event)
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func readLog(t *testing.T, l *eventLog, q model.EventReadRequest) model.EventReadResult {
	t.Helper()
	result, err := l.read(t.Context(), q, everyEvent)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func seqs(events []model.Event) string {
	var b strings.Builder
	for _, e := range events {
		fmt.Fprint(&b, e.Seq, " ")
	}
	return strings.TrimSpace(b.String())
}

func TestEventLogRestartKeepsEventsAndSequence(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	first := logEvent(t, l, "vpn.down", "one", map[string]any{"link": "<a&b>", "n": 12345678901234567})
	logEvent(t, l, "vpn.up", "", nil)
	// Nothing is closed or flushed: an acknowledged event is already on disk.
	again := openEventLog(l.path, "source")
	if again.epoch != l.epoch || again.head != 2 {
		t.Fatal("epoch or head changed", again.epoch, again.head)
	}
	result := readLog(t, again, model.EventReadRequest{Cursor: l.epoch + ":0"})
	if len(result.Events) != 2 || result.Truncated || result.Head != 2 {
		t.Fatalf("%+v", result)
	}
	got := result.Events[0]
	if got.ID != "one" || !got.Time.Equal(first.Time) || got.Source != "source" || got.Origin != "api" || !model.SameJSON(got.Data, first.Data) || result.Events[1].ID == "" {
		t.Fatalf("%+v", got)
	}
	if next := logEvent(t, again, "vpn.down", "", nil); next.Seq != 3 {
		t.Fatal("sequence reused", next.Seq)
	}
	// An idempotent repeat still finds an event stored before the restart.
	event, stored, err := again.emit(t.Context(), model.Event{Type: "vpn.down", ID: "one", Data: first.Data})
	if err != nil || stored || event.Seq != 1 {
		t.Fatal(event, stored, err)
	}
}

func TestEventLogTornTailIsTruncated(t *testing.T) {
	t.Parallel()
	for name, tail := range map[string]string{
		"partial record":  `{"seq":3,"id":"torn","ty`,
		"missing newline": `{"seq":3,"id":"torn","type":"a","time":"2026-01-02T03:04:05Z","source":"source","origin":"api"}`,
		"zeroed blocks":   strings.Repeat("\x00", 4096),
	} {
		t.Run(name, func(t *testing.T) {
			l := testEventLog(t)
			logEvent(t, l, "a", "", nil)
			logEvent(t, l, "a", "", nil)
			f, err := os.OpenFile(l.path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = f.WriteString(tail)
			_ = f.Close()
			again := openEventLog(l.path, "source")
			if again.epoch != l.epoch || again.head != 2 || len(again.events) != 2 || again.dirty {
				t.Fatal("torn tail discarded the log", again.head, len(again.events), again.dirty)
			}
			if logEvent(t, again, "b", "", nil).Seq != 3 {
				t.Fatal("sequence after torn tail")
			}
			if last := openEventLog(l.path, "source"); last.epoch != l.epoch || last.head != 3 {
				t.Fatal("log after repair", last.epoch, last.head)
			}
		})
	}
}

func TestUnreadableEventLogStartsNewEpoch(t *testing.T) {
	t.Parallel()
	// Each of these damages the last record, which was acknowledged.
	last := func(old, new string) func([]byte) []byte {
		return func(b []byte) []byte {
			i := bytes.LastIndex(b, []byte(old))
			if i < 0 {
				t.Fatalf("record has no %s: %s", old, b)
			}
			return slices.Concat(b[:i], []byte(new), b[i+len(old):])
		}
	}
	for name, damage := range map[string]func([]byte) []byte{
		"last syntax":     last(`"}`, `"x`),
		"last zeroed":     last(`"type":"a"`, strings.Repeat("\x00", 10)),
		"last type":       last(`"type":"a"`, `"type":"A"`),
		"last sequence":   last(`"seq":2`, `"seq":3`),
		"last ID":         last(`"id":"`, `"id":"/`),
		"last source":     last(`"source":"source"`, `"source":"others"`),
		"last hops":       last(`"origin":"api"`, `"origin":"api","hops":5`),
		"last origin":     last(`"origin":"api"`, `"origin":"apj"`),
		"last data":       last(`"origin":"api"`, `"origin":"api","data":[]`),
		"last size":       last(`"origin":"api"`, `"origin":"api","data":{"v":"`+strings.Repeat("x", model.MaxEventDataBytes)+`"}`),
		"last field":      last(`"origin":"api"`, `"origin":"api","hopz":1`),
		"empty record":    func(b []byte) []byte { return append(b, '\n') },
		"interior record": func(b []byte) []byte { return bytes.Replace(b, []byte(`"seq":1`), []byte(`"seq":7`), 1) },
		"header":          func(b []byte) []byte { return append([]byte("x"), b...) },
		"newer version":   func(b []byte) []byte { return bytes.Replace(b, []byte(`"version":1`), []byte(`"version":2`), 1) },
		"empty file":      func([]byte) []byte { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			l := testEventLog(t)
			logEvent(t, l, "a", "", nil)
			logEvent(t, l, "a", "", nil)
			cursor := readLog(t, l, model.EventReadRequest{}).Cursor
			data, err := os.ReadFile(l.path)
			if err != nil {
				t.Fatal(err)
			}
			data = damage(data)
			if err := os.WriteFile(l.path, data, 0600); err != nil {
				t.Fatal(err)
			}
			again := openEventLog(l.path, "source")
			if again.epoch == l.epoch || again.head != 0 {
				t.Fatal("unreadable log kept its epoch", again.epoch, again.head)
			}
			if kept, err := os.ReadFile(l.path + ".corrupt"); err != nil || !bytes.Equal(kept, data) {
				t.Fatal("damaged log was not preserved", err)
			}
			logEvent(t, again, "b", "", nil)
			result := readLog(t, again, model.EventReadRequest{Cursor: cursor})
			if !result.Truncated || seqs(result.Events) != "1" || result.Cursor != again.epoch+":1" {
				t.Fatalf("%+v", result)
			}
			if last := openEventLog(l.path, "source"); last.epoch != again.epoch || last.head != 1 {
				t.Fatal("new epoch was not durable")
			}
		})
	}
}

func TestEventLogCountBoundAndCompaction(t *testing.T) {
	t.Parallel()
	l := fastEventLog(t)
	const total = model.MaxRetainedEvents + eventLogSlackEvents + 10
	compactions := 0
	write := l.writeFile
	l.writeFile = func(path string, data []byte, mode os.FileMode) error { compactions++; return write(path, data, mode) }
	for i := range total {
		logEvent(t, l, "fill", fmt.Sprint("id-", i), nil)
	}
	if len(l.events) != model.MaxRetainedEvents || len(l.ids) != model.MaxRetainedEvents || compactions != 1 || l.diskEvents >= model.MaxRetainedEvents+eventLogSlackEvents {
		t.Fatal("bounds", len(l.events), len(l.ids), compactions, l.diskEvents)
	}
	oldest := uint64(total - model.MaxRetainedEvents + 1)
	for _, tc := range []struct {
		seq       uint64
		truncated bool
	}{{0, true}, {oldest - 2, true}, {oldest - 1, false}} {
		result := readLog(t, l, model.EventReadRequest{Cursor: model.EventCursor{Epoch: l.epoch, Seq: tc.seq}.String(), Limit: 1})
		if result.Truncated != tc.truncated || result.Events[0].Seq != oldest || !result.HasMore {
			t.Fatal(tc, result)
		}
	}
	// An ID dropped from the log is no longer retained and can be used again.
	if event := logEvent(t, l, "fill", "id-0", nil); event.Seq != total+1 {
		t.Fatal(event)
	}
	again := openEventLog(l.path, "source")
	if again.epoch != l.epoch || again.head != total+1 || len(again.events) != model.MaxRetainedEvents || again.events[0].event.Seq != oldest+1 {
		t.Fatal("restart after compaction", again.head, len(again.events))
	}
}

func TestEventLogByteBoundAndResponseCap(t *testing.T) {
	t.Parallel()
	l := fastEventLog(t)
	// Escaping makes each stored record about six times its data limit.
	data := map[string]string{"v": strings.Repeat("<", model.MaxEventDataBytes-8)}
	for range 120 {
		logEvent(t, l, "big", "", data)
	}
	if l.bytes > maxRetainedEventBytes || l.bytes < maxRetainedEventBytes/2 || len(l.events) >= 120 || l.diskBytes > maxRetainedEventBytes+eventLogSlackBytes+(1<<20) {
		t.Fatal("byte bounds", l.bytes, len(l.events), l.diskBytes)
	}
	q := model.EventReadRequest{Cursor: model.EventCursor{Epoch: l.epoch, Seq: l.head - uint64(len(l.events))}.String(), Limit: 256}
	count := 0
	for {
		result := readLog(t, l, q)
		if size := len(model.JSON(result)); size > 1<<20 || len(result.Events) == 0 {
			t.Fatal("response size", size, len(result.Events))
		}
		count += len(result.Events)
		q.Cursor = result.Cursor
		if !result.HasMore {
			break
		}
	}
	if count != len(l.events) {
		t.Fatal("paging lost events", count, len(l.events))
	}
}

func TestEventLogAgeBound(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	now := time.Now()
	l.now = func() time.Time { return now }
	logEvent(t, l, "old", "old", nil)
	cursor := readLog(t, l, model.EventReadRequest{}).Cursor
	now = now.Add(maxEventAge / 2)
	logEvent(t, l, "mid", "", nil)
	now = now.Add(maxEventAge/2 + time.Second)
	result := readLog(t, l, model.EventReadRequest{Cursor: l.epoch + ":0"})
	if seqs(result.Events) != "2" || !result.Truncated {
		t.Fatalf("expired event still readable %+v", result)
	}
	now = now.Add(maxEventAge)
	if err := l.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(l.path); err != nil || bytes.Contains(data, []byte(`"old"`)) || bytes.Contains(data, []byte(`"mid"`)) {
		t.Fatal("idle log kept expired events on disk", err)
	}
	// An empty log keeps its position, and a reader behind it is told.
	again := openEventLog(l.path, "source")
	if again.epoch != l.epoch || again.head != 2 {
		t.Fatal("empty log lost its position", again.head)
	}
	if result := readLog(t, again, model.EventReadRequest{Cursor: cursor}); !result.Truncated || result.Cursor != l.epoch+":2" {
		t.Fatalf("%+v", result)
	}
	if logEvent(t, again, "new", "", nil).Seq != 3 {
		t.Fatal("sequence reused after the log emptied")
	}
}

func TestEventReadPositionsAndFilters(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	now := time.Now()
	l.now = func() time.Time { return now }
	if result := readLog(t, l, model.EventReadRequest{MaxAgeSeconds: 60}); string(model.JSON(result.Events)) != "[]" || result.Cursor != l.epoch+":0" || result.Head != 0 || result.Truncated {
		t.Fatalf("empty log %+v", result)
	}
	for _, typ := range []string{"vpn.down", "disk.low", "vpn.up"} {
		logEvent(t, l, typ, "", nil)
		now = now.Add(time.Minute)
	}
	for _, typ := range []string{"disk.ok", "vpn.down"} {
		logEvent(t, l, typ, "", nil)
	}
	start := l.epoch + ":0"
	for _, tc := range []struct {
		name   string
		q      model.EventReadRequest
		seqs   string
		cursor uint64
		more   bool
	}{
		{"from now", model.EventReadRequest{}, "", 5, false},
		{"recent", model.EventReadRequest{MaxAgeSeconds: 90}, "3 4 5", 5, false},
		{"cursor and age", model.EventReadRequest{Cursor: l.epoch + ":3", MaxAgeSeconds: 3600}, "4 5", 5, false},
		{"old events after cursor", model.EventReadRequest{Cursor: start, MaxAgeSeconds: 90}, "3 4 5", 5, false},
		{"types", model.EventReadRequest{Cursor: start, Types: []string{"vpn.*"}}, "1 3 5", 5, false},
		// Only other events follow, so the page is complete and covers them.
		{"trailing filtered events", model.EventReadRequest{Cursor: start, Types: []string{"disk.low", "vpn.up"}, Limit: 2}, "2 3", 5, false},
		{"page", model.EventReadRequest{Cursor: start, Types: []string{"vpn.*"}, Limit: 2}, "1 3", 4, true},
		{"nothing matches", model.EventReadRequest{Cursor: start, Types: []string{"cpu.*"}}, "", 5, false},
		{"at head", model.EventReadRequest{Cursor: l.epoch + ":5"}, "", 5, false},
	} {
		result := readLog(t, l, tc.q)
		if seqs(result.Events) != tc.seqs || result.Cursor != (model.EventCursor{Epoch: l.epoch, Seq: tc.cursor}).String() || result.HasMore != tc.more || result.Truncated || result.Head != 5 || result.Epoch != l.epoch {
			t.Errorf("%s: %+v", tc.name, result)
		}
	}
	for _, cursor := range []string{"other:2", l.epoch + ":6"} {
		if result := readLog(t, l, model.EventReadRequest{Cursor: cursor}); !result.Truncated || seqs(result.Events) != "1 2 3 4 5" {
			t.Errorf("cursor %q: %+v", cursor, result)
		}
	}
	// A share hides events without stalling its reader.
	result, err := l.read(t.Context(), model.EventReadRequest{Cursor: start, Types: []string{"*"}}, func() (eventAccess, error) { return eventAccess{types: []string{"disk.*"}}, nil })
	if err != nil || seqs(result.Events) != "2 4" || result.Cursor != l.epoch+":5" {
		t.Fatalf("%+v %v", result, err)
	}
}

func TestEventEmitIdempotencyAndRateLimit(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	now := time.Now()
	l.now = func() time.Time { return now }
	emit := func(id, typ, data string) (model.Event, bool, error) {
		canonical, err := model.NormalizeEventData(json.RawMessage(data))
		if err != nil {
			t.Fatal(err)
		}
		return l.emit(t.Context(), model.Event{ID: id, Type: typ, Data: canonical, Origin: "api"})
	}
	first, stored, err := emit("same", "a", `{"x":1,"y":2}`)
	if err != nil || !stored {
		t.Fatal(err)
	}
	if again, stored, err := emit("same", "a", `{ "y":2, "x":1 }`); err != nil || stored || again.Seq != first.Seq {
		t.Fatal("equal repeat", again, stored, err)
	}
	for _, other := range [][2]string{{"a", `{"x":2}`}, {"a", ""}, {"b", `{"x":1,"y":2}`}} {
		if _, _, err := emit("same", other[0], other[1]); rpcCode(err) != model.EventConflict {
			t.Fatal("conflicting repeat", other, err)
		}
	}
	for range eventBurst - 1 {
		if _, _, err := emit("", "a", ""); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err = emit("", "a", "")
	var rpc *model.RPCError
	if !errors.As(err, &rpc) || rpc.Code != model.EventRateLimited || rpc.Outcome != model.OutcomeNotAccepted || l.head != eventBurst {
		t.Fatal("rate limit", err, l.head)
	}
	// Confirming an earlier emission is not limited.
	if _, stored, err := emit("same", "a", `{"x":1,"y":2}`); err != nil || stored {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	for range 2 {
		if _, _, err := emit("", "a", ""); err != nil {
			t.Fatal("refill", err)
		}
	}
	if _, _, err := emit("", "a", ""); rpcCode(err) != model.EventRateLimited {
		t.Fatal("refill exceeded one per second", err)
	}
}

// A failed write leaves no event behind and nothing follows torn bytes.
func TestEventLogWriteFailureRecovers(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	logEvent(t, l, "a", "", nil)
	appendFile, writeFile := l.appendFile, l.writeFile
	full := errors.New("disk full")
	l.appendFile = func(path string, data []byte) error { _ = appendFile(path, data[:len(data)/2]); return full }
	l.writeFile = func(string, []byte, os.FileMode) error { return full }
	_, _, err := l.emit(t.Context(), model.Event{Type: "lost", Origin: "api"})
	var rpc *model.RPCError
	if !errors.As(err, &rpc) || rpc.Outcome != "unknown" || !errors.Is(err, full) || l.head != 1 {
		t.Fatal("unrepaired failure", err, l.head)
	}
	if _, _, err = l.emit(t.Context(), model.Event{Type: "refused", Origin: "api"}); !errors.As(err, &rpc) || rpc.Outcome != model.OutcomeNotAccepted {
		t.Fatal("appended after torn bytes", err)
	}
	l.writeFile = writeFile
	if _, _, err = l.emit(t.Context(), model.Event{Type: "refused", Origin: "api"}); !errors.As(err, &rpc) || rpc.Outcome != model.OutcomeNotAccepted {
		t.Fatal("repaired failure", err)
	}
	l.appendFile = appendFile
	if event := logEvent(t, l, "b", "", nil); event.Seq != 2 {
		t.Fatal(event)
	}
	again := openEventLog(l.path, "source")
	if result := readLog(t, again, model.EventReadRequest{Cursor: l.epoch + ":0"}); seqs(result.Events) != "1 2" || result.Events[1].Type != "b" || result.Truncated {
		t.Fatalf("%+v", result)
	}
}

func TestEventLogWaiters(t *testing.T) {
	l := testEventLog(t)
	start := l.epoch + ":0"
	wait := model.EventReadRequest{Cursor: start, Types: []string{"wanted"}, WaitSeconds: 30}
	type answer struct {
		result model.EventReadResult
		err    error
	}
	answers := make(chan answer, maxEventWaiters)
	cancelled, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	for i := range maxEventWaiters {
		ctx := t.Context()
		if i == 0 {
			ctx = cancelled
		}
		wg.Go(func() {
			result, err := l.read(ctx, wait, everyEvent)
			answers <- answer{result, err}
		})
	}
	eventuallyTrue(t, func() bool { return len(l.waiters) == maxEventWaiters })
	began := time.Now()
	if result := readLog(t, l, wait); len(result.Events) != 0 || time.Since(began) > 5*time.Second {
		t.Fatal("waiter beyond the limit blocked")
	}
	cancel()
	if got := <-answers; !errors.Is(got.err, context.Canceled) {
		t.Fatal("disconnected reader", got)
	}
	eventuallyTrue(t, func() bool { return len(l.waiters) == maxEventWaiters-1 })
	logEvent(t, l, "other", "", nil)
	logEvent(t, l, "wanted", "", nil)
	for range maxEventWaiters - 1 {
		if got := <-answers; got.err != nil || seqs(got.result.Events) != "2" || got.result.Cursor != l.epoch+":2" {
			t.Fatal("waiter", got)
		}
	}
	wg.Wait()
	if len(l.waiters) != 0 {
		t.Fatal("waiter slots leaked", len(l.waiters))
	}
	// Closing ends every waiter and refuses later use.
	wg.Go(func() {
		result, err := l.read(t.Context(), model.EventReadRequest{WaitSeconds: 30}, everyEvent)
		answers <- answer{result, err}
	})
	eventuallyTrue(t, func() bool { return len(l.waiters) == 1 })
	l.close()
	l.close()
	if got := <-answers; !errors.Is(got.err, errEventsClosed) {
		t.Fatal("waiter at shutdown", got)
	}
	wg.Wait()
	if _, _, err := l.emit(t.Context(), model.Event{Type: "late", Origin: "api"}); rpcCode(err) != "node_closing" {
		t.Fatal("emit after close", err)
	}
}

func TestEventWaitTimesOutWithAdvancedCursor(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	logEvent(t, l, "other", "", nil)
	began := time.Now()
	result := readLog(t, l, model.EventReadRequest{Cursor: l.epoch + ":0", Types: []string{"wanted"}, WaitSeconds: 1})
	if len(result.Events) != 0 || result.Cursor != l.epoch+":1" || time.Since(began) < time.Second {
		t.Fatalf("%+v", result)
	}
}

// Whether or not an event is stored after access ends, a waiting reader gets
// the same refusal, and promptly. Otherwise its answer would reveal appends.
func TestEventWaitersSeeAccessEnd(t *testing.T) {
	t.Parallel()
	denied := errors.New("denied")
	for _, how := range []string{"withdrawn", "expired"} {
		for _, appended := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/append=%v", how, appended), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					l := testEventLog(t)
					began := time.Now()
					withdrawn := make(chan struct{})
					access := func() (eventAccess, error) {
						select {
						case <-withdrawn:
							return eventAccess{}, denied
						default:
						}
						if how == "withdrawn" {
							return eventAccess{types: []string{"*"}, changed: withdrawn}, nil
						}
						if time.Since(began) >= 5*time.Second {
							return eventAccess{}, denied
						}
						return eventAccess{types: []string{"*"}, expires: began.Add(5 * time.Second)}, nil
					}
					done := make(chan error, 1)
					go func() {
						result, err := l.read(t.Context(), model.EventReadRequest{WaitSeconds: 30}, access)
						if len(result.Events) != 0 {
							t.Error("withdrawn reader received events")
						}
						done <- err
					}()
					synctest.Wait()
					if how == "withdrawn" {
						close(withdrawn)
						began = time.Now()
					} else {
						time.Sleep(5 * time.Second)
					}
					if appended {
						logEvent(t, l, "secret", "", nil)
					}
					if err := <-done; !errors.Is(err, denied) || time.Since(began) > 6*time.Second {
						t.Fatal(err, time.Since(began))
					}
				})
			})
		}
	}
	// Access that ended without a signal is still noticed at the deadline.
	synctest.Test(t, func(t *testing.T) {
		l := testEventLog(t)
		calls := 0
		_, err := l.read(t.Context(), model.EventReadRequest{WaitSeconds: 1}, func() (eventAccess, error) {
			if calls++; calls > 1 {
				return eventAccess{}, denied
			}
			return everyEvent()
		})
		if !errors.Is(err, denied) {
			t.Fatal("timeout skipped the access check", err)
		}
	})
}

func TestEventLogSurvivesWrongClocks(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	real := time.Now()
	now := real
	l.now = func() time.Time { return now }
	logEvent(t, l, "fresh", "", nil)
	now = real.Add(-maxEventAge - time.Hour)
	logEvent(t, l, "behind", "behind", nil)
	now = real
	logEvent(t, l, "fresh", "", nil)
	q := model.EventReadRequest{Cursor: l.epoch + ":0"}
	if result := readLog(t, l, q); seqs(result.Events) != "1 3" || result.Truncated || result.Cursor != l.epoch+":3" {
		t.Fatalf("expired event behind a fresh one: %+v", result)
	}
	// An expired event no longer reserves its ID.
	if event := logEvent(t, l, "again", "behind", nil); event.Seq != 4 {
		t.Fatal(event)
	}
	// An event from the future goes once the events after it have expired.
	l = testEventLog(t)
	l.now = func() time.Time { return now }
	now = real.Add(10 * 365 * 24 * time.Hour)
	logEvent(t, l, "future", "", nil)
	now = real
	logEvent(t, l, "fresh", "", nil)
	now = real.Add(maxEventAge + time.Hour)
	result := readLog(t, l, model.EventReadRequest{Cursor: l.epoch + ":0"})
	if len(result.Events) != 0 || !result.Truncated || len(l.events) != 0 {
		t.Fatalf("future event pinned the log: %+v", result)
	}
}

func TestEventLogReleasesDroppedPayloads(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	now := time.Now()
	l.now = func() time.Time { return now }
	dropped := make(chan struct{})
	logEvent(t, l, "old", "", map[string]string{"v": strings.Repeat("x", 8192)})
	runtime.AddCleanup(&l.events[0].event.Data[0], func(c chan struct{}) { close(c) }, dropped)
	now = now.Add(maxEventAge)
	logEvent(t, l, "kept", "", nil)
	now = now.Add(time.Minute)
	if err := l.prune(t.Context()); err != nil || len(l.events) != 1 || l.staleCount != 0 {
		t.Fatal(err, len(l.events), l.staleCount)
	}
	eventuallyTrue(t, func() bool {
		runtime.GC()
		select {
		case <-dropped:
			return true
		default:
			return false
		}
	})
}

func TestEventsAreCommittedInOrder(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	var committed []model.Event // Guarded by the log's writer.
	l.committed = func(event model.Event) { committed = append(committed, event) }
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for range 5 {
				if _, _, err := l.emit(t.Context(), model.Event{Type: fmt.Sprint("t", i), Origin: "api"}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	for i, e := range l.events {
		if committed[i].Seq != uint64(i+1) || committed[i].Type != e.event.Type {
			t.Fatal("commit order", i, committed[i])
		}
	}
	if len(committed) != 20 {
		t.Fatal(len(committed))
	}
}

func TestEventLogConcurrentEmitAndRead(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 5 {
				// Two goroutines share each ID; exactly one stores it.
				if _, _, err := l.emit(t.Context(), model.Event{Type: "load", Origin: "api", ID: fmt.Sprint(i/2, "-", j)}); err != nil {
					t.Error(err)
				}
			}
		})
	}
	var got []model.Event
	cursor := l.epoch + ":0"
	for len(got) < 20 {
		result, err := l.read(t.Context(), model.EventReadRequest{Cursor: cursor, Limit: 3, WaitSeconds: 20}, everyEvent)
		if err != nil || len(result.Events) == 0 {
			t.Fatal(result, err)
		}
		got, cursor = append(got, result.Events...), result.Cursor
	}
	wg.Wait()
	for i, event := range got {
		if event.Seq != uint64(i+1) {
			t.Fatal("reader missed or repeated an event", seqs(got))
		}
	}
	if l.head != 20 {
		t.Fatal("concurrent duplicate stored", l.head)
	}
}

func TestEventAnnouncementsCoalesce(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		a := eventAnnouncer{wake: make(chan struct{}, 1)}
		a.add(model.EventHint{Epoch: "e", Seq: 1}) // No announcer yet: discarded.
		type sent struct {
			at   time.Duration
			hint model.EventHint
		}
		var got []sent
		began := time.Now()
		a.send = func(_ context.Context, hint model.EventHint) error {
			got = append(got, sent{time.Since(began), hint})
			return errors.New("not connected")
		}
		go a.run(ctx)
		add := func(seq uint64, types ...string) { a.add(model.EventHint{Epoch: "e", Seq: seq, Types: types}) }
		add(1, "a")
		synctest.Wait()
		add(3, "b")
		add(2, "a")
		add(4, "b")
		time.Sleep(300 * time.Millisecond)
		for i, typ := range []string{"a", "b", "c", "d", "e", "a"} {
			add(uint64(5+i), typ)
		}
		time.Sleep(300 * time.Millisecond)
		add(11, "a")
		add(12)
		add(13, "a")
		time.Sleep(300 * time.Millisecond)
		add(12) // A head read before event 13 was queued.
		time.Sleep(time.Second)
		cancel()
		synctest.Wait()
		want := []sent{
			{0, model.EventHint{Epoch: "e", Seq: 1, Types: []string{"a"}}},
			{eventHintInterval, model.EventHint{Epoch: "e", Seq: 4, Types: []string{"a", "b"}}},
			{2 * eventHintInterval, model.EventHint{Epoch: "e", Seq: 10}},
			{3 * eventHintInterval, model.EventHint{Epoch: "e", Seq: 13}},
			{4 * eventHintInterval, model.EventHint{Epoch: "e", Seq: 13}},
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("sent %v, want %v", got, want)
		}
	})
}
