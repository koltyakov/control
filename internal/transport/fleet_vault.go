package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/koltyakov/control/internal/gateway"
	"github.com/koltyakov/control/internal/model"
)

// FleetVaultEnforced reports whether the last authenticated gateway advertised
// fleet vault checks. Receivers then refuse new peer work without a decision.
// It stays set while the gateway is unreachable, so an outage fails closed;
// only a later authentication to a gateway without the check clears it.
func (p *Peer) FleetVaultEnforced() bool { return p.fleetVaultCheck.Load() }

// Errors of CheckFleetVault. With ErrGatewayCredential and ErrFleetVaultStatus the
// gateway answered, and asking again does not help. Every other error means that
// there was no answer: the request failed, timed out, met HTTP 408, 429 or 5xx, or
// its reply was no decision, which is ErrFleetVaultReply.
var (
	ErrGatewayCredential = errors.New("the gateway rejected this machine's credential")
	ErrFleetVaultStatus  = errors.New("the gateway does not answer fleet lock checks")
	ErrFleetVaultReply   = errors.New("the gateway's reply is no fleet lock decision")
)

const maxFleetVaultReply = 4096

// CheckFleetVault asks the authenticated gateway for one decision. Transport
// and non-200 failures are errors; a decision is returned only from a complete
// JSON reply that states it. The caller owns caching and fail-closed admission.
func (p *Peer) CheckFleetVault(ctx context.Context, q model.FleetVaultCheck) (model.FleetVaultDecision, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gateway.URL(p.cfg.Gateway, model.FleetVaultCheckPath), bytes.NewReader(model.JSON(q)))
	if err != nil {
		return model.FleetVaultDecision{}, err
	}
	req.Header.Set("Authorization", "Bearer "+p.cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.cfg.Route.Client(10*time.Second, false).Do(req)
	if err != nil {
		return model.FleetVaultDecision{}, gatewayNetworkError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		err := directoryStatusError("fleet vault check", resp)
		var transient transientGatewayError
		switch {
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			err = fmt.Errorf("%w: %w", err, ErrGatewayCredential)
		case !errors.As(err, &transient):
			err = fmt.Errorf("%w: %w", err, ErrFleetVaultStatus)
		}
		return model.FleetVaultDecision{}, err
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFleetVaultReply+1))
	if err != nil {
		return model.FleetVaultDecision{}, gatewayNetworkError(err)
	}
	if len(data) > maxFleetVaultReply {
		return model.FleetVaultDecision{}, fmt.Errorf("%w: larger than %d bytes", ErrFleetVaultReply, maxFleetVaultReply)
	}
	var reply struct {
		Allowed *bool `json:"allowed"`
		model.FleetVaultDecision
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return model.FleetVaultDecision{}, fmt.Errorf("%w: %w", ErrFleetVaultReply, err)
	}
	if reply.Allowed == nil {
		return model.FleetVaultDecision{}, fmt.Errorf("%w: it does not say whether the request is allowed", ErrFleetVaultReply)
	}
	decision := reply.FleetVaultDecision
	decision.Allowed = *reply.Allowed
	return decision, nil
}
