package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/screen"
	"github.com/koltyakov/control/internal/secrets"
	"github.com/koltyakov/control/internal/transport"
)

const (
	screenSignInTimeout = 20 * time.Second
	// A WebRTC viewer checks its path every few seconds, so a silent media
	// stream has lost its browser.
	screenMediaIdle = time.Minute
	// screenSocketBuffer absorbs the packets of a large key frame.
	screenSocketBuffer = 4 << 20
)

func (cfg ScreenConfig) backend() string {
	if cfg.Backend != "" {
		return cfg.Backend
	}
	// Existing profiles used the upstream executable names on all three OSes.
	switch strings.ToLower(filepath.Base(cfg.CLI)) {
	case "tailremote", "tailremote.exe", "tailremote.com":
		return "tailremote"
	}
	return "blooddesk"
}

func (n *Node) registerScreen() error {
	cfg := n.Config.Screen
	if cfg == nil {
		return nil
	}
	if !filepath.IsAbs(cfg.CLI) {
		return errors.New("screen.cli must be an absolute executable path")
	}
	if cfg.Port != 0 && (cfg.Port < 1024 || cfg.Port > 65535) {
		return errors.New("screen.port must be 1024..65535")
	}
	switch cfg.backend() {
	case "blooddesk":
		n.bloodDesk = new(screen.BloodDesk)
		return n.Register(provider{cap: model.Capability{
			Name: "screen.run", InputSchema: model.JSON(screen.Schema()),
			Description: "Control the loopback-only BloodDesk v4 host. Pass args [status], [start] or [stop]. Start shares the real desktop with keyboard and mouse; requires the user's request. Never replay uncertain effects.",
		}, run: n.screenRun})
	case "tailremote":
		n.screenSignIn = make(chan struct{}, 1)
	default:
		return errors.New("screen.backend must be blooddesk or tailremote")
	}
	return n.Register(provider{cap: model.Capability{
		Name: "screen.run", InputSchema: model.JSON(screen.Schema()),
		Description: "Run the installed TailRemote CLI, which hosts this worker's live screen, with structured args: start, status, stop, direct on|off, display add|remove, update, wake. Access codes and configured secrets are masked in output. Hosting shares the real desktop with full input; direct on also opens a listener on the worker's own network. Both need the user's request. Never replay uncertain effects.",
	}, run: n.screenRun})
}

func (n *Node) screenPort() string {
	if port := n.Config.Screen.Port; port != 0 {
		return strconv.Itoa(port)
	}
	return strconv.Itoa(screen.DefaultPort)
}

func (n *Node) screenRun(ctx context.Context, raw json.RawMessage, e Execution) (any, error) {
	r, err := screen.Decode(raw)
	if err != nil {
		return nil, err
	}
	if n.bloodDesk != nil {
		return n.runBloodDesk(ctx, r)
	}
	if err := r.CheckPlatform(runtime.GOOS); err != nil {
		return nil, err
	}
	values, err := n.secretValues()
	if err != nil {
		return nil, errors.New("cannot load worker-local credentials")
	}
	stdout, stderr, exit, err := n.screenCLI(ctx, r.Args, e.Dir)
	if err != nil {
		return nil, err
	}
	key := "data"
	if exit != 0 {
		key = "error"
	}
	clean, err := secrets.NewRedactor(values).JSON(model.JSON(map[string]any{
		"ok": exit == 0, key: map[string]any{"stdout": screen.Redact(stdout)},
		"process": map[string]any{"exitCode": exit, "stderr": screen.Redact(stderr)},
	}))
	if err != nil {
		return nil, errors.New("cannot sanitize TailRemote output")
	}
	if exit != 0 {
		return json.RawMessage(clean), fmt.Errorf(screen.ExitedPrefix+"%d; never replay automatically; sanitized result: %s", exit, clipDiagnostic(string(clean)))
	}
	return json.RawMessage(clean), nil
}

func (n *Node) runBloodDesk(ctx context.Context, r screen.Request) (any, error) {
	if len(r.Args) != 1 || !slices.Contains([]string{"status", "start", "stop"}, r.Args[0]) {
		return nil, errors.New("BloodDesk supports only status, start and stop")
	}
	port := n.Config.Screen.Port
	if port == 0 {
		port = screen.BloodDeskPort
	}
	switch r.Args[0] {
	case "start":
		if n.ctx == nil || n.ctx.Err() != nil {
			return nil, errors.New("the worker is shutting down")
		}
		err := n.bloodDesk.Start(ctx, n.ctx, port, func(lifetime context.Context, args []string) *exec.Cmd {
			return command(lifetime, Command{Command: n.Config.Screen.CLI, Args: args}, n.Config.WorkDir)
		})
		if err != nil {
			return nil, err
		}
	case "stop":
		n.bloodDesk.Stop()
	}
	_, err := n.bloodDesk.Session()
	return map[string]any{"ok": true, "backend": "blooddesk", "running": err == nil, "port": port}, nil
}

// clipDiagnostic bounds sanitized output that a synchronous error carries.
func clipDiagnostic(text string) string {
	const limit = 4096
	if len(text) <= limit {
		return text
	}
	text = text[:limit]
	for !utf8.ValidString(text) {
		text = text[:len(text)-1]
	}
	return text + " [truncated; full sanitized result requires a tracked task]"
}

// screenCLI returns raw output that can contain the access code. Callers must
// redact it before it leaves the worker.
func (n *Node) screenCLI(ctx context.Context, args []string, dir string) (stdout, stderr string, exit int, err error) {
	cmd := command(ctx, Command{Command: n.Config.Screen.CLI, Args: args}, dir)
	out, diagnostics := &capture{}, &capture{}
	cmd.Stdout, cmd.Stderr = out, diagnostics
	err = cmd.Run()
	if ctx.Err() != nil {
		return "", "", 0, fmt.Errorf("TailRemote command cancelled; effects may already have occurred: %w", ctx.Err())
	}
	var exited *exec.ExitError
	switch {
	case errors.As(err, &exited), errors.Is(err, exec.ErrWaitDelay):
		// A host that start left running can keep the output pipes open.
	case err != nil:
		return "", "", 0, errors.New("cannot run the configured screen.cli")
	}
	if out.truncated || diagnostics.truncated {
		return "", "", 0, errors.New("TailRemote output exceeds the limit; effects may already have occurred")
	}
	return strings.ToValidUTF8(out.b.String(), "\uFFFD"), strings.ToValidUTF8(diagnostics.b.String(), "\uFFFD"), cmd.ProcessState.ExitCode(), nil
}

// screenSession signs in to the local Direct listener. The access code grants
// every device on the worker's network the same access, so only the resulting
// session leaves the worker.
func (n *Node) screenSession(ctx context.Context) (screen.Session, error) {
	if n.bloodDesk != nil {
		return n.bloodDesk.Session()
	}
	ctx, cancel := context.WithTimeout(ctx, screenSignInTimeout)
	defer cancel()
	// A view must open while tasks use every execution slot, so its CLI process
	// takes none. One at a time keeps many views from starting many processes.
	select {
	case n.screenSignIn <- struct{}{}:
		defer func() { <-n.screenSignIn }()
	case <-ctx.Done():
		return screen.Session{}, errors.New("another sign-in to TailRemote is still running on this worker")
	}
	args := []string{"status"}
	if runtime.GOOS == "linux" {
		// The Linux status command does not print share links.
		args = []string{"direct", "status"}
	}
	output, _, exit, err := n.screenCLI(ctx, args, n.Config.WorkDir)
	if err != nil {
		return screen.Session{}, err
	}
	port := n.screenPort()
	code, enabled := screen.AccessCode(output, port)
	switch {
	case code != "":
	case enabled == port:
		return screen.Session{}, errors.New("TailRemote's Direct listener is on, but has no network address to share; check the worker's network and control screen run NODE -- status")
	case enabled != "":
		return screen.Session{}, fmt.Errorf("TailRemote's Direct listener uses port %s, but this worker's screen.port is %s", enabled, port)
	case exit != 0:
		return screen.Session{}, errors.New("TailRemote is not running on this worker; start it with control screen host")
	default:
		// On Linux, a stopped host also reports its saved settings with success.
		return screen.Session{}, errors.New("TailRemote is not running on this worker, or its Direct listener is off; start both with control screen host")
	}
	authority := net.JoinHostPort("127.0.0.1", port)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+authority+"/api/auth", strings.NewReader(string(model.JSON(map[string]string{"method": "code", "code": code}))))
	if err != nil {
		return screen.Session{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", "http://"+authority)
	client := &http.Client{
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return screen.Session{}, errors.New("TailRemote's Direct listener does not answer on this worker; if TailRemote is stopped, start it with control screen host")
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	for _, cookie := range response.Cookies() {
		if response.StatusCode == http.StatusOK && cookie.Name == screen.SessionCookie && cookie.Value != "" {
			number, _ := strconv.Atoi(port)
			return screen.Session{Port: number, Cookie: cookie.Value}, nil
		}
	}
	return screen.Session{}, fmt.Errorf("TailRemote refused the sign-in with HTTP %d", response.StatusCode)
}

// serveScreen connects an authorized viewer to the configured screen host.
// Callers choose neither the host nor the HTTP port.
func (n *Node) serveScreen(ctx context.Context, caller string, stream net.Conn, args json.RawMessage) {
	var q screen.OpenRequest
	err := json.Unmarshal(args, &q)
	if err == nil {
		err = n.authorize(ctx, caller, screen.OpenMethod)
	}
	if err == nil && n.Config.Screen == nil {
		err = errors.New("live screen access is not configured on this worker; it requires screen.cli")
	}
	if err == nil {
		err = q.Validate()
	}
	if err == nil && n.bloodDesk != nil && q.Channel == screen.ChannelMedia {
		err = errors.New("BloodDesk carries video over WebSocket")
	}
	if err != nil {
		_ = writeFrame(stream, model.ErrorResponse(model.OperationError(err, "not_sent")))
		return
	}
	workCtx, release, err := n.enterWork(ctx)
	if err != nil {
		_ = writeFrame(stream, model.ErrorResponse(err))
		return
	}
	defer release()
	ctx, cancel := context.WithCancel(workCtx)
	defer cancel()
	kind := "tunnel"
	if q.Channel == screen.ChannelSession {
		kind = "operation"
	}
	activity := n.beginActivity(ctx, kind, screen.OpenMethod, n.executionOwner(ctx, caller), caller)
	defer func() { activity.finish(err) }()
	switch q.Channel {
	case screen.ChannelSession:
		// The caller sends nothing more, so any end of its stream cancels the CLI.
		go func() { var b [1]byte; _, _ = stream.Read(b[:]); cancel() }()
		var session screen.Session
		if session, err = n.screenSession(ctx); err != nil {
			_ = writeFrame(stream, model.ErrorResponse(err))
			return
		}
		err = writeFrame(stream, model.Response{Result: model.JSON(session)})
	case screen.ChannelHTTP:
		activity.phase("connecting")
		var conn net.Conn
		port := n.screenPort()
		if n.bloodDesk != nil {
			var session screen.Session
			if session, err = n.bloodDesk.Session(); err != nil {
				_ = writeFrame(stream, model.ErrorResponse(err))
				return
			}
			port = strconv.Itoa(session.Port)
		}
		conn, err = (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp4", net.JoinHostPort("127.0.0.1", port))
		if err != nil {
			_ = writeFrame(stream, model.ErrorResponse(errors.New("screen listener does not accept connections on this worker")))
			return
		}
		defer func() { _ = conn.Close() }()
		if err = writeFrame(stream, model.Response{Result: model.JSON(map[string]bool{"connected": true})}); err != nil {
			return
		}
		activity.phase("connected")
		Bridge(ctx, &activityConn{Conn: transport.NewDuplexConn(stream), activity: activity}, conn)
	case screen.ChannelMedia:
		if err = writeFrame(stream, model.Response{Result: model.JSON(map[string]bool{"connected": true})}); err != nil {
			return
		}
		activity.phase("connected")
		serveScreenMedia(ctx, &activityConn{Conn: stream, activity: activity}, q.Port)
	}
}

// serveScreenMedia exchanges framed datagrams with one UDP port of this host. Each
// flow has its own socket, so that TailRemote can tell the browser's candidate
// addresses apart and answers return to the one that asked.
func serveScreenMedia(ctx context.Context, stream net.Conn, port int) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	context.AfterFunc(ctx, func() {
		_ = stream.SetDeadline(time.Now())
		_ = stream.Close()
	})
	sender := screen.NewSender(stream)
	wg.Go(func() { defer cancel(); _ = sender.Run(ctx) })

	// Only the browser proves that the viewer still exists.
	var seen atomic.Int64
	seen.Store(time.Now().UnixNano())
	wg.Go(func() {
		defer cancel()
		ticker := time.NewTicker(screenMediaIdle / 4)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if time.Since(time.Unix(0, seen.Load())) > screenMediaIdle {
					return
				}
			}
		}
	})

	target := net.UDPAddrFromAddrPort(netip.AddrPortFrom(screen.MediaAddress(ctx), uint16(port)))
	var flows [screen.MaxFlows]*net.UDPConn
	reader := bufio.NewReaderSize(stream, 64<<10)
	packet := make([]byte, screen.MaxDatagram)
	for {
		flow, size, err := screen.ReadDatagram(reader, packet)
		if err != nil {
			break
		}
		if !screen.WebRTCPacket(packet[:size]) {
			continue
		}
		seen.Store(time.Now().UnixNano())
		if flows[flow] == nil {
			conn, err := net.DialUDP("udp4", nil, target)
			if err != nil {
				slog.Debug("screen media socket", "error", err)
				break
			}
			_ = conn.SetReadBuffer(screenSocketBuffer)
			flows[flow] = conn
			context.AfterFunc(ctx, func() { _ = conn.Close() })
			wg.Go(func() { readScreenFlow(ctx, conn, flow, sender) })
		}
		// UDP may lose packets, and WebRTC recovers from that by itself.
		_, _ = flows[flow].Write(packet[:size])
	}
	if dropped := sender.Dropped(); dropped != 0 {
		slog.Debug("screen media packets dropped", "count", dropped)
	}
}

func readScreenFlow(ctx context.Context, conn *net.UDPConn, flow uint8, sender *screen.Sender) {
	packet := make([]byte, screen.MaxDatagram+1)
	for {
		size, err := conn.Read(packet)
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			// The port refuses packets for a moment while a session starts or
			// ends. The idle limit ends the stream if that lasts.
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
			continue
		}
		sender.Send(flow, packet[:size])
	}
}
