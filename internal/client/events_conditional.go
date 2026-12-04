package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/koltyakov/control/internal/model"
)

// recordVersion is the version of a share or subscription that a change is
// conditional on. It is only made from a revision a node reported, or means that
// there is no record. The zero value names no version: an empty ifRevision would
// make a write unconditional, so nothing can be sent with it.
type recordVersion struct{ revision string }

var absentRecord = recordVersion{model.EventShareAbsent}

// versionAt accepts a revision from a node's listing or reply.
func versionAt(revision string) (recordVersion, error) {
	if !model.ValidEventID(revision) || revision == model.EventShareAbsent {
		return recordVersion{}, errors.New("the node does not report a usable revision, so the record cannot be changed safely; upgrade the node")
	}
	return recordVersion{revision}, nil
}

func (v recordVersion) condition() (string, error) {
	if v.revision == "" {
		return "", eventInput(errors.New("a change without the version it applies to was not sent"))
	}
	return v.revision, nil
}

// replacedBy returns the version a successful reply reports. A node gives every
// write a new revision. With the former one, another request that read it could
// still undo this write.
func (v recordVersion) replacedBy(revision string) (recordVersion, error) {
	next, err := versionAt(revision)
	if err == nil && next == v {
		err = errors.New("the node kept the revision of the record it replaced, so other requests cannot tell them apart; upgrade the node")
	}
	return next, err
}

// EventReplyInvalid is the code for a reply that reports success but does not
// establish what was stored or removed. The change may have taken effect.
const EventReplyInvalid = "event_reply_invalid"

func eventReplyInvalid(what string, err error) error {
	return &model.RPCError{Code: EventReplyInvalid, Outcome: "unknown", Message: fmt.Sprintf("the reply does not confirm the %s: %v", what, err), Cause: err}
}

func eventReplyUnconfirmed(err error) bool {
	var rpc *model.RPCError
	return errors.As(err, &rpc) && rpc.Code == EventReplyInvalid
}

// write sends one change and decodes its reply, which is invalid if it is
// missing, cut off or malformed. It reads the reply as nodes read requests: from
// the canonical form, where a repeated field has only its last value, and with
// the literals of numbers, which rounding could make equal to others.
func (e Events) write(ctx context.Context, node, method string, params any, what string, result any) error {
	var raw json.RawMessage
	err := e.call(ctx, node, method, params, &raw)
	var malformed *json.SyntaxError
	var rpc *model.RPCError
	if err != nil && (errors.As(err, &rpc) || !errors.As(err, &malformed) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, errEmptyReply)) {
		return err
	}
	if err == nil {
		raw, err = model.CanonicalJSON(raw)
	}
	if err == nil {
		// Unlike a request, a newer node's reply may have more fields.
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		err = d.Decode(result)
	}
	if err != nil {
		return eventReplyInvalid(what, err)
	}
	return nil
}

// sameDefinition compares everything the creator of a subscription decides.
// Nodes store the normalized form and add only who, when and which revision.
// Normalizing gives match numbers of equal decimal value one notation. One that
// a float64 does not hold exactly keeps its literal and equals no valid number.
func sameDefinition(a, b model.EventSubscription) bool {
	form := func(s model.EventSubscription) []byte {
		s = s.Normalize()
		s.Owner, s.Created, s.Revision = "", time.Time{}, ""
		for field, value := range s.Match { // A copy made by Normalize.
			if value == 0.0 {
				s.Match[field] = 0.0 // Matching ignores the sign of zero.
			}
		}
		return model.JSON(s)
	}
	return bytes.Equal(form(a), form(b))
}

// conditionalEvents makes the changes a subscription flow needs. Each one names
// the version it applies to, and each reply is checked before the next step
// relies on it. A reply that fails the check leaves the write uncertain.
type conditionalEvents struct{ events Events }

func (c conditionalEvents) writeShare(ctx context.Context, source string, at recordVersion, share model.EventShare) (model.EventShare, recordVersion, error) {
	var err error
	if share.IfRevision, err = at.condition(); err != nil {
		return model.EventShare{}, recordVersion{}, err
	}
	if err := share.Validate(); err != nil {
		return model.EventShare{}, recordVersion{}, eventInput(err)
	}
	stored, err := c.events.setShare(ctx, source, share)
	if err != nil {
		return model.EventShare{}, recordVersion{}, err
	}
	next, err := at.replacedBy(stored.Revision)
	if err == nil && (stored.ID != share.ID || stored.Fleet || !slices.Equal(stored.Readers, share.Readers) || !sameShareGrant(stored, share)) {
		err = errors.New("it describes another share")
	}
	if err != nil {
		return model.EventShare{}, recordVersion{}, eventReplyInvalid("share", err)
	}
	return stored, next, nil
}

func (c conditionalEvents) removeShare(ctx context.Context, source string, at recordVersion, id string) (EventRemoval, error) {
	revision, err := at.condition()
	if err != nil {
		return EventRemoval{}, err
	}
	return c.events.unshare(ctx, source, model.EventUnshareRequest{ID: id, IfRevision: revision})
}

func (c conditionalEvents) writeSubscription(ctx context.Context, consumer string, at recordVersion, s model.EventSubscription) (model.EventSubscription, error) {
	var err error
	if s.IfRevision, err = at.condition(); err != nil {
		return model.EventSubscription{}, err
	}
	params, err := eventRuleParams(s)
	if err != nil {
		return model.EventSubscription{}, err
	}
	var stored model.EventSubscription
	if err := c.events.write(ctx, consumer, model.EventsSubscribe, params, "subscription", &stored); err != nil {
		return model.EventSubscription{}, err
	}
	// What a former definition needed goes because of this one.
	s.IfRevision = "" // Only part of the request.
	_, err = at.replacedBy(stored.Revision)
	if err == nil {
		err = stored.Validate()
	}
	if err == nil && !sameDefinition(stored, s) {
		err = errors.New("it describes another definition than the one sent")
	}
	if err != nil {
		return model.EventSubscription{}, eventReplyInvalid("subscription", err)
	}
	return stored, nil
}

func (c conditionalEvents) removeSubscription(ctx context.Context, consumer string, at recordVersion, id string) (EventRemoval, error) {
	revision, err := at.condition()
	if err != nil {
		return EventRemoval{}, err
	}
	return c.events.removal(ctx, consumer, model.EventsUnsubscribe, model.EventUnsubscribeRequest{ID: id, IfRevision: revision})
}
