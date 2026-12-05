package node

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/koltyakov/control/internal/consoleevents"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
)

func latestPage(t *testing.T, l *eventLog, before string, limit int, types ...string) consoleevents.Page {
	t.Helper()
	page, err := l.latest(consoleevents.Query{Before: before, Limit: limit}, func() []string { return types })
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestLatestEventsPageBackwards(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	if page := latestPage(t, l, "", 2, "*"); len(page.Events) != 0 || page.Older != "" || page.Epoch != l.epoch || page.Head != 0 {
		t.Fatal("empty log", page)
	}
	for _, typ := range []string{"vpn.a", "other", "vpn.b", "other", "vpn.c", "vpn.d", "other"} {
		logEvent(t, l, typ, "", nil)
	}
	page := latestPage(t, l, "", 2, "vpn.*")
	if seqs(page.Events) != "6 5" || page.Older != l.epoch+":5" || page.Head != 7 || page.Base != 0 || page.Now.IsZero() {
		t.Fatal("newest page", page)
	}
	if page = latestPage(t, l, page.Older, 2, "vpn.*"); seqs(page.Events) != "3 1" || page.Older != "" {
		t.Fatal("last page", page)
	}
	if page = latestPage(t, l, l.epoch+":1", 2, "vpn.*"); len(page.Events) != 0 || page.Older != "" {
		t.Fatal("before the first event", page)
	}
	if page = latestPage(t, l, "", 2); len(page.Events) != 0 || page.Older != "" {
		t.Fatal("without access", page)
	}
	// A position of another log, or past the end of a restored one, selects
	// nothing here. The newest page lets the reader start over.
	for _, before := range []string{"another:3", l.epoch + ":99"} {
		if page = latestPage(t, l, before, 1, "vpn.*"); seqs(page.Events) != "6" || page.Epoch != l.epoch {
			t.Fatal("foreign position", before, page)
		}
	}
	if l.newest([]string{"vpn.*"}) != 6 || l.newest([]string{"other"}) != 7 || l.newest([]string{"none"}) != 0 {
		t.Fatal("newest matching event")
	}
	l.close()
	if _, err := l.latest(consoleevents.Query{Limit: 1}, func() []string { return []string{"*"} }); !errors.Is(err, errEventsClosed) || l.newest([]string{"*"}) != 0 {
		t.Fatal("closed log", err)
	}
}

// Access is decided after the log was looked at, so an event stored once a share
// ended is never in the page.
func TestLatestEventsDecideAfterSnapshot(t *testing.T) {
	t.Parallel()
	l := testEventLog(t)
	logEvent(t, l, "vpn.a", "", nil)
	page, err := l.latest(consoleevents.Query{Limit: 10}, func() []string { logEvent(t, l, "vpn.b", "", nil); return []string{"*"} })
	if err != nil || seqs(page.Events) != "1" || page.Head != 1 {
		t.Fatal(page, err)
	}
}

// Pages stay within their size whatever the events hold, and still reach every
// event.
func TestLatestEventsFitSealedPage(t *testing.T) {
	t.Parallel()
	l := fastEventLog(t)
	const count = 40
	for range count {
		// Escaping makes each of these bytes six in JSON.
		logEvent(t, l, "big", "", map[string]string{"v": strings.Repeat("<", 2500)})
	}
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	seen, before := uint64(count+1), ""
	for pages := 1; ; pages++ {
		page := latestPage(t, l, before, consoleevents.MaxEvents, "*")
		q := consoleevents.Request{ID: identity.NewID(), Key: private.PublicKey().Bytes(), Query: consoleevents.Query{Before: before, Limit: consoleevents.MaxEvents}}
		if _, err := consoleevents.Seal("node", q, page); err != nil {
			t.Fatal(err)
		}
		for _, e := range page.Events {
			if e.Seq != seen-1 {
				t.Fatal("gap before", seen, e.Seq)
			}
			seen = e.Seq
		}
		if before = page.Older; before == "" {
			if pages < 2 || seen != 1 {
				t.Fatal("pages", pages, "down to", seen)
			}
			return
		}
	}
}

func TestConsoleEventReadChecks(t *testing.T) {
	t.Parallel()
	n := localNode(t, nil)
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	read := func(change func(*consoleevents.Request)) (consoleevents.Page, string) {
		t.Helper()
		q := consoleevents.Request{ID: identity.NewID(), ExpiresAt: time.Now().Add(30 * time.Second).Unix(), Key: private.PublicKey().Bytes(), Query: consoleevents.Query{Limit: 10}}
		if change != nil {
			change(&q)
		}
		reply := n.readConsoleEvents(q)
		if reply.Error != "" {
			if len(reply.Ciphertext) != 0 {
				t.Fatal("refusal with a page")
			}
			return consoleevents.Page{}, reply.Error
		}
		if !reply.Valid() {
			t.Fatal("invalid reply", reply)
		}
		page, err := consoleevents.Open(private, n.Identity.ID, q, reply.Sealed)
		if err != nil {
			t.Fatal(err)
		}
		return page, ""
	}
	refused := func(when, want string, change func(*consoleevents.Request)) {
		t.Helper()
		if _, got := read(change); got != want {
			t.Fatal(when, got)
		}
	}
	share := func(share model.EventShare) { t.Helper(); local(t, t.Context(), n, model.EventsShare, share, nil) }
	for _, typ := range []string{"vpn.down", "secret.rotated", "notice.backup"} {
		local(t, t.Context(), n, model.EventsEmit, model.EventEmitRequest{Type: typ, Data: json.RawMessage(`{"level":"error"}`)}, nil)
	}
	reader := strings.Repeat("a", 64)
	share(model.EventShare{ID: "fleet", Types: []string{"*"}, Fleet: true})
	share(model.EventShare{ID: "reader", Types: []string{"*"}, Readers: []string{reader}})
	refused("shares with workers are not for the console", consoleevents.RefusedNotShared, nil)
	local(t, t.Context(), n, model.EventsUnshare, map[string]string{"id": "fleet"}, nil)
	local(t, t.Context(), n, model.EventsUnshare, map[string]string{"id": "reader"}, nil)

	expires := time.Now().Add(time.Hour)
	share(model.EventShare{ID: "console", Types: []string{"vpn.*"}, Console: true})
	share(model.EventShare{ID: "console-2", Types: []string{"notice.*"}, Console: true, Expires: &expires})
	if len(n.eventShares.access(reader).types) != 0 {
		t.Fatal("a console share admits a worker")
	}
	if page, reason := read(nil); reason != "" || seqs(page.Events) != "3 1" || string(page.Events[0].Data) != `{"level":"error"}` {
		t.Fatal("shared events", page, reason)
	}
	// A share keeps its audience across a restart.
	if stored := openEventShares(n.eventShares.path).shares["console"]; !stored.Console || stored.Fleet || len(stored.Readers) != 0 {
		t.Fatal("stored share", stored)
	}
	refused("expired request", consoleevents.RefusedInvalid, func(q *consoleevents.Request) { q.ExpiresAt = 1 })
	refused("too many events", consoleevents.RefusedInvalid, func(q *consoleevents.Request) { q.Limit = consoleevents.MaxEvents + 1 })

	// A share selects events. The owner still needs permission to read them.
	n.Config.Allow = map[string][]string{}
	refused("allow rules", consoleevents.RefusedDenied, nil)
	n.Config.Allow = map[string][]string{"@orchestrator": {"events.*"}}
	if _, reason := read(nil); reason != "" {
		t.Fatal("allowed read", reason)
	}
	n.Config.Allow = nil
	n.Config.Gateway = "http://untrusted.example.com"
	refused("insecure gateway", consoleevents.RefusedDenied, nil)
	n.Config.Gateway = "http://127.0.0.1:1"

	// Reading observes, so maintenance does not stop it.
	n.work.PauseIfIdle()
	if _, reason := read(nil); reason != "" {
		t.Fatal("read during maintenance", reason)
	}
	n.work.Resume()
	n.eventShares.now = func() time.Time { return expires }
	if page, _ := read(nil); seqs(page.Events) != "1" {
		t.Fatal("expired share", page)
	}
	local(t, t.Context(), n, model.EventsUnshare, map[string]string{"id": "console"}, nil)
	refused("removed share", consoleevents.RefusedNotShared, nil)
}

func TestConsoleEventsNeedReadPermission(t *testing.T) {
	t.Parallel()
	for name, allow := range map[string]map[string][]string{"no rules": {}, "other methods": {"*": {"tasks.*"}}} {
		n := localNode(t, func(cfg *Config) { cfg.Allow = allow })
		if n.consolePositions != nil {
			t.Error(name, "announces console events")
		}
		n.consolePositions.signal() // Does nothing, as for every stored event.
	}
	if n := localNode(t, func(cfg *Config) { cfg.Gateway = "http://untrusted.example.com" }); n.consolePositions != nil {
		t.Error("announces console events to an insecure gateway")
	}
}

type consoleAnnouncement struct {
	at       time.Duration
	position model.ConsoleEventPosition
}

// The announcer reports every change of the position, however it came about, at
// a bounded rate, again to each new connection, and once in a while for nothing.
func TestConsolePositionAnnouncements(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		l, shares := openEventLog(dir+"/log.jsonl", "source"), openEventShares(dir+"/shares.json")
		n := &Node{events: l, eventShares: shares}
		start := time.Now()
		var mu sync.Mutex
		var got []consoleAnnouncement
		var session atomic.Uint64
		session.Store(1)
		a := &consoleAnnouncer{position: n.consoleEventPosition, session: session.Load, interval: time.Second, repeat: 5 * time.Minute, wake: make(chan struct{}, 1),
			send: func(_ context.Context, position model.ConsoleEventPosition) error {
				mu.Lock()
				defer mu.Unlock()
				got = append(got, consoleAnnouncement{time.Since(start), position})
				return nil
			}}
		l.committed = func(model.Event) { a.signal() }
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); a.run(ctx) }()
		expect := func(when string, want ...model.ConsoleEventPosition) {
			t.Helper()
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			if len(got) != len(want) {
				t.Fatal(when, got)
			}
			for i := range want {
				// One a second at most, so that a busy node costs the gateway little.
				if got[i].position != want[i] || i > 0 && got[i].at-got[i-1].at < time.Second {
					t.Fatal(when, got)
				}
			}
			got = nil
		}
		at := func(seq uint64) model.ConsoleEventPosition {
			return model.ConsoleEventPosition{Epoch: l.epoch, Seq: seq}
		}
		settle := func() { time.Sleep(2 * time.Second) }
		expect("first connection", model.ConsoleEventPosition{})
		settle()
		logEvent(t, l, "vpn.a", "", nil)
		settle()
		expect("event without a share")
		if _, err := shares.set(t.Context(), "owner", nil, model.EventShare{ID: "c", Types: []string{"vpn.*"}, Console: true}); err != nil {
			t.Fatal(err)
		}
		settle()
		expect("new share covers a retained event", at(1))
		logEvent(t, l, "other", "", nil)
		settle()
		expect("event outside the share")
		logEvent(t, l, "vpn.b", "", nil)
		synctest.Wait()
		logEvent(t, l, "vpn.c", "", nil)
		logEvent(t, l, "vpn.d", "", nil)
		settle()
		expect("a burst merges", at(3), at(5))
		session.Add(1)
		a.signal()
		settle()
		expect("new connection", at(5))
		time.Sleep(6 * time.Minute)
		expect("repetition", at(5))
		expires := time.Now().Add(10 * time.Second)
		if _, err := shares.set(t.Context(), "owner", nil, model.EventShare{ID: "c", Types: []string{"other"}, Console: true, Expires: &expires}); err != nil {
			t.Fatal(err)
		}
		settle()
		expect("narrower share", at(2))
		time.Sleep(10 * time.Second)
		expect("expired share", model.ConsoleEventPosition{})
		cancel()
		<-done
	})
}

// consoleBrowser is the owner's browser session, as far as reading events goes.
type consoleBrowser struct {
	url    string
	client *http.Client
}

func signInConsole(t *testing.T, gateway string) consoleBrowser {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	b := consoleBrowser{gateway, &http.Client{Jar: jar}}
	const password = "isolated console password"
	for _, q := range []struct {
		method, path string
		body         map[string]string
		status       int
	}{
		{http.MethodPut, "/v1/console/password", map[string]string{"username": "", "password": password}, http.StatusNoContent},
		{http.MethodPost, "/console/api/login", map[string]string{"username": "@operator", "password": password}, http.StatusOK},
	} {
		r, err := http.NewRequestWithContext(t.Context(), q.method, gateway+q.path, bytes.NewReader(model.JSON(q.body)))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", gateway)
		if q.method == http.MethodPut {
			r.Header.Set("Authorization", "Bearer "+testAccount)
		}
		resp, err := b.client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != q.status {
			t.Fatal(q.path, resp.StatusCode, string(body))
		}
	}
	return b
}

func (b consoleBrowser) get(t *testing.T, path string) (int, []byte) {
	t.Helper()
	resp, err := b.client.Get(b.url + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, body
}

func (b consoleBrowser) position(t *testing.T, node string) model.ConsoleEventPosition {
	t.Helper()
	var snapshot model.PoolActivitySnapshot
	if status, body := b.get(t, "/console/api/status"); status != http.StatusOK || json.Unmarshal(body, &snapshot) != nil {
		t.Fatal("status", status, string(body))
	}
	for _, n := range snapshot.Nodes {
		if n.ID == node && n.ConsoleEvents != nil {
			return *n.ConsoleEvents
		}
	}
	return model.ConsoleEventPosition{}
}

// The whole path: an owner shares events with the console through the CLI's
// call, the gateway learns where they stand, and a signed-in browser opens them.
func TestConsoleReadsEventsThroughGateway(t *testing.T) {
	t.Parallel()
	f := newFleetVaultFixture(t, true)
	source := f.second
	f.vault.set(func(v *fakeFleetVault) { v.unlocked = true })
	b := signInConsole(t, source.Config.Gateway)
	at := func(seq uint64) {
		t.Helper()
		want := model.ConsoleEventPosition{}
		if seq != 0 {
			want = model.ConsoleEventPosition{Epoch: source.events.epoch, Seq: seq}
		}
		for deadline := time.Now().Add(20 * time.Second); b.position(t, source.Identity.ID) != want; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("position", b.position(t, source.Identity.ID), "want", want)
			}
		}
	}
	local(t, f.ctx, source, model.EventsEmit, model.EventEmitRequest{Type: "secret.rotated"}, nil)
	if err := f.client.Call(f.ctx, "second", model.EventsShare, model.EventShare{ID: "console", Types: []string{"notice.*"}, Console: true}, nil); err != nil {
		t.Fatal(err)
	}
	local(t, f.ctx, source, model.EventsEmit, model.EventEmitRequest{Type: "notice.backup", Data: json.RawMessage(`{"title":"Backup finished"}`)}, nil)
	at(2)
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	q := consoleevents.Request{ID: identity.NewID(), Key: private.PublicKey().Bytes(), Query: consoleevents.Query{Limit: 10}}
	path := "/console/api/fleet/nodes/" + source.Identity.ID + "/events?limit=10&id=" + q.ID + "&key=" + base64.RawURLEncoding.EncodeToString(q.Key)
	// A fleet lock asks for an allowance of the key that shared events with a
	// worker. The owner's own browser session needs none.
	f.vault.set(func(v *fakeFleetVault) { v.unlocked = false })
	f.allow()
	f.vault.take()
	status, body := b.get(t, path)
	var sealed consoleevents.Sealed
	if status != http.StatusOK || json.Unmarshal(body, &sealed) != nil {
		t.Fatal(status, string(body))
	}
	page, err := consoleevents.Open(private, source.Identity.ID, q, sealed)
	if err != nil || seqs(page.Events) != "2" || string(page.Events[0].Data) != `{"title":"Backup finished"}` || page.Head != 2 {
		t.Fatal(page, err)
	}
	if asked := f.vault.take(); len(asked) != 0 {
		t.Fatal("a browser read asked for an allowance", asked)
	}
	local(t, f.ctx, source, model.EventsUnshare, map[string]string{"id": "console"}, nil)
	at(0)
	if status, body := b.get(t, path); status != http.StatusConflict {
		t.Fatal("removed share", status, string(body))
	}
}
