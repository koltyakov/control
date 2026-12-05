package node

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/store"
)

// standingSet is what event shares, subscriptions and monitors have in common:
// definitions D that stay in effect without their creator, in one file that is
// replaced as a whole. Replacing it is the commit point of a new or changed
// definition. The creator's authority is checked directly before it and cannot
// end before the definition has its effect, so that nothing appears after a
// revocation has returned. Making the file durable takes longer and decides only
// what the answer says.
//
// Withdrawing a definition takes effect before it is durable, the other way
// round, since it only reduces what this node does. It goes through halt, which
// keeps a write that began earlier from undoing it.
type standingSet[D any] struct {
	path  string
	limit int
	full  error // Refuses definitions that exceed limit together.
	// rename and sync replace the file and make that durable. Tests inject faults.
	rename    func(from, to string) error
	sync      func(dir string) error
	directory *eventDirectory // Also of the file with the states, if there is one.
	// writing is held while the file is replaced, outside mu.
	writing chan struct{}

	id   func(D) string
	live func() []D // Definitions in effect. Caller holds mu.
	// paused returns a definition as a pause leaves it, where D can be paused.
	paused func(D) D
	// drop forgets an expired definition whose place was taken, where expired ones
	// stay listed. Caller holds mu.
	drop func(id string)

	mu sync.Mutex
	// revision counts changes to live; stored is the revision the file holds,
	// or 0 when it holds something else or that is not certain.
	revision, stored uint64
	// removing holds withdrawn definitions that the file may still contain. They
	// do nothing, but stay listed until their removal is stored.
	removing map[string]D
	// unsynced holds IDs without a record that a crash could bring back.
	unsynced map[string]bool
	// halting counts withdrawals that wait for the writer.
	halting map[string]halts
	// adopting is the ID that the holder of writing puts a definition into effect
	// for, from when it reads what that depends on. It comes with the withdrawals of
	// it since then that did not wait for the writer.
	adopting struct {
		id string
		halts
	}
	// committing holds, by ID, steps that a definition has begun and that cannot
	// be taken back: accepting a task, or appending an event. They stay here until
	// they are finished, whatever became of the definition.
	committing map[string][]chan struct{}
	// closing ends the waits for those steps when the node stops.
	closing func() <-chan struct{}
}

type halts struct{ removals, pauses int }

func newStandingSet[D any](path string, limit int, full error, id func(D) string, live func() []D) standingSet[D] {
	return standingSet[D]{path: path, limit: limit, full: full, rename: renameFile, sync: syncDirectory, directory: newEventDirectory(filepath.Dir(path)), writing: make(chan struct{}, 1),
		id: id, live: live, revision: 1, stored: 1, removing: map[string]D{}, unsynced: map[string]bool{}, halting: map[string]halts{}, committing: map[string][]chan struct{}{}, closing: func() <-chan struct{} { return nil }}
}

// lock waits for the writer while the request has authority.
func (s *standingSet[D]) lock(ctx context.Context) error {
	select {
	case s.writing <- struct{}{}:
	case <-ctx.Done():
		return authorityEnded(ctx)
	}
	// Both channels can have been ready.
	if err := authorityEnded(ctx); err != nil {
		s.unlock()
		return err
	}
	return nil
}

// withdrawal is how far a pause or removal got that began.
type withdrawal struct {
	// absent: there is no such record, and nothing to wait for.
	absent bool
	steps  []chan struct{} // What the record had begun by then.
	// unstored is set if the request ended before it got the writer.
	unstored error
}

// halt withdraws one definition at once and then gets the writer, unless it returns
// an absent or unstored one. stop runs with mu held and reports whether there is such
// a record. It runs first without waiting for a write in progress, and again after
// it, for what it published. In between, adoptAs gives the definition no effect that
// stop would have to take back. Only the first needs the request's authority. The
// wait ends with the request or the node, and the withdrawal stays in effect.
func (s *standingSet[D]) halt(ctx context.Context, id string, removal bool, stop func() bool) (withdrawal, error) {
	count := func(h *halts, by int) {
		if removal {
			h.removals += by
		} else {
			h.pauses += by
		}
	}
	waiting := func(by int) {
		h := s.halting[id]
		count(&h, by)
		if s.halting[id] = h; h == (halts{}) {
			delete(s.halting, id)
		}
	}
	var w withdrawal
	if err := s.withdraw(ctx, func() {
		if stop() {
			w.steps = s.stepsLocked(id)
		} else if w.absent = s.absentLocked(id) || !removal && s.adopting.id != id; w.absent {
			return
		}
		waiting(1)
	}); err != nil || w.absent {
		return w, err
	}
	select {
	case s.writing <- struct{}{}:
	default:
		select {
		case s.writing <- struct{}{}:
		case <-ctx.Done():
			w.unstored = errors.New("the request ended while another change was being stored")
		case <-s.closing():
			w.unstored = errEventsClosed
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	waiting(-1)
	if w.unstored == nil {
		stop()
		return w, nil
	}
	if s.adopting.id == id {
		count(&s.adopting.halts, 1)
	}
	w.unstored = eventStorageFailed("unknown", withdrawalUnknown, errors.New(w.unstored.Error()))
	return w, nil
}

// absentLocked reports whether there is nothing to remove for an ID without a record
// in effect: it is not being written, and the file cannot have it. Caller holds mu.
func (s *standingSet[D]) absentLocked(id string) bool {
	_, pending := s.removing[id]
	return !pending && s.adopting.id != id && !s.unsynced[id]
}

// withdraw runs stop with mu held, while the request has authority.
func (s *standingSet[D]) withdraw(ctx context.Context, stop func()) error {
	end, err := beginPublication(ctx)
	if err != nil {
		return err
	}
	defer end()
	s.mu.Lock()
	defer s.mu.Unlock()
	stop()
	return nil
}

func (s *standingSet[D]) unlock() {
	s.mu.Lock()
	s.adopting.id, s.adopting.halts = "", halts{}
	s.mu.Unlock()
	<-s.writing
}

// commitLocked begins a step that cannot be taken back, after its definition was
// found to be in effect. Caller holds mu.
func (s *standingSet[D]) commitLocked(id string) (end func()) {
	done := make(chan struct{})
	s.committing[id] = append(s.committing[id], done)
	return func() {
		s.mu.Lock()
		rest := slices.DeleteFunc(slices.Clone(s.committing[id]), func(other chan struct{}) bool { return other == done })
		if s.committing[id] = rest; len(rest) == 0 {
			delete(s.committing, id)
		}
		s.mu.Unlock()
		close(done)
	}
}

// stepsLocked returns the steps that definitions with these IDs have begun. Caller
// holds mu.
func (s *standingSet[D]) stepsLocked(ids ...string) (steps []chan struct{}) {
	for _, id := range ids {
		steps = append(steps, s.committing[id]...)
	}
	return steps
}

// await waits for steps that were begun. Nothing else of a definition appears if
// these are all it had when it was changed, withdrawn or replaced. A step that hangs
// holds up nobody beyond the request or the node's shutdown.
func (s *standingSet[D]) await(ctx context.Context, steps []chan struct{}) error {
	for _, done := range steps {
		select {
		case <-done:
			continue
		default:
		}
		select {
		case <-done:
		case <-ctx.Done():
			return model.OperationError(ctx.Err(), model.OutcomeNotAccepted)
		case <-s.closing():
			return errEventsClosed
		}
	}
	return nil
}

// settled waits for the steps of an earlier definition after a change took effect,
// and answers for what holds then. err is the result of storing the change. effect
// says what it did. overtaken returns a code if that does not hold any more, and
// what became of the record. If the wait ends early, whether something of the earlier
// definition appears is not known. Caller has released writing, so that a step that
// hangs holds up no other change.
func (s *standingSet[D]) settled(ctx context.Context, err error, steps []chan struct{}, step, effect string, overtaken func() (code, text string)) error {
	unsettled := s.await(ctx, steps) != nil
	s.mu.Lock()
	code, text := overtaken()
	s.mu.Unlock()
	step += " has not settled yet and may still appear"
	switch {
	case code != "":
		if unsettled {
			text += "; " + step
		}
		return &model.RPCError{Code: code, Outcome: "unknown", Message: text, Cause: err}
	case !unsettled:
		return err
	case err != nil:
		return eventStorageFailed("unknown", effect+", but "+step, errors.New(err.Error()))
	}
	return &model.RPCError{Code: model.EventStepPending, Outcome: "unknown", Message: effect + ", but " + step}
}

// overtakenBy tells what became of a record after a change of it, or nothing if the
// change holds. missing is the code for a record that does not exist, and same is set
// for the one that was changed, not a later one with its ID.
func overtakenBy(record, missing string, exists, same, paused, resumed, changed bool) (code, text string) {
	record += " was changed as requested, but has been "
	switch {
	case !exists:
		return missing, record + "removed since and is not in effect"
	case !same:
		return model.EventSuperseded, record + "removed and created again since"
	case paused:
		return model.EventSuperseded, record + "paused since"
	case resumed:
		return model.EventSuperseded, record + "resumed or replaced since and is not paused"
	case changed:
		return model.EventSuperseded, record + "changed again since"
	}
	return "", ""
}

// published is what a write left for a restart to load.
type published int

const (
	publishedOld published = iota
	publishedNew
	// publishedUnknown: the file could not be read back, or holds neither.
	publishedUnknown
)

// publish replaces the file and reports what it holds then. If that is the new
// content, renamed runs before the request's authority can end, and then unsynced, if
// there is one, before that is durable and without the publication. With an error,
// publishedNew means that a crash of the machine can still bring the old content
// back. Caller holds writing.
func (s *standingSet[D]) publish(ctx context.Context, definitions []D, renamed, unsynced func()) (published, error) {
	data, err := json.Marshal(definitions)
	if err != nil {
		return publishedOld, err
	}
	if len(data) > s.limit {
		return publishedOld, s.full
	}
	if err := s.directory.ensure(); err != nil {
		return publishedOld, err
	}
	temporary, err := writeTemporary(s.path, data)
	if err != nil {
		return publishedOld, err
	}
	defer func() { _ = os.Remove(temporary) }()
	before, beforeErr := readBoundedFile(s.path, int64(s.limit))
	result, err := func() (published, error) {
		end, err := beginPublication(ctx)
		if err != nil {
			return publishedOld, err
		}
		defer end()
		if err := s.rename(temporary, s.path); err != nil {
			after, afterErr := readBoundedFile(s.path, int64(s.limit))
			switch {
			case afterErr == nil && bytes.Equal(after, data):
			case afterErr == nil && beforeErr == nil && bytes.Equal(after, before), errors.Is(afterErr, os.ErrNotExist) && errors.Is(beforeErr, os.ErrNotExist):
				return publishedOld, err
			default:
				return publishedUnknown, err
			}
			renamed()
			return publishedNew, err
		}
		renamed()
		return publishedNew, nil
	}()
	if unsynced != nil && result == publishedNew {
		unsynced()
	}
	if err == nil {
		err = s.sync(filepath.Dir(s.path))
	}
	return result, err
}

// writeTemporary syncs data to a new file that can be renamed to path.
func writeTemporary(path string, data []byte) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(path), store.TempPrefix+"*")
	if err != nil {
		return "", err
	}
	// As in store.Bytes, the mode does not depend on the umask.
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// adoptAs stores next and puts it into effect, unless a withdrawal of the same
// definition came first: then it is removed or paused from the start. If it is
// not certain that next was stored, it does not take effect. Caller holds
// writing; effect runs with mu held and counts the change. The expired definitions
// that next takes the place of are dropped together with that, and stay as they are
// if it does not happen. adopted tells which it was: an error can also mean that
// the change is in effect and may not survive a crash. steps are those that what next
// replaced had begun, and not any of next. unsynced can be nil. It runs once next took
// effect, without mu, before that is durable.
func (s *standingSet[D]) adoptAs(ctx context.Context, next D, effect func(D), unsynced func(), reclaimed ...string) (adopted bool, steps []chan struct{}, err error) {
	id := s.id(next)
	s.mu.Lock()
	definitions, revision, gone := s.live(), s.revision, slices.Collect(maps.Keys(s.removing))
	s.mu.Unlock()
	if i := slices.IndexFunc(definitions, func(d D) bool { return s.id(d) == id }); i >= 0 {
		definitions[i] = next
	} else {
		definitions = append(definitions, next)
	}
	// withdrawnLocked tells what happened to next since the write began.
	withdrawnLocked := func() (removed, paused bool) {
		_, removed = s.removing[id]
		return removed || s.halting[id].removals+s.adopting.removals != 0, s.paused != nil && s.halting[id].pauses+s.adopting.pauses != 0
	}
	definitions = slices.DeleteFunc(definitions, func(d D) bool { return s.id(d) != id && slices.Contains(reclaimed, s.id(d)) })
	holds := uint64(0) // The revision that the file has, if it has one.
	result, err := s.publish(ctx, definitions, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		// Another definition can have been withdrawn during the write.
		unchanged := s.revision == revision
		s.stored = 0
		s.forgetLocked(gone)
		for _, id := range reclaimed {
			s.drop(id)
			s.unsynced[id] = true
		}
		delete(s.unsynced, id)
		steps = s.stepsLocked(append([]string{id}, reclaimed...)...)
		switch removed, paused := withdrawnLocked(); {
		case removed:
			s.removing[id] = next
			s.revision++
			unchanged = false
		case paused:
			effect(s.paused(next))
			unchanged = false
		default:
			effect(next)
		}
		if unchanged {
			holds = s.revision
		}
	}, unsynced)
	switch {
	case result == publishedOld:
		return false, nil, eventStorageFailed(model.OutcomeNotAccepted, "nothing was stored", err)
	case result == publishedUnknown:
		s.mu.Lock()
		s.stored = 0
		s.unsynced[id] = true
		s.mu.Unlock()
		return false, nil, eventStorageFailed("unknown", "it is not known whether the change was stored; it is not in effect, but a restart may put it into effect; "+repeatWithdrawal+", or remove the record", err)
	case err != nil:
		state := "it is in effect; " + repeatWithdrawal
		s.mu.Lock()
		if removed, paused := withdrawnLocked(); removed {
			state = "it is not in effect, because the record was removed meanwhile"
		} else if paused {
			state = "the record was paused meanwhile and stays paused"
		}
		s.mu.Unlock()
		return true, steps, eventStorageFailed("unknown", "the change is stored but may not survive a crash; "+state, err)
	}
	s.mu.Lock()
	s.stored = holds
	clear(s.unsynced)
	s.mu.Unlock()
	return true, steps, nil
}

// storeCurrent writes the definitions in effect unless the file has them. It
// completes even if the caller has gone. Caller holds writing.
func (s *standingSet[D]) storeCurrent() error {
	s.mu.Lock()
	definitions, revision, gone, clean := s.live(), s.revision, slices.Collect(maps.Keys(s.removing)), s.stored == s.revision
	s.mu.Unlock()
	if clean {
		return nil
	}
	result, err := s.publish(context.Background(), definitions, func() {
		s.mu.Lock()
		s.forgetLocked(gone)
		s.mu.Unlock()
	}, nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		s.stored = revision
		clear(s.unsynced)
		return nil
	}
	s.stored = 0
	return eventStorageFailed("unknown", map[published]string{
		publishedOld:     "the change is in effect until this node restarts but is not stored; " + repeatWithdrawal,
		publishedNew:     "the change is in effect and stored but may not survive a crash; " + repeatWithdrawal,
		publishedUnknown: withdrawalUnknown,
	}[result], err)
}

const withdrawalUnknown = "the change is in effect until this node restarts; it is not known whether it was stored; " + repeatWithdrawal

// repeatWithdrawal is the advice whenever it is not known whether a change was
// stored. By the time the caller repeats it, the ID can belong to a later
// record, or someone can have changed, paused or resumed the rule.
const repeatWithdrawal = "read the current record first, and repeat the request only if that is still the one to change, with its revision in ifRevision where the method accepts it"

func (s *standingSet[D]) forgetLocked(ids []string) {
	for _, id := range ids {
		delete(s.removing, id)
		s.unsynced[id] = true
	}
}

// eventStorageFailed reports a failed write. An error that already states its
// outcome is a refusal and stays as it is.
func eventStorageFailed(outcome, message string, err error) error {
	var rpc *model.RPCError
	if err == nil || errors.As(err, &rpc) {
		return err
	}
	return &model.RPCError{Code: model.EventStorageFailed, Outcome: outcome, Message: message + ": " + err.Error(), Cause: err}
}

func eventRefused(code, message string) error {
	return &model.RPCError{Code: code, Outcome: model.OutcomeNotAccepted, Message: message}
}

// eventRefusal states for a plain error that the request had no effect. Every
// failure that can come after an effect has a code and an outcome of its own.
func eventRefusal(code string, err error) error {
	var rpc *model.RPCError
	if err == nil || errors.As(err, &rpc) {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return model.OperationError(err, model.OutcomeNotAccepted)
	}
	return &model.RPCError{Code: code, Outcome: model.OutcomeNotAccepted, Message: err.Error(), Cause: err}
}

// eventMethodRefusal is eventRefusal for an error from before a method's own
// handler. Other methods keep their errors: callers of tasks.start, for one,
// act on a refusal that is known to be one.
func eventMethodRefusal(method, code string, err error) error {
	if !strings.HasPrefix(method, "events.") && !strings.HasPrefix(method, "monitors.") {
		return err
	}
	return eventRefusal(code, err)
}

// sameRecord compares records by what would be stored.
func sameRecord(a, b any) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

// removalPending explains a record that is listed but no longer in effect.
const removalPending = "removed, but a restart may undo that because the removal is not stored for certain; remove it again"

// ended is the expiry of such a record in a listing: before every expiry that a live
// definition can have. Whoever compares a listing with what they sent then does not
// take a removed record for it.
func ended(created time.Time) *time.Time { return &created }

func sortedByID[T any](records []T, id func(T) string) []T {
	slices.SortFunc(records, func(a, b T) int { return cmp.Compare(id(a), id(b)) })
	return records
}

// validateActionEnv checks the environment of a standing rule's command. A name
// with an equals sign would set another variable than it says.
func validateActionEnv(env ...map[string]string) error {
	for _, names := range env {
		for name := range names {
			if name == "" || strings.ContainsAny(name, "=\x00") {
				return fmt.Errorf("invalid environment variable name %q", bounded(name, 128))
			}
			// Environment names ignore case on Windows.
			if slices.ContainsFunc(eventEnvNames, func(reserved string) bool { return strings.EqualFold(name, reserved) }) {
				return fmt.Errorf("%s is reserved; it describes an event to its action", name)
			}
		}
	}
	return nil
}
