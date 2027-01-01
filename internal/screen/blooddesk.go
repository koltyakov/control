package screen

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const BloodDeskPort = 21118

// BloodDesk owns a foreground host. Only the worker sees the host PIN and
// native session token. The Control client gets a separate proxy cookie.
type BloodDesk struct {
	mu   sync.Mutex
	host *bloodHost
}

type bloodHost struct {
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	session Session
	pin     string
	address string
	page    []byte
	started chan struct{}
	viewer  chan struct{}
}

func (b *BloodDesk) Session() (Session, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.host == nil || b.host.ctx.Err() != nil || b.host.page == nil {
		return Session{}, errors.New("BloodDesk is stopped; run control screen host")
	}
	return b.host.session, nil
}

func (b *BloodDesk) Stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.host != nil {
		b.host.cancel()
		<-b.host.done
		b.host = nil
	}
}

// Start accepts a platform-specific command factory for process-tree cleanup.
// Startup is bounded by ctx; after readiness the node owns the process.
func (b *BloodDesk) Start(ctx, lifetime context.Context, port int, command func(context.Context, []string) *exec.Cmd) error {
	b.mu.Lock()
	h, err := b.launch(ctx, lifetime, port, command)
	b.mu.Unlock()
	if err != nil || h == nil {
		return err
	}
	ctx, stop := context.WithTimeout(ctx, 70*time.Second)
	defer stop()
	detach := context.AfterFunc(h.ctx, stop)
	defer detach()
	page, err := h.ready(ctx)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil || ctx.Err() != nil || h.ctx.Err() != nil {
		h.cancel()
		<-h.done
		if err != nil {
			return err
		}
		return errors.New("BloodDesk stopped during startup")
	}
	h.page = page
	close(h.started)
	return nil
}

func (b *BloodDesk) launch(ctx, lifetime context.Context, port int, command func(context.Context, []string) *exec.Cmd) (*bloodHost, error) {
	if b.host != nil {
		if b.host.ctx.Err() == nil {
			if b.host.page == nil {
				return nil, errors.New("BloodDesk is starting")
			}
			return nil, nil
		}
		<-b.host.done
		b.host = nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	number, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return nil, err
	}
	address := "127.0.0.1:" + strconv.Itoa(port)
	check, err := net.Listen("tcp4", address)
	if err != nil {
		return nil, errors.New("BloodDesk screen.port is unavailable")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	_ = check.Close()
	if err != nil {
		return nil, err
	}
	hostCtx, cancel := context.WithCancel(lifetime)
	h := &bloodHost{
		ctx: hostCtx, cancel: cancel, done: make(chan struct{}), started: make(chan struct{}),
		address: address, pin: fmt.Sprintf("%06d", number), viewer: make(chan struct{}, 1),
		session: Session{Port: listener.Addr().(*net.TCPAddr).Port, Cookie: rand.Text()},
	}
	cmd := command(hostCtx, []string{"host", "--control-loopback", "--port", strconv.Itoa(port), "--no-shell", "--no-files", "--no-clipboard", "--no-takeover"})
	cmd.Env = append(cmd.Environ(), "BDK_PIN="+h.pin)
	// CLI diagnostics can contain the PIN, a pairing URI and a QR code.
	cmd.Stdout, cmd.Stderr = nil, nil
	if err := cmd.Start(); err != nil {
		cancel()
		_ = listener.Close()
		return nil, errors.New("cannot run the configured BloodDesk screen.cli")
	}
	b.host = h
	server := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 10 * time.Second, MaxHeaderBytes: 32 << 10,
		BaseContext: func(net.Listener) context.Context { return hostCtx }}
	served := make(chan struct{})
	go func() {
		defer close(served)
		select {
		case <-h.started:
		case <-hostCtx.Done():
			_ = listener.Close()
			return
		}
		_ = server.Serve(listener)
		cancel()
	}()
	go func() {
		_ = cmd.Wait()
		cancel()
		_ = server.Close()
		<-served
		close(h.done)
	}()
	return h, nil
}

func bloodHTTP() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (h *bloodHost) ready(ctx context.Context) ([]byte, error) {
	client := bloodHTTP()
	client.Timeout = 2 * time.Second
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			if h.ctx.Err() != nil {
				return nil, errors.New("BloodDesk exited; check the loopback build, port and desktop permissions")
			}
			return nil, fmt.Errorf("waiting for BloodDesk and screen sharing permission: %w", ctx.Err())
		case <-tick.C:
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+h.address+"/", nil)
		if err != nil {
			return nil, err
		}
		res, err := client.Do(req)
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		_ = res.Body.Close()
		if err != nil || res.StatusCode != 200 || !bytes.Contains(raw, []byte(`<meta name="control-blooddesk" content="1">`)) || !bytes.Contains(raw, []byte("</body>")) {
			return nil, errors.New("expected the loopback-only BloodDesk viewer")
		}
		// The worker authenticates on /ws before forwarding the first packet.
		raw = bytes.ReplaceAll(raw, []byte("no_clipboard: false, no_files: false, takeover: true"), []byte("no_clipboard: true, no_files: true, takeover: false"))
		return bytes.Replace(raw, []byte("</body>"), []byte(`<style>#qrTopBtn,#qrPreBtn,#pinInput,#fileBtn,#clipBtn{display:none!important}</style><script>document.getElementById('connectBtn').click()</script></body>`), 1), nil
	}
}

func (h *bloodHost) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(SessionCookie)
	if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(h.session.Cookie)) != 1 {
		http.Error(w, "screen session expired", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(h.page)
	case r.Method == http.MethodGet && r.URL.Path == "/ws" && r.Header.Get("Origin") == "http://"+r.Host && r.Header.Get("Sec-WebSocket-Key") != "":
		h.view(w, r)
	default:
		http.NotFound(w, r)
	}
}

// BloodDesk 3.5.1's browser protocol starts with a BDK1 challenge. Send
// the same PIN proof as its web client; never forward the challenge or token.
func (h *bloodHost) login(ctx context.Context, upstream *websocket.Conn) error {
	kind, challenge, err := upstream.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || !bloodPacket(challenge) || challenge[4] != 3 || len(challenge) < 81 {
		return errors.New("expected BloodDesk challenge")
	}
	hash := sha256.New()
	hash.Write([]byte("BDK-AUTH-V2:"))
	hash.Write(challenge[16:48])
	hash.Write([]byte(":" + h.pin))
	proof := make([]byte, 80)
	copy(proof, "BDK1")
	proof[4], proof[5], proof[12] = 4, 1, 64
	copy(proof[16:], hash.Sum(nil))
	if err := upstream.Write(ctx, websocket.MessageBinary, proof); err != nil {
		return err
	}
	kind, reply, err := upstream.Read(ctx)
	if err != nil || kind != websocket.MessageBinary || !bloodPacket(reply) || reply[4] != 5 {
		return errors.New("BloodDesk authentication failed")
	}
	return nil
}

func bloodPacket(p []byte) bool {
	return len(p) >= 16 && string(p[:4]) == "BDK1" && uint64(binary.LittleEndian.Uint32(p[12:])) == uint64(len(p)-16)
}

func (h *bloodHost) view(w http.ResponseWriter, r *http.Request) {
	select {
	case h.viewer <- struct{}{}:
		defer func() { <-h.viewer }()
	default:
		http.Error(w, "BloodDesk already has a viewer", http.StatusConflict)
		return
	}
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	setup, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	up, _, err := websocket.Dial(setup, "ws://"+h.address+"/ws", &websocket.DialOptions{HTTPClient: bloodHTTP()})
	if err != nil {
		http.Error(w, "BloodDesk unavailable", http.StatusBadGateway)
		return
	}
	defer func() { _ = up.CloseNow() }()
	if h.login(setup, up) != nil {
		http.Error(w, "BloodDesk sign-in failed", http.StatusBadGateway)
		return
	}
	browser, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = browser.CloseNow() }()
	accepted := make([]byte, 16)
	copy(accepted, "BDK1")
	accepted[4] = 5 // AuthOk with no native session token.
	if browser.Write(setup, websocket.MessageBinary, accepted) != nil {
		return
	}
	stop()
	up.SetReadLimit((16 << 20) + 16)
	browser.SetReadLimit(64 << 10)
	var wg sync.WaitGroup
	copyPackets := func(dst, src *websocket.Conn) {
		defer cancel()
		for {
			kind, p, err := src.Read(ctx)
			if err != nil || kind != websocket.MessageBinary || !bloodPacket(p) {
				return
			}
			if src == browser {
				// A viewer can use screen controls, never WebRTC, shell or files.
				switch p[4] {
				case 13, 20, 21, 22, 23, 26, 27, 28, 29, 34, 40:
				default:
					continue
				}
			} else {
				switch p[4] {
				case 10, 11, 12, 14, 16, 17, 41: // Video, monitor information, audio, pong.
				default:
					continue
				}
			}
			if dst.Write(ctx, kind, p) != nil {
				return
			}
		}
	}
	wg.Go(func() { copyPackets(up, browser) })
	copyPackets(browser, up)
	wg.Wait()
}
