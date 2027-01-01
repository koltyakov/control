package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
	"github.com/koltyakov/control/internal/transport/transporttest"
	"github.com/koltyakov/control/internal/wire"
)

// eventRoute answers the requests of a real client from an eventFleet. The
// response to one request can be replaced by other bytes.
type eventRoute struct {
	mu      sync.Mutex
	fleet   *eventFleet
	c       Client
	monitor bool // Whether there is a monitor to remove.
	// damage returns the bytes to send instead of a response.
	damage func(method string, response []byte) []byte
}

func (r *eventRoute) respond(target, method string, params json.RawMessage) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	var value any
	var err error
	if method == model.MonitorsRemove {
		r.fleet.calls = append(r.fleet.calls, method)
		value, r.monitor = EventRemoval{Removed: r.monitor}, false
	} else {
		value, err = r.fleet.call(target, method, params)
	}
	response := model.Response{}
	if err != nil {
		response = model.ErrorResponse(err)
	} else {
		response.Result = model.JSON(value)
	}
	body := []byte(model.JSON(response))
	if r.damage != nil {
		body = r.damage(method, body)
	}
	return body
}

// reset forgets every request, and everything but the rule on the source.
func (r *eventRoute) reset(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	r.fleet.shares, r.fleet.subscriptions, r.monitor, r.damage = map[string][]model.EventShare{}, map[string][]model.EventSubscription{}, true, nil
	r.mu.Unlock()
	if report, err := r.subscribe(t, "source", "old"); err != nil || report.Incomplete() {
		t.Fatal(report, err)
	}
	r.mu.Lock()
	r.fleet.calls = nil
	r.mu.Unlock()
}

func (r *eventRoute) subscribe(t *testing.T, source, typ string) (EventSubscriptionReport, error) {
	s := testSubscription("rule", typ)
	s.Source = source
	return r.c.Events().Subscribe(t.Context(), EventSubscribeRequest{Node: "consumer", Subscription: s})
}

func newLocalEventRoute(t *testing.T) *eventRoute {
	r := &eventRoute{fleet: newEventFleet(t)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		var call model.APICall
		_ = json.NewDecoder(q.Body).Decode(&call)
		if call.Method == "nodes.list" {
			_ = json.NewEncoder(w).Encode(model.Response{Result: model.JSON([]model.Node{{ID: eventSourceID, Name: "source"}, {ID: eventConsumerID, Name: "consumer"}, {ID: eventOtherID, Name: "other"}})})
			return
		}
		_, _ = w.Write(r.respond(call.Target, call.Method, call.Params))
	}))
	t.Cleanup(server.Close)
	r.c = Client{URL: server.URL}
	return r
}

// newPeerEventRoute is an account client and machines that speak the peer
// protocol but write any frame.
func newPeerEventRoute(t *testing.T) *eventRoute {
	const common, account = "events-worker-key-1234567890123", "events-account-key-1234567890123456"
	g, err := gateway.New(t.TempDir(), common, gateway.Options{SuperuserKey: account})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	server := httptest.NewServer(g.Handler())
	t.Cleanup(server.Close)
	r := &eventRoute{fleet: newEventFleet(t)}
	for _, name := range []string{"source", "consumer", "other"} {
		id, err := identity.Load(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		peer := transport.New(transport.Config{Gateway: server.URL, Token: common, Identity: id, RelayOnly: true, Node: model.Node{ID: id.ID, Name: name, PublicKey: id.Public, OS: runtime.GOOS}},
			func(_ string, conn net.Conn) {
				defer func() { _ = conn.Close() }()
				var request model.Request
				if wire.ReadFrame(conn, &request) != nil {
					return
				}
				body := r.respond(id.ID, request.Method, request.Params)
				_, _ = conn.Write(append([]byte{byte(len(body) >> 24), byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body))}, body...))
				_, _ = io.Copy(io.Discard, conn) // Until the client has read it.
			}, transporttest.Loopback())
		t.Cleanup(func() { _ = peer.Close() })
		if err := peer.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	r.c = (Client{}).WithStandalone(t.Context(), StandaloneConfig{
		Gateway: Admin{URL: server.URL, Key: account}, StateDir: t.TempDir(), RelayOnly: true, AccountRouting: true,
		PeerOptions: []transport.Options{transporttest.Loopback()},
	})
	t.Cleanup(func() { _ = r.c.Close() })
	return r
}

// The bytes around a result are as much part of the reply as the result. Any
// flow that meets a response that is not exactly one envelope ends there.
func TestEventFlowsRequireOneCompleteEnvelope(t *testing.T) {
	t.Parallel()
	fill := func(size int) func([]byte) []byte {
		return func(b []byte) []byte {
			return append(slices.Clone(b[:len(b)-1]), []byte(`,"new":"`+strings.Repeat("x", size)+`"}`)...)
		}
	}
	damages := map[string]func([]byte) []byte{
		"trailing text":   func(b []byte) []byte { return append(slices.Clone(b), " junk"...) },
		"second response": func(b []byte) []byte { return append(slices.Clone(b), b...) },
		"trailing brace":  func(b []byte) []byte { return append(slices.Clone(b), '}') },
		"list":            func([]byte) []byte { return []byte(`[]`) },
		"list of it":      func(b []byte) []byte { return []byte("[" + string(b) + "]") },
		"number":          func([]byte) []byte { return []byte(`1`) },
		"string":          func([]byte) []byte { return []byte(`"ok"`) },
		"null":            func([]byte) []byte { return []byte(`null`) },
		"no result":       func([]byte) []byte { return []byte(`{}`) },
		"wrong error":     func(b []byte) []byte { return append([]byte(`{"error":{},`), b[1:]...) },
		"truncated":       func(b []byte) []byte { return b[:len(b)-2] },
		"oversized":       fill(wire.MaxFrame),
	}
	flows := map[string]struct {
		run     func(*testing.T, *eventRoute) error
		methods []string
	}{
		"move": {func(t *testing.T, r *eventRoute) error { _, err := r.subscribe(t, "other", "new"); return err },
			[]string{model.EventsSubscriptions, model.EventsShares, model.EventsShare, model.EventsSubscribe, model.EventsUnshare}},
		"change": {func(t *testing.T, r *eventRoute) error { _, err := r.subscribe(t, "source", "new"); return err },
			[]string{model.EventsSubscriptions, model.EventsShares, model.EventsShare, model.EventsSubscribe}},
		"unsubscribe": {func(t *testing.T, r *eventRoute) error {
			_, err := r.c.Events().Unsubscribe(t.Context(), "consumer", "rule")
			return err
		}, []string{model.EventsSubscriptions, model.EventsShares, model.EventsUnsubscribe, model.EventsUnshare}},
		"unshare": {func(t *testing.T, r *eventRoute) error {
			_, err := r.c.Events().Unshare(t.Context(), "source", "manual")
			return err
		}, []string{model.EventsUnshare}},
		"share": {func(t *testing.T, r *eventRoute) error {
			_, err := r.c.Events().Share(t.Context(), "source", model.EventShare{ID: "manual", Types: []string{"x"}, Fleet: true})
			return err
		}, []string{model.EventsShare}},
		"remove monitor": {func(t *testing.T, r *eventRoute) error {
			_, err := r.c.Events().RemoveMonitor(t.Context(), "consumer", "probe")
			return err
		}, []string{model.MonitorsRemove}},
	}
	for route, open := range map[string]func(*testing.T) *eventRoute{"local": newLocalEventRoute, "account": newPeerEventRoute} {
		t.Run(route, func(t *testing.T) {
			t.Parallel()
			r := open(t)
			for flow, test := range flows {
				for _, method := range test.methods {
					for name, damage := range damages {
						if route == "account" && name == "oversized" && method != test.methods[0] {
							continue // The frame's length is refused before its content.
						}
						r.reset(t)
						r.mu.Lock()
						r.damage = func(called string, response []byte) []byte {
							if called == method {
								return damage(response)
							}
							return response
						}
						r.mu.Unlock()
						err := test.run(t, r)
						r.mu.Lock()
						calls := slices.Clone(r.fleet.calls)
						r.mu.Unlock()
						var rpc *model.RPCError
						if !errors.As(err, &rpc) || rpc.Code != EventReplyInvalid || rpc.Outcome != "unknown" {
							t.Errorf("%s, %s after %s: %v", flow, name, method, err)
						}
						// Only a second listing may follow a bad one.
						if i := slices.Index(calls, method); i < 0 || len(writesAfter(calls[i:], method)) != 0 {
							t.Errorf("%s, %s after %s: went on with %v", flow, name, method, calls)
						}
					}
				}
			}
		})
	}
}

// Refusals keep their own code and outcome, and other callers what they saw.
func TestEventRepliesLeaveOtherErrorsAlone(t *testing.T) {
	t.Parallel()
	for name, open := range map[string]func(*testing.T) *eventRoute{"local": newLocalEventRoute, "account": newPeerEventRoute} {
		r := open(t)
		r.reset(t)
		r.fleet.fail = failMethod(model.EventsUnshare, false, errEventRefused)
		var rpc *model.RPCError
		if _, err := r.c.Events().Unshare(t.Context(), "source", "manual"); !errors.As(err, &rpc) || rpc.Outcome != model.OutcomeNotAccepted || rpc.Code == EventReplyInvalid {
			t.Error(name, "refusal", err)
		}
		r.mu.Lock()
		r.damage = func(_ string, b []byte) []byte { return append(b, " junk"...) }
		r.mu.Unlock()
		var shares []model.EventShare
		target := "source"
		if name == "local" {
			target = eventSourceID // The fleet knows machines by ID.
		}
		err := r.c.Call(t.Context(), target, model.EventsShares, map[string]any{}, &shares)
		if eventReplyUnconfirmed(err) || name == "local" && (err != nil || len(shares) != 1) || name == "account" && err == nil {
			t.Error(name, "another caller", shares, err)
		}
	}
}

// Go merges repeated fields, and nodes do not. What a list says has to be read
// as a node would before a share is chosen by it.
func TestEventListingsWithRepeatedFields(t *testing.T) {
	// repeat puts other values before or after a field of every listed record.
	repeat := func(f *eventFleet, listing, field, repeated string) {
		f.calls = nil
		f.reply = func(_, method string, value any) any {
			raw := string(model.JSON(value))
			if method != listing || raw == "[]" {
				return value
			}
			if strings.Count(raw, field) != 1 {
				f.t.Fatal(raw)
			}
			return json.RawMessage(strings.Replace(raw, field, repeated, 1))
		}
	}
	share := `"share":"` + ruleShare + `"`
	for name, flow := range map[string]func(*eventFleet) (EventSubscriptionReport, error){
		"unsubscribe": func(f *eventFleet) (EventSubscriptionReport, error) {
			return f.events().Unsubscribe(f.t.Context(), "consumer", "rule")
		},
		"move": func(f *eventFleet) (EventSubscriptionReport, error) {
			s := testSubscription("rule", "vpn.up")
			s.Source = "other"
			return f.subscribe("consumer", s)
		},
	} {
		// The record names no share, so none on the former source is this rule's.
		for _, repeated := range []string{share + `,"share":null`, share + `,"share":""`} {
			t.Run(name+", "+repeated[len(share)+1:], func(t *testing.T) {
				f := newEventFleet(t)
				f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
				repeat(f, model.EventsSubscriptions, share, repeated)
				if report, err := flow(f); err != nil || report.Incomplete() {
					t.Fatal(report, err)
				}
				if slices.Contains(f.calls, model.EventsUnshare) || f.share(eventSourceID, ruleShare) == nil {
					t.Fatal("removed a share the record does not name", f.calls)
				}
			})
		}
	}
	invalid := func(t *testing.T, f *eventFleet) {
		t.Helper()
		for name, flow := range map[string]func() (EventSubscriptionReport, error){
			"unsubscribe": func() (EventSubscriptionReport, error) {
				return f.events().Unsubscribe(t.Context(), "consumer", "rule")
			},
			"subscribe": func() (EventSubscriptionReport, error) {
				return f.subscribe("consumer", testSubscription("rule", "vpn.down"))
			},
			"move": func() (EventSubscriptionReport, error) {
				s := testSubscription("rule", "vpn.up")
				s.Source = "other"
				return f.subscribe("consumer", s)
			},
		} {
			f.calls = nil
			_, err := flow()
			var rpc *model.RPCError
			var failed *EventSubscriptionError
			if !errors.As(err, &rpc) || rpc.Code != EventReplyInvalid || rpc.Outcome != "unknown" || !errors.As(err, &failed) || failed.Report.State != EventRuleRefused {
				t.Error(name, err)
			}
			if writes := writesAfter(f.calls, ""); len(writes) != 0 {
				t.Error(name, "went on with", writes)
			}
		}
	}
	// The record the change is about has to be whole.
	for name, test := range map[string]struct{ listing, field, repeated string }{
		"subscription without revision": {model.EventsSubscriptions, `"id":`, `"revision":null,"id":`},
		"subscription revision emptied": {model.EventsSubscriptions, `"state":`, `"revision":"","state":`},
		"subscription revision absent":  {model.EventsSubscriptions, `"state":`, `"revision":"absent","state":`},
		"subscription source emptied":   {model.EventsSubscriptions, `"state":`, `"source":null,"state":`},
		"subscription action emptied":   {model.EventsSubscriptions, `"state":`, `"action":{},"state":`},
		"subscription match inexact":    {model.EventsSubscriptions, `"state":`, `"match":{"n":0.1000000000000000055},"state":`},
		"share revision emptied":        {model.EventsShares, `"id":`, `"new":1,"id":`},
		"share reader emptied":          {model.EventsShares, `"readers":["` + eventConsumerID + `"]`, `"readers":["` + eventConsumerID + `"],"readers":null`},
		"share for the fleet too":       {model.EventsShares, `"id":`, `"fleet":true,"id":`},
		"share types emptied":           {model.EventsShares, `"types":["vpn.up"]`, `"types":["vpn.up"],"types":[]`},
		"share types invalid":           {model.EventsShares, `"types":["vpn.up"]`, `"types":["Not A Type"]`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEventFleet(t)
			f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
			if name == "subscription without revision" {
				f.subscriptions[eventConsumerID][0].Revision = ""
			}
			if name == "share revision emptied" {
				f.shares[eventSourceID][0].Revision = ""
			}
			repeat(f, test.listing, test.field, test.repeated)
			invalid(t, f)
			// Lists are also there to look at.
			if entries, err := f.events().Subscriptions(t.Context(), eventConsumerID); err != nil || len(entries) != 1 {
				t.Error(entries, err)
			}
			if shares, err := f.events().Shares(t.Context(), eventSourceID); err != nil || len(shares) != 1 {
				t.Error(shares, err)
			}
		})
	}
	for name, listing := range map[string]string{"subscription twice": model.EventsSubscriptions, "share twice": model.EventsShares} {
		t.Run(name, func(t *testing.T) {
			f := newEventFleet(t)
			f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
			f.reply = func(_, method string, value any) any {
				if raw := string(model.JSON(value)); method == listing && raw != "[]" {
					return json.RawMessage("[" + raw[1:len(raw)-1] + "," + raw[1:])
				}
				return value
			}
			invalid(t, f)
		})
	}
}

// A newer node may say more, and other people's records are not this client's
// business.
func TestEventListingsForInformation(t *testing.T) {
	f := newEventFleet(t)
	f.mustSubscribe("consumer", testSubscription("rule", "vpn.up"))
	const others = `{"id":"other rule!","source":"","types":null,"match":{"n":0.1000000000000000055},"action":{"capability":"new.kind","new":{}},"new":[{}],"state":{"new":1}}`
	f.reply = func(_, method string, value any) any {
		if raw := string(model.JSON(value)); method == model.EventsSubscriptions {
			return json.RawMessage(strings.TrimSuffix(strings.Replace(raw, `"id":`, `"new":{"id":2},"id":`, 1), "]") + "," + others + "]")
		}
		return value
	}
	entries, err := f.events().Subscriptions(t.Context(), eventConsumerID)
	if err != nil || len(entries) != 2 || entries[0].ID != "rule" || entries[1].Action.Capability != "new.kind" || !strings.Contains(string(model.JSON(entries[1])), "0.1000000000000000055") {
		t.Fatal(string(model.JSON(entries)), err)
	}
	if removed, err := f.events().Unsubscribe(t.Context(), "consumer", "rule"); err != nil || removed.State != EventRuleRemoved {
		t.Fatal(removed, err)
	}
	monitors := func(raw string) ([]model.EventMonitorEntry, error) {
		return (Events{call: func(_ context.Context, _, _ string, _, result any) error { return json.Unmarshal([]byte(raw), result) }}).Monitors(t.Context(), "consumer")
	}
	if entries, err := monitors(`[{"id":"m","type":"a","type":"b","new":1,"probe":{"capability":"exec.run"},"probe":{"new":2},"status":{"state":"ok"}}]`); err != nil || len(entries) != 1 || entries[0].Type != "b" || entries[0].Probe.Capability != "" || entries[0].Status.State != "ok" {
		t.Fatal(entries, err)
	}
	if entries, err := monitors(`[]`); err != nil || entries == nil || len(entries) != 0 {
		t.Fatal("an empty list prints as null", entries, err)
	}
	for _, raw := range []string{`{}`, `null`, `1`, `[1]`, `[null]`, `[[]]`, `[{"id":1}]`} {
		if entries, err := monitors(raw); !eventReplyUnconfirmed(err) {
			t.Errorf("%s: %v %v", raw, entries, err)
		}
	}
}

// hostileJSON returns valid JSON of about a size whose decoding costs most.
func hostileJSON(size int) map[string]string {
	list := func(item string) string {
		return "[" + strings.Repeat(item+",", size/(len(item)+1)) + "0]"
	}
	nested := func(open, shut string) string {
		return list(strings.Repeat(open, 4000) + "0" + strings.Repeat(shut, 4000))
	}
	var fields strings.Builder
	for i := 0; fields.Len() < size; i++ {
		fmt.Fprintf(&fields, `"%x":0,`, i)
	}
	return map[string]string{
		"numbers": list("0"), "objects": list(`{"":0}`), "nested objects": nested(`{"":`, "}"), "nested lists": nested("[", "]"),
		"one number": strings.Repeat("9", size), "many fields": "{" + fields.String() + `"z":0}`,
	}
}

// allocated returns the bytes that f allocates, freed or not.
func allocated(f func()) int {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return int(after.TotalAlloc - before.TotalAlloc)
}

// Canonical JSON of unknown fields costs up to a hundred times their size. No
// reply may make the client pay that for all that the transport accepts.
func TestEventRepliesCostBoundedMemory(t *testing.T) {
	const budget = 64 << 20
	reply := func(raw string) Events {
		return Events{call: func(_ context.Context, _, _ string, _, result any) error {
			result.(*exactReply).raw = json.RawMessage(raw)
			return nil
		}}
	}
	most := 0
	// One record: only what fits its limits is decoded. Flat and nested values
	// are just within them at the first two sizes.
	for _, size := range []int{3 * maxEventRecordValues / 2, 9 * maxEventRecordValues / 2, maxEventRecordBytes - 4096, wire.MaxFrame - 4096} {
		for name, hostile := range hostileJSON(size) {
			e := reply(`{"removed":true,"new":` + hostile + `}`)
			var err error
			used := allocated(func() { _, err = e.Unshare(t.Context(), "source", "manual") })
			most = max(most, used)
			if used > budget {
				t.Fatalf("%s of %d bytes: allocated %d MiB", name, size, used>>20)
			}
			if err != nil && !eventReplyUnconfirmed(err) || err == nil && size > maxEventRecordBytes {
				t.Errorf("%s of %d bytes: %v", name, size, err)
			}
		}
	}
	t.Logf("a record allocates up to %d MiB", most>>20)
	// Records are decoded one by one. The garbage of one can be freed before the
	// next, so what counts for a list is the heap in use.
	for name, hostile := range hostileJSON(maxEventRecordValues) {
		for where, record := range map[string]string{
			"unknown": `{"id":"r","new":` + hostile + `}`,
			"match":   `{"id":"r","match":{"n":` + hostile + `}}`,
			"args":    `{"id":"r","action":{"capability":"x","args":{"n":` + hostile + `}}}`,
		} {
			if where != "match" && name != "objects" {
				continue // The shape matters only to what stays decoded.
			}
			raw := "[" + strings.TrimSuffix(strings.Repeat(record+",", wire.MaxFrame/2/(len(record)+1)), ",") + "]"
			var entries []model.EventSubscriptionEntry
			var err error
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			entries, err = reply(raw).Subscriptions(t.Context(), "consumer")
			runtime.GC()
			runtime.ReadMemStats(&after)
			if kept := int(after.HeapAlloc) - int(before.HeapAlloc); kept > 4*wire.MaxFrame {
				t.Fatalf("%s as %s: the list keeps %d MiB", name, where, kept>>20)
			}
			if err != nil && !eventReplyUnconfirmed(err) {
				t.Errorf("%s as %s: %v", name, where, err)
			}
			runtime.KeepAlive(entries)
		}
	}
	if _, err := reply("["+strings.Repeat("{},", maxEventListRecords)+"{}]").Subscriptions(t.Context(), "consumer"); !eventReplyUnconfirmed(err) {
		t.Error("too many records", err)
	}
	// The local API's response is not even read to its end.
	endless := &countingReader{}
	r := exactReply{method: model.EventsUnshare, limit: maxEventRecordBytes}
	if err := r.receive(endless); !badEventReply(err, model.EventsUnshare) || endless.read > 2*maxEventRecordBytes {
		t.Error("endless response", endless.read, err)
	}
}

type countingReader struct{ read int }

func (r *countingReader) Read(p []byte) (int, error) {
	copy(p, bytes.Repeat([]byte(" "), len(p)))
	r.read += len(p)
	return len(p), nil
}

// The limits leave room for the largest rules that a node stores.
func TestEventRepliesOfTheLargestRulesOnNodes(t *testing.T) {
	t.Parallel()
	cluster := newEventClusterWithTimeout(t, 5*time.Minute, true, "source", "consumer")
	if err := cluster.workers["consumer"].Register(ownerProvider{}); err != nil {
		t.Fatal(err)
	}
	requireSubscriptionRevisions(t, cluster, "consumer")
	match := map[string]any{}
	for i := range model.MaxEventMatchFields {
		match[fmt.Sprint(i)+strings.Repeat("<", 1023)] = strings.Repeat("\x01", 1024)
	}
	expires := time.Now().Add(time.Hour)
	const room = model.MaxEventActionArgsBytes - len(`{"a":""}`)
	for id, args := range map[string]string{
		"escapes": `{"a":"` + strings.Repeat("<", room) + `"}`,
		"numbers": `{"a":[` + strings.Repeat("0,", room/2-1) + `0]}`,
		"lists":   `{"a":[` + strings.Repeat("[],", room/3-1) + `[]]}`,
		"objects": `{"a":[` + strings.Repeat(`{"":0},`, room/7-1) + `0]}`,
	} {
		s := model.EventSubscription{ID: id, Source: "source", Types: []string{"x"}, Match: match, Expires: &expires, Action: model.EventAction{Capability: "test.owner", Args: json.RawMessage(args)}}
		for _, typ := range []string{"x", "y"} { // Created, then replaced.
			s.Types = []string{typ}
			if report, err := cluster.c.Events().Subscribe(cluster.ctx, EventSubscribeRequest{Node: "consumer", Subscription: s}); err != nil || report.Incomplete() {
				t.Fatal(id, typ, err)
			}
		}
	}
	entries, err := cluster.c.Events().Subscriptions(cluster.ctx, "consumer")
	if err != nil || len(entries) != 4 {
		t.Fatal(len(entries), err)
	}
	for _, entry := range entries {
		if removed, err := cluster.c.Events().Unsubscribe(cluster.ctx, "consumer", entry.ID); err != nil || removed.State != EventRuleRemoved || removed.Incomplete() {
			t.Fatal(entry.ID, err)
		}
	}
}
