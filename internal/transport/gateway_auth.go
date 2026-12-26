package transport

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/koltyakov/control/internal/gateway"
)

// GatewayAuth is the part of the gateway's GET /v1/auth reply that a connection
// needs: the credential's fleet and what the gateway supports. It confers no
// authority. The gateway checks the credential and its role again when the peer
// registers.
type GatewayAuth struct {
	UserID            string   `json:"userId"`
	NodeHealth        bool     `json:"nodeHealth"`
	ClientSessions    bool     `json:"clientSessions"`
	ClientOwners      bool     `json:"clientOwners"`
	PeerChannels      bool     `json:"peerChannels"`
	Delegation        bool     `json:"delegation"`
	FleetVaultCheck   bool     `json:"fleetVaultCheck"`
	LargePackets      bool     `json:"largePackets"`
	RelayWindow       bool     `json:"relayWindow"`
	NodeBytes         bool     `json:"nodeBytes"`
	MachineStatePush  bool     `json:"machineStatePush"`
	LANDiscovery      bool     `json:"lanDiscovery"`
	LANView           bool     `json:"lanView"`
	GatewayHeartbeat  bool     `json:"gatewayHeartbeat"`
	GatewayInstance   bool     `json:"gatewayInstance"`
	TelemetryLiveness bool     `json:"telemetryLiveness"`
	RelayDrain        bool     `json:"relayDrain"`
	EventHints        bool     `json:"eventHints"`
	ConsoleEvents     bool     `json:"consoleEvents"`
	GatewayProtocol   int      `json:"gatewayProtocol"`
	TrickleICE        bool     `json:"trickleICE"`
	STUNServers       []string `json:"stunServers"`

	// ReadAt is when the reply arrived. Whoever reads it for Config.Auth sets it.
	ReadAt time.Time `json:"-"`
}

// authReuse is how old a reply may be when the first connection uses it. A
// client reads it right before Start, but can wait for its identity lock in
// between, and the gateway may be replaced meanwhile.
const authReuse = 5 * time.Second

// gatewayAuth returns the reply for the connection that is about to start. Only
// a client's first connection uses the one from Config.Auth. A reconnect always
// asks again, because an upgraded gateway can support something else.
func (p *Peer) gatewayAuth(ctx context.Context, client *http.Client) (GatewayAuth, error) {
	p.mu.Lock()
	first := p.cfg.Auth
	p.cfg.Auth = nil
	p.mu.Unlock()
	if first != nil && p.cfg.Client && time.Since(first.ReadAt) < authReuse {
		return *first, nil
	}
	var auth GatewayAuth
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gateway.URL(p.cfg.Gateway, "/v1/auth"), nil)
	if err != nil {
		return auth, err
	}
	req.Header.Set("Authorization", "Bearer "+p.cfg.Token)
	resp, err := client.Do(req)
	if err != nil {
		return auth, gatewayNetworkError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return auth, gatewayResponseError(resp.StatusCode, "gateway authentication")
	}
	return auth, gatewayNetworkError(json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&auth))
}
