// Package consoleevents defines how the fleet owner's browser reads the events
// that a worker shares with the web console. The gateway relays the request and
// the sealed page. It never has the key to open one.
package consoleevents

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/secrets"
)

// Protocol labels key derivation and authenticated data, so that a sealed page
// and a sealed secret can never stand in for each other.
const Protocol = "control-console-events-v1"

// Gateway packet kinds. A gateway that does not advertise console events closes
// the connection of a node that sends one.
const (
	PositionKind = "events.console.position"
	RequestKind  = "events.console.request"
	ResultKind   = "events.console.result"
)

const (
	MaxPositionBytes = 128
	MaxRequestBytes  = 1 << 10
	// MaxResultBytes is above any sealed page of MaxPageBytes in base64.
	MaxResultBytes = 512 << 10

	// MaxEvents and MaxPageBytes bound one page. Every single event fits.
	MaxEvents    = 50
	MaxPageBytes = 256 << 10
	// MaxNodeReads is how many browser reads one worker answers at a time.
	MaxNodeReads = 2
	// pageOverhead is more than everything in a page besides its events.
	pageOverhead = 1 << 10

	nonceBytes = 12
	tagBytes   = 16
)

// EventBudget bounds the encoded events of one page.
const EventBudget = MaxPageBytes - pageOverhead

// Refusals a node can give. No other text of a node crosses the gateway.
const (
	RefusedInvalid   = "invalid"
	RefusedDenied    = "denied"
	RefusedNotShared = "not_shared"
	RefusedBusy      = "busy"
)

// Query selects one page, newest event first. Before is the position of the
// oldest event the reader already has, and empty for the newest page.
type Query struct {
	Before string `json:"before,omitempty"`
	Limit  int    `json:"limit"`
}

// Valid checks bounds and syntax.
func (q Query) Valid() bool {
	if q.Limit < 1 || q.Limit > MaxEvents {
		return false
	}
	if q.Before == "" {
		return true
	}
	_, err := model.ParseEventCursor(q.Before)
	return err == nil
}

// Request is relayed to the worker. ID and Key come from the browser and belong
// to this one request. The gateway sets ExpiresAt.
type Request struct {
	ID        string `json:"id"`
	ExpiresAt int64  `json:"expiresAt"`
	Key       []byte `json:"key"`
	Query
}

// Valid checks everything a worker relies on.
func (q Request) Valid(now time.Time) bool {
	return secrets.ValidRequestID(q.ID) && secrets.ValidDeadline(q.ExpiresAt, now) && secrets.ValidManagementKey(q.Key) && q.Query.Valid()
}

// Sealed is a page that only the browser that asked for it can open. Key is the
// worker's one-time public key.
type Sealed struct {
	Key        []byte `json:"key,omitempty"`
	Nonce      []byte `json:"nonce,omitempty"`
	Ciphertext []byte `json:"ciphertext,omitempty"`
}

// Reply carries either a refusal or a sealed page.
type Reply struct {
	ID    string `json:"id"`
	Error string `json:"error,omitempty"`
	Sealed
}

// Valid checks the shape of a reply, which is all a gateway can see of it.
func (r Reply) Valid() bool {
	if !secrets.ValidRequestID(r.ID) {
		return false
	}
	switch r.Error {
	case "":
		return secrets.ValidManagementKey(r.Key) && len(r.Nonce) == nonceBytes &&
			len(r.Ciphertext) > tagBytes && len(r.Ciphertext) <= MaxPageBytes+tagBytes
	case RefusedInvalid, RefusedDenied, RefusedNotShared, RefusedBusy:
		return len(r.Key)+len(r.Nonce)+len(r.Ciphertext) == 0
	}
	return false
}

// Page is the plaintext: matching events, newest first.
type Page struct {
	Events []model.Event `json:"events"`
	Epoch  string        `json:"epoch"`
	Head   uint64        `json:"head"` // Newest sequence number of the log, 0 when it never held an event.
	Base   uint64        `json:"base"` // Sequence number before the oldest retained event.
	// Older continues before this page. It is empty when no older event that
	// the console may see is retained.
	Older string `json:"older,omitempty"`
	// Now is the source's clock, which dates its events. See EventReadResult.
	Now time.Time `json:"now"`
}

func authenticated(node string, q Request) []byte {
	return []byte(Protocol + "\x00" + node + "\x00" + q.ID + "\x00" + q.Before + "\x00" + strconv.Itoa(q.Limit))
}

func pageCipher(private *ecdh.PrivateKey, public []byte, node string) (cipher.AEAD, error) {
	key, err := ecdh.P256().NewPublicKey(public)
	if err != nil {
		return nil, err
	}
	shared, err := private.ECDH(key)
	if err != nil {
		return nil, err
	}
	derived, err := hkdf.Key(sha256.New, shared, nil, Protocol+"\x00"+node, 32)
	clear(shared)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(derived)
	clear(derived)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts a page for the browser that sent q to node.
func Seal(node string, q Request, page Page) (Sealed, error) {
	plaintext, err := json.Marshal(page)
	if err != nil {
		return Sealed{}, err
	}
	defer clear(plaintext)
	if len(plaintext) > MaxPageBytes {
		return Sealed{}, errors.New("console event page is too large")
	}
	private, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return Sealed{}, err
	}
	aead, err := pageCipher(private, q.Key, node)
	if err != nil {
		return Sealed{}, err
	}
	s := Sealed{Key: private.PublicKey().Bytes(), Nonce: make([]byte, nonceBytes)}
	_, _ = rand.Read(s.Nonce)
	s.Ciphertext = aead.Seal(nil, s.Nonce, plaintext, authenticated(node, q))
	return s, nil
}

// Open is what the browser does in JavaScript.
func Open(private *ecdh.PrivateKey, node string, q Request, s Sealed) (Page, error) {
	if len(s.Nonce) != nonceBytes {
		return Page{}, errors.New("invalid console event page")
	}
	aead, err := pageCipher(private, s.Key, node)
	if err != nil {
		return Page{}, errors.New("invalid console event page")
	}
	plaintext, err := aead.Open(nil, s.Nonce, s.Ciphertext, authenticated(node, q))
	if err != nil {
		return Page{}, errors.New("invalid console event page")
	}
	var page Page
	return page, json.Unmarshal(plaintext, &page)
}

// Decode reads one exact JSON document from the other side of the gateway.
func Decode(data []byte, limit int, value any) bool {
	if len(data) > limit {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	return d.Decode(value) == nil && d.Decode(new(any)) == io.EOF
}
