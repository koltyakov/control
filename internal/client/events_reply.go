package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/wire"
)

// Limits for replies about standing records. Decoding JSON of unknown shape can
// take about a hundred times its size in memory, so the bytes the transport
// accepts are not enough of a limit. A node's own limits leave much room: the
// largest record has 64 KiB of arguments and 16 KiB of match fields, at most six
// times that when written with escapes, and 256 positions. Its arguments hold
// fewer than 44,000 values.
const (
	maxEventRecordBytes  = 1 << 20
	maxEventRecordValues = 64 << 10
	// Nodes keep at most 64 records of a kind, in a response of any size.
	maxEventListBytes   = wire.MaxFrame
	maxEventListRecords = 1024
	// The local API's response around a result.
	eventEnvelopeBytes = 4 << 10
)

// EventReplyInvalid is the code for a reply that reports success but does not
// establish what is or was stored or removed. A change may have taken effect.
const EventReplyInvalid = "event_reply_invalid"

func eventReplyInvalid(message string, err error) error {
	return &model.RPCError{Code: EventReplyInvalid, Outcome: "unknown", Message: message + ": " + err.Error(), Cause: err}
}

func eventUnconfirmed(what string, err error) error {
	return eventReplyInvalid("the reply does not confirm the "+what, err)
}

func eventReplyUnconfirmed(err error) bool {
	var rpc *model.RPCError
	return errors.As(err, &rpc) && rpc.Code == EventReplyInvalid
}

// eventStepNote returns what to tell about a change that took effect although the
// node answered with an error, or nothing for any other result. The node stopped
// waiting for something that an earlier definition with this ID had begun. Its
// answer has no record, so what else is needed has to be read.
func eventStepNote(id string, err error) string {
	var rpc *model.RPCError
	if !errors.As(err, &rpc) || rpc.Code != model.EventStepPending {
		return ""
	}
	return fmt.Sprintf("the change is in effect, but an earlier step on %s had not settled when the node answered (%s)", id, rpc.Message)
}

// replyError marks a response to method that arrived and cannot be decoded, as
// opposed to a request or response that was lost. It reads as the error in it.
type replyError struct {
	method string
	err    error
}

func (e *replyError) Error() string { return e.err.Error() }
func (e *replyError) Unwrap() error { return e.err }

// peerReplyError marks a peer's response frame that arrived but is no response.
// The frame's length already excludes anything after it.
func peerReplyError(method string, err error) error {
	var rpc *model.RPCError
	if !errors.As(err, &rpc) || rpc.Outcome == "not_sent" || errors.Is(err, model.ErrReplied) {
		return err
	}
	var syntax *json.SyntaxError
	var mismatch *json.UnmarshalTypeError
	if errors.As(err, &syntax) || errors.As(err, &mismatch) || rpc.Message == "control message exceeds frame limit" {
		return &replyError{method, err}
	}
	return err
}

// exactReply is a result that decides about changes. Calls with it require one
// complete response of limited size, and tell one that is not from a lost one.
type exactReply struct {
	method string
	limit  int
	raw    json.RawMessage
}

// UnmarshalJSON keeps the result as it is.
func (r *exactReply) UnmarshalJSON(raw []byte) error {
	r.raw = bytes.Clone(raw)
	return nil
}

func (r *exactReply) invalid(err error) error { return &replyError{r.method, err} }

// receive reads the local API's response.
func (r *exactReply) receive(body io.Reader) error {
	limit := min(r.limit+eventEnvelopeBytes, wire.MaxFrame)
	raw, err := io.ReadAll(io.LimitReader(body, int64(limit)+1))
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return r.invalid(err)
	}
	if err != nil {
		return err
	}
	if len(raw) > limit {
		return r.invalid(fmt.Errorf("the response exceeds %d bytes", limit))
	}
	if !jsonObject(raw) {
		return r.invalid(errors.New("the response is not an object"))
	}
	var response model.Response
	if err := json.Unmarshal(raw, &response); err != nil { // Refuses trailing data.
		return r.invalid(err)
	}
	if response.Error != "" {
		return response.Err()
	}
	r.raw = response.Result
	return nil
}

func jsonObject(raw []byte) bool {
	return bytes.HasPrefix(bytes.TrimLeft(raw, " \t\r\n"), []byte("{"))
}

// ask sends one request and returns its result, which is complete JSON only if
// decoding it succeeds. An unusable response is a *replyError.
func (e Events) ask(ctx context.Context, node, method string, params any, limit int) (json.RawMessage, error) {
	reply := exactReply{method: method, limit: limit}
	if err := e.call(ctx, node, method, params, &reply); err != nil {
		return nil, err
	}
	if len(reply.raw) > limit {
		return nil, reply.invalid(fmt.Errorf("the result exceeds %d bytes", limit))
	}
	return reply.raw, nil
}

func badEventReply(err error, method string) bool {
	var bad *replyError
	return errors.As(err, &bad) && bad.method == method
}

// write sends one change and decodes its reply.
func (e Events) write(ctx context.Context, node, method string, params any, what string, result any) error {
	raw, err := e.ask(ctx, node, method, params, maxEventRecordBytes)
	if err == nil {
		if err = decodeEventRecord(raw, result); err == nil {
			return nil
		}
	} else if !badEventReply(err, method) {
		return err
	}
	return eventUnconfirmed(what, err)
}

// decodeEventRecord reads a record as nodes read requests: from the canonical
// form, where a repeated field has only its last value, and with the literals of
// numbers, which rounding could make equal to others. Unlike a request, the
// record of a newer node may have more fields.
func decodeEventRecord(raw json.RawMessage, record any) error {
	if len(raw) > maxEventRecordBytes {
		return fmt.Errorf("a record exceeds %d bytes", maxEventRecordBytes)
	}
	if jsonValues(raw) > maxEventRecordValues {
		return fmt.Errorf("a record has more than %d values", maxEventRecordValues)
	}
	if !jsonObject(raw) {
		return errors.New("a record is missing or not an object")
	}
	canonical, err := model.CanonicalJSON(raw)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(canonical))
	d.UseNumber()
	return d.Decode(record)
}

// jsonValues is at least the number of values in raw, without decoding it.
func jsonValues(raw []byte) int {
	values, quoted := 1, false
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case quoted && c == '\\':
			i++
		case c == '"':
			quoted = !quoted
		case !quoted && (c == ',' || c == '[' || c == '{'):
			values++
		}
	}
	return values
}

// listEvents reads all records of one kind. Only one at a time is decoded in
// full, so what it may cost does not grow with the list. Open returns the parts
// of a record that stay decoded and have no shape of their own.
func listEvents[T any](ctx context.Context, e Events, node, method, what string, open func(T) any) ([]T, error) {
	raw, err := e.ask(ctx, node, method, map[string]any{}, maxEventListBytes)
	if err != nil && !badEventReply(err, method) {
		return nil, err
	}
	records := []T{}
	if err == nil {
		err = func() error {
			d := json.NewDecoder(bytes.NewReader(raw))
			if start, err := d.Token(); err != nil || start != json.Delim('[') {
				return errors.New("it is not a list")
			}
			values := 0
			for d.More() {
				var item json.RawMessage
				if err := d.Decode(&item); err != nil {
					return err
				}
				var record T
				if err := decodeEventRecord(item, &record); err != nil {
					return err
				}
				if records = append(records, record); len(records) > maxEventListRecords {
					return fmt.Errorf("it has more than %d records", maxEventListRecords)
				}
				if open != nil {
					if values += jsonValues(model.JSON(open(record))); values > maxEventRecordValues {
						return fmt.Errorf("its records have more than %d values together", maxEventRecordValues)
					}
				}
			}
			if _, err := d.Token(); err != nil {
				return err
			}
			if _, err := d.Token(); !errors.Is(err, io.EOF) {
				return errors.New("something follows the list")
			}
			return nil
		}()
	}
	if err != nil {
		return nil, eventListInvalid(what, err)
	}
	return records, nil
}

func eventListInvalid(what string, err error) error {
	return eventReplyInvalid("the node's list of "+what+" cannot be used", err)
}

// selectEvent returns the one record with an ID, or nil. A change of it depends
// on everything the record says, so check has to accept it.
func selectEvent[T any](records []T, what, id string, idOf func(T) string, check func(T) error) (*T, error) {
	var found *T
	for i := range records {
		if idOf(records[i]) != id {
			continue
		}
		if found != nil {
			return nil, eventListInvalid(what, fmt.Errorf("it has %s twice", id))
		}
		found = &records[i]
	}
	if found != nil {
		if err := check(*found); err != nil {
			return nil, eventListInvalid(what, fmt.Errorf("%s: %s", id, strings.TrimSuffix(err.Error(), ".")))
		}
	}
	return found, nil
}
