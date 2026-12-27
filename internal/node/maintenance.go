package node

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/buildinfo"
	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
	"github.com/koltyakov/control/internal/update"
	"github.com/koltyakov/control/internal/upload"
)

type workContextKey struct{}

// probeStopTimeout bounds how long a maintenance reservation or a lease waits
// for cancelled monitor probes. Killing a command normally takes milliseconds.
// The updater reports nothing meanwhile, and its reports stay fresh for eight
// seconds.
const probeStopTimeout = 5 * time.Second

// stopProbes cancels running monitor probes and reports whether they ended. The
// caller has already kept new ones from starting.
func (n *Node) stopProbes() bool {
	ctx, cancel := context.WithTimeout(context.Background(), probeStopTimeout)
	defer cancel()
	return n.work.StopBackground(ctx)
}

func observational(method string) bool {
	if method == "runbooks.list" || method == "runbooks.read" {
		return true
	}
	if method == "diagnostics.get" {
		return true
	}
	switch method {
	case "nodes.list", "nodes.select", "node.describe", "system.info", "capabilities.list", "activities.list", "activities.pool", "tasks.get", "tasks.list", "tasks.page", "tasks.logs", "leases.get", "artifacts.list", "access.list", upload.StatusMethod, model.TaskCheckMethod, model.EventsRead, model.EventsShares, model.EventsSubscriptions, model.MonitorsList:
		return true
	default:
		return false
	}
}

func requiresAdmission(method string) bool {
	return !observational(method) && method != "tasks.cancel" && method != model.CancelTaggedTasks && method != "leases.release" && method != "leases.renew" && method != "access.revoke" && method != model.EventsUnshare && method != model.EventsUnsubscribe && method != model.MonitorsRemove
}

func (n *Node) enterWork(ctx context.Context) (context.Context, func(), error) {
	if owner, _ := ctx.Value(workContextKey{}).(*Node); owner == n {
		return ctx, func() {}, nil
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(n.ctx, cancel)
	release, err := n.work.Enter(ctx)
	if err != nil {
		stop()
		cancel()
		return ctx, nil, err
	}
	return context.WithValue(ctx, workContextKey{}, n), func() { release(); stop(); cancel() }, nil
}

func (n *Node) updateBusy() bool {
	active, _ := n.work.State()
	if active > 0 || n.managedProxy.busy() {
		return true
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.startupChanging || n.leasePending || n.lease != nil && (time.Now().Before(n.lease.Expires) || n.leaseBusy())
}

func (n *Node) pauseForUpdate() bool {
	n.maintenanceMu.Lock()
	defer n.maintenanceMu.Unlock()
	n.mu.Lock()
	changing := n.startupChanging
	n.mu.Unlock()
	if changing {
		return false
	}
	if !n.work.PauseIfIdle() {
		return false
	}
	// Managed proxy tunnels, including pending CONNECT handshakes, are owned
	// work for maintenance. The fence refuses new connections atomically with
	// the idle check; an update never closes an admitted tunnel.
	if !n.managedProxy.fenceIfIdle() {
		n.work.Resume()
		return false
	}
	// Probes give way, but only to a reservation that nothing else prevents.
	if n.updateBusy() || !n.stopProbes() {
		n.managedProxy.unfence()
		n.work.Resume()
		return false
	}
	return true
}

func (n *Node) resumeAfterUpdate() {
	n.maintenanceMu.Lock()
	defer n.maintenanceMu.Unlock()
	n.mu.Lock()
	changing := n.startupChanging
	n.mu.Unlock()
	if !changing {
		n.managedProxy.unfence()
		n.work.Resume()
	}
}

// ConfigureUpdates is called by the executable before Start. Libraries/tests
// cannot accidentally replace their own test runner through an update message.
func (n *Node) ConfigureUpdates(info buildinfo.Info, apply func(string) error) error {
	n.Peer.SetSoftware(info)
	options := update.UpdaterOptions{
		Gateway: n.Config.Gateway, Token: n.Config.Token, Dir: n.Config.DataDir, Software: info, Route: n.route,
		Busy: n.updateBusy, Pause: n.pauseForUpdate, Resume: n.resumeAfterUpdate, Apply: apply,
		Report: func(ctx context.Context, status update.Status) error {
			return n.Peer.SendControl(ctx, "update.status", model.JSON(status))
		},
		UnchangedInterval: func() time.Duration {
			if n.Peer.TelemetryLiveness() {
				return model.UnchangedTelemetryInterval
			}
			return 0
		},
		Session: n.Peer.GatewaySession,
	}
	if proxy := n.Config.GatewayProxy; proxy != nil {
		options.ProxyWorker, options.ProxyURL = proxy.Worker, proxy.URL
		options.ParkGateway, options.ResumeGateway = n.Peer.ParkGateway, n.route.Resume
	}
	updater, err := update.NewUpdater(options)
	if err != nil {
		return err
	}
	n.updater = updater
	n.Peer.SetControlHandler(updater.Receive)
	return nil
}

type workConn struct {
	net.Conn
	release func()
	once    sync.Once
}

func (c *workConn) Close() error { err := c.Conn.Close(); c.once.Do(c.release); return err }

func (c *workConn) CloseWrite() error          { return transport.CloseWrite(c.Conn) }
func (c *workConn) Settle(ctx context.Context) { transport.Settle(ctx, c.Conn) }
