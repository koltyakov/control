package client

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/koltyakov/control/internal/model"
)

const (
	// MaxFollowedEventNodes bounds one follow or poll, and the positions in its
	// cursor.
	MaxFollowedEventNodes = 256
	// MaxFollowCursorBytes is above the longest cursor this code produces.
	MaxFollowCursorBytes = 40 << 10

	eventCursorPrefix = "c1."
	// Cursors can come from another orchestrator whose clock is ahead. One from
	// further in the future would hide events until then.
	maxEventCursorSkew = time.Hour
)

// ErrEventCursor means a combined cursor was not produced by this feature or
// was damaged. A cursor that is merely old is valid.
var ErrEventCursor = errors.New("invalid event cursor; use one printed by an earlier event follow or poll")

// eventPositions is a decoded combined cursor: how far each node was read, and
// since when the reader follows events. A node without a position, for example
// because it was offline all along, is read from that time on.
type eventPositions struct {
	since time.Time
	nodes map[string]model.EventCursor
}

func (p eventPositions) encode() string {
	b := []byte{}
	b = binary.AppendVarint(b, p.since.UnixMilli())
	ids := slices.Sorted(maps.Keys(p.nodes))
	b = binary.AppendUvarint(b, uint64(len(ids)))
	for _, id := range ids {
		raw, _ := hex.DecodeString(id) // Positions hold valid stable IDs only.
		cursor := p.nodes[id]
		b = append(b, raw...)
		b = append(b, byte(len(cursor.Epoch)))
		b = append(b, cursor.Epoch...)
		b = binary.AppendUvarint(b, cursor.Seq)
	}
	return eventCursorPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// ValidEventCursor reports whether cursor has the form of a combined cursor.
func ValidEventCursor(cursor string) bool {
	_, err := decodeEventPositions(cursor)
	return err == nil
}

func decodeEventPositions(cursor string) (eventPositions, error) {
	p := eventPositions{nodes: map[string]model.EventCursor{}}
	encoded, ok := bytes.CutPrefix([]byte(cursor), []byte(eventCursorPrefix))
	if !ok || len(cursor) > MaxFollowCursorBytes {
		return p, ErrEventCursor
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(string(encoded))
	if err != nil {
		return p, ErrEventCursor
	}
	r := bytes.NewReader(raw)
	since, err := binary.ReadVarint(r)
	count, countErr := binary.ReadUvarint(r)
	if cmp.Or(err, countErr) != nil || since <= 0 || time.UnixMilli(since).After(time.Now().Add(maxEventCursorSkew)) || count > MaxFollowedEventNodes {
		return p, ErrEventCursor
	}
	p.since = time.UnixMilli(since)
	for range count {
		var id [32]byte
		n, err := r.Read(id[:])
		length, lengthErr := r.ReadByte()
		if err != nil || n != len(id) || lengthErr != nil || int(length) > r.Len() {
			return p, ErrEventCursor
		}
		epoch := make([]byte, length)
		_, _ = r.Read(epoch)
		seq, err := binary.ReadUvarint(r)
		if err != nil || !model.ValidEventID(string(epoch)) {
			return p, ErrEventCursor
		}
		p.nodes[hex.EncodeToString(id[:])] = model.EventCursor{Epoch: string(epoch), Seq: seq}
	}
	if r.Len() != 0 || uint64(len(p.nodes)) != count {
		return p, ErrEventCursor
	}
	return p, nil
}
