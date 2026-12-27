package client

import (
	"encoding/json"
	"errors"
	"net"

	"github.com/koltyakov/control/internal/model"
)

// unsent reports a failure from before the caller's own request was written. It
// replaces the unknown outcome of a read or a grant that only prepared that
// request, and keeps the message, code and cause. A machine that refused the
// grant did refuse the request, so that outcome stays. Use it only where the
// request cannot have left.
func unsent(err error) error {
	if err == nil {
		return nil
	}
	rpc := model.OperationError(err, "not_sent")
	outcome := rpc.Outcome
	if outcome != model.OutcomeNotAccepted {
		outcome = "not_sent"
	}
	return &model.RPCError{Code: rpc.Code, Outcome: outcome, Message: err.Error(), Cause: err}
}

// unsentDial is unsent for an HTTP request that found no server. It fits only
// methods that change something: once any of one was written, it is not repeated
// on another connection, so a failed dial means that nothing was. A GET may be.
func unsentDial(err error) error {
	var dial *net.OpError
	if errors.As(err, &dial) && dial.Op == "dial" {
		return unsent(err)
	}
	return err
}

// toolInput decodes the arguments of an MCP tool.
func toolInput(raw json.RawMessage, value any) error { return unsent(json.Unmarshal(raw, value)) }
