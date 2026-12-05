package consoleevents

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/identity"
	"github.com/koltyakov/control/internal/model"
)

func testRequest(t *testing.T) (*ecdh.PrivateKey, Request) {
	t.Helper()
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return private, Request{ID: identity.NewID(), ExpiresAt: time.Now().Add(30 * time.Second).Unix(), Key: private.PublicKey().Bytes(), Query: Query{Before: "epoch:7", Limit: 50}}
}

// A page opens only with the key of the request it answers, and only as the
// answer to that request.
func TestSealedPageBelongsToOneRequest(t *testing.T) {
	private, q := testRequest(t)
	page := Page{Events: []model.Event{{Seq: 6, ID: "e", Type: "vpn.down", Data: json.RawMessage(`{"title":"private title"}`)}}, Epoch: "epoch", Head: 9, Base: 2, Older: "epoch:6", Now: time.Now().UTC()}
	sealed, err := Seal("node", q, page)
	if err != nil {
		t.Fatal(err)
	}
	reply := Reply{ID: q.ID, Sealed: sealed}
	if wire := string(model.JSON(reply)); !reply.Valid() || strings.Contains(wire, "private") || strings.Contains(wire, "vpn") || strings.Contains(wire, "epoch") {
		t.Fatal("invalid or readable reply", wire)
	}
	opened, err := Open(private, "node", q, sealed)
	if err != nil || string(model.JSON(opened)) != string(model.JSON(page)) {
		t.Fatal("round trip", opened, err)
	}
	other, _ := testRequest(t)
	for name, open := range map[string]func() (Page, error){
		"another key":  func() (Page, error) { return Open(other, "node", q, sealed) },
		"another node": func() (Page, error) { return Open(private, "other", q, sealed) },
		"another request": func() (Page, error) {
			changed := q
			changed.ID = identity.NewID()
			return Open(private, "node", changed, sealed)
		},
		"another position": func() (Page, error) {
			changed := q
			changed.Before = "epoch:8"
			return Open(private, "node", changed, sealed)
		},
		"another limit": func() (Page, error) {
			changed := q
			changed.Limit = 5
			return Open(private, "node", changed, sealed)
		},
		"changed ciphertext": func() (Page, error) {
			changed := sealed
			changed.Ciphertext = append([]byte{sealed.Ciphertext[0] ^ 1}, sealed.Ciphertext[1:]...)
			return Open(private, "node", q, changed)
		},
		"no nonce": func() (Page, error) {
			return Open(private, "node", q, Sealed{Key: sealed.Key, Ciphertext: sealed.Ciphertext})
		},
	} {
		if page, err := open(); err == nil || len(page.Events) != 0 {
			t.Error(name, "opened the page")
		}
	}
}

func TestConsoleEventMessages(t *testing.T) {
	_, q := testRequest(t)
	now := time.Now()
	if !q.Valid(now) {
		t.Fatal("valid request refused")
	}
	if len(model.JSON(q)) > MaxRequestBytes {
		t.Fatal("request exceeds its limit")
	}
	for name, change := range map[string]func(*Request){
		"id": func(q *Request) { q.ID = "short" }, "expired": func(q *Request) { q.ExpiresAt = now.Unix() },
		"far deadline": func(q *Request) { q.ExpiresAt = now.Add(time.Hour).Unix() }, "key": func(q *Request) { q.Key = q.Key[1:] },
		"no limit": func(q *Request) { q.Limit = 0 }, "limit": func(q *Request) { q.Limit = MaxEvents + 1 }, "position": func(q *Request) { q.Before = "nonsense" },
	} {
		changed := q
		change(&changed)
		if changed.Valid(now) {
			t.Error(name, "accepted")
		}
	}
	sealed, err := Seal("node", q, Page{Epoch: "epoch"})
	if err != nil {
		t.Fatal(err)
	}
	for name, reply := range map[string]Reply{
		"text":             {ID: q.ID, Error: "private diagnostic"},
		"refusal and page": {ID: q.ID, Error: RefusedBusy, Sealed: sealed},
		"nothing":          {ID: q.ID},
		"no id":            {Sealed: sealed},
		"too large":        {ID: q.ID, Sealed: Sealed{Key: sealed.Key, Nonce: sealed.Nonce, Ciphertext: make([]byte, MaxPageBytes+tagBytes+1)}},
	} {
		if reply.Valid() {
			t.Error(name, "accepted")
		}
	}
	largest := Reply{ID: q.ID, Sealed: Sealed{Key: sealed.Key, Nonce: sealed.Nonce, Ciphertext: make([]byte, MaxPageBytes+tagBytes)}}
	var decoded Reply
	if data := model.JSON(largest); !largest.Valid() || !Decode(data, MaxResultBytes, &decoded) {
		t.Fatal("largest page does not fit its message", len(data))
	}
	for _, raw := range []string{`{"id":"x","more":1}`, `{} {}`, `{`} {
		if Decode([]byte(raw), MaxRequestBytes, &decoded) {
			t.Error("decoded", raw)
		}
	}
	if Decode([]byte(`{}`), 1, &decoded) {
		t.Error("limit ignored")
	}
}
