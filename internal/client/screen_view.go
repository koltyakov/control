package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/screen"
	"github.com/koltyakov/control/internal/transport"
)

const (
	screenOpenTimeout = 30 * time.Second
	// screenSignInPause keeps a page that reloads itself from exhausting the
	// failed sign-ins that TailRemote allows.
	screenSignInPause = 5 * time.Second
	screenConnections = 64
	screenUpstream    = 16
	screenSignalLimit = 1 << 20
	screenLinkPath    = "/open/"
	screenOfferPath   = "/api/offer"
)

var (
	errScreenNonLoopback = errors.New("screen view listeners must bind to loopback")
	errScreenAccount     = errors.New("opening a screen requires an account login; explicit local API routing is unsupported")
)

// ScreenViewSpec opens a worker's live screen on this host.
type ScreenViewSpec struct {
	Node   string `json:"node"`
	Listen string `json:"listen,omitempty"`
}

func (s ScreenViewSpec) forward() ForwardSpec {
	return ForwardSpec{Node: s.Node, Listen: s.Listen, Screen: true}
}

// StartScreenView never starts the screen host or changes its settings.
func (c Client) StartScreenView(ctx context.Context, spec ScreenViewSpec) (*Forward, error) {
	return c.StartForward(ctx, spec.forward())
}

func validateScreenForward(spec ForwardSpec) error {
	switch {
	case spec.Reverse || spec.Address != "":
		return errors.New("a screen view takes no destination address and cannot be reversed")
	case spec.AllowNonLoopback:
		return errScreenNonLoopback
	case spec.MaxConnections != 0:
		return errors.New("maxConnections applies only to browser proxies")
	}
	return validateProxyLoopback(spec.Listen, errScreenNonLoopback)
}

// screenView serves the worker's TailRemote page on a loopback listener and
// relays the page's WebRTC media, which would otherwise need a direct route.
// The worker's session stays here: the browser holds only a local cookie.
type screenView struct {
	ctx    context.Context
	open   func(context.Context, screen.OpenRequest) (net.Conn, json.RawMessage, error)
	host   string // The only accepted Host.
	link   string
	cookie http.Cookie
	failed func(error) // Records a problem that the page cannot explain. Optional.

	server    *http.Server
	transport *http.Transport
	proxy     *httputil.ReverseProxy

	mu        sync.Mutex // Held during sign-in, so that one covers all requests.
	session   screen.Session
	signInErr error
	failedAt  time.Time

	relayMu sync.Mutex
	relays  map[int]*screenRelay

	admission sync.Mutex
	wg        sync.WaitGroup
}

func newScreenView(ctx context.Context, listen net.Addr, open func(context.Context, screen.OpenRequest) (net.Conn, json.RawMessage, error)) *screenView {
	_, port, _ := net.SplitHostPort(listen.String())
	v := &screenView{ctx: ctx, open: open, host: listen.String(), link: rand.Text(), relays: map[int]*screenRelay{}}
	// Cookies are shared by all ports of a host, so concurrent views need
	// distinct names. Lax still lets a link in a chat or a document open the view.
	v.cookie = http.Cookie{Name: "control_screen_" + port, Value: rand.Text(), Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode}
	v.transport = &http.Transport{
		DialContext:     v.dial,
		MaxConnsPerHost: screenUpstream, MaxIdleConnsPerHost: screenUpstream,
		// Below TailRemote's own limit, so that requests do not meet a closing
		// connection.
		IdleConnTimeout: 5 * time.Second, DisableCompression: true, MaxResponseHeaderBytes: 64 << 10,
	}
	quiet := log.New(io.Discard, "", 0)
	v.proxy = &httputil.ReverseProxy{
		Transport: v, Rewrite: v.rewrite, ModifyResponse: v.modifyResponse, ErrorLog: quiet,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				v.report(err)
				screenError(w, http.StatusBadGateway, err.Error())
			}
		},
	}
	v.server = &http.Server{
		Handler: v, ErrorLog: quiet, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 32 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	return v
}

func (v *screenView) url() string { return "http://" + v.host + screenLinkPath + v.link }

func (v *screenView) report(err error) {
	if v.failed != nil && v.ctx.Err() == nil {
		v.failed(err)
	}
}

// close follows cancellation of the view's context, which ends its streams.
func (v *screenView) close() {
	_ = v.server.Close()
	v.transport.CloseIdleConnections()
}

// wait joins all requests, streams and relays after cancellation.
func (v *screenView) wait() {
	v.admission.Lock()
	v.admission.Unlock() //nolint:staticcheck // Later requests see the cancellation.
	v.wg.Wait()
}

func (v *screenView) admit() bool {
	v.admission.Lock()
	defer v.admission.Unlock()
	if v.ctx.Err() != nil {
		return false
	}
	v.wg.Add(1)
	return true
}

// openScreen opens one stream that lives until ctx ends or it is closed.
func (c Client) openScreen(ctx context.Context, peer *transport.Peer, target string, request screen.OpenRequest) (net.Conn, json.RawMessage, error) {
	ctx, cancel := context.WithCancel(ctx)
	conn, result, err := openPeerRPC(ctx, peer, target, screen.OpenMethod, request)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()); _ = conn.Close() })
	return &contextConn{Conn: conn, stop: func() bool { stopped := stop(); cancel(); return stopped }}, result, nil
}

// screenStream keeps its view's group busy until it is closed. Closing can
// revoke a grant on the worker, and the HTTP transport does not wait for that.
type screenStream struct {
	*contextConn
	detach func() bool
	close  func() error
}

func (s *screenStream) Close() error {
	s.detach()
	return s.close()
}

// start opens a stream for the life of the view. ctx bounds only its setup.
func (v *screenView) start(ctx context.Context, request screen.OpenRequest) (net.Conn, json.RawMessage, error) {
	if !v.admit() {
		return nil, nil, context.Cause(v.ctx)
	}
	ctx, done := context.WithTimeout(ctx, screenOpenTimeout)
	defer done()
	life, cancel := context.WithCancel(v.ctx)
	stop := context.AfterFunc(ctx, cancel)
	request.Protocol = screen.Protocol
	conn, result, err := v.open(life, request)
	if !stop() && err == nil {
		_ = conn.Close()
		err = context.Cause(ctx)
	}
	if err != nil {
		cancel()
		v.wg.Done()
		return nil, nil, err
	}
	s := &screenStream{contextConn: &contextConn{Conn: conn, stop: func() bool { cancel(); return true }}}
	s.close = sync.OnceValue(func() error { defer v.wg.Done(); return s.contextConn.Close() })
	s.detach = context.AfterFunc(v.ctx, func() { _ = s.close() })
	return s, result, nil
}

func (v *screenView) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	conn, _, err := v.start(ctx, screen.OpenRequest{Channel: screen.ChannelHTTP})
	if err != nil {
		return nil, err
	}
	return transport.NewDuplexConn(conn), nil
}

func (v *screenView) signIn(ctx context.Context) (screen.Session, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.session.Cookie != "" {
		return v.session, nil
	}
	if v.signInErr != nil && time.Since(v.failedAt) < screenSignInPause {
		return screen.Session{}, v.signInErr
	}
	conn, result, err := v.start(ctx, screen.OpenRequest{Channel: screen.ChannelSession})
	if err == nil {
		_ = conn.Close()
		var session screen.Session
		if json.Unmarshal(result, &session) != nil || session.Cookie == "" || session.Port < 1 || session.Port > 65535 {
			err = errors.New("the worker returned an invalid screen session")
		} else {
			v.session, v.signInErr = session, nil
			return session, nil
		}
	}
	if ctx.Err() == nil {
		v.signInErr, v.failedAt = err, time.Now()
	}
	return screen.Session{}, err
}

func (v *screenView) signOut(session screen.Session) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.session == session {
		v.session = screen.Session{}
	}
}

func screenError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	// The TailRemote page shows this field.
	_, _ = w.Write(model.JSON(map[string]string{"error": message}))
}

func (v *screenView) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !v.admit() {
		screenError(w, http.StatusServiceUnavailable, "this screen view is closed")
		return
	}
	defer v.wg.Done()
	// Another name for this address would be a rebound DNS record.
	if r.Host != v.host || r.Method == http.MethodConnect || r.URL.IsAbs() {
		screenError(w, http.StatusForbidden, "open the address that Control printed")
		return
	}
	if link, ok := strings.CutPrefix(r.URL.Path, screenLinkPath); ok {
		if r.Method != http.MethodGet || subtle.ConstantTimeCompare([]byte(link), []byte(v.link)) != 1 {
			screenError(w, http.StatusForbidden, "this screen link is not valid")
			return
		}
		http.SetCookie(w, &v.cookie)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	cookie, err := r.Cookie(v.cookie.Name)
	if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(v.cookie.Value)) != 1 {
		screenError(w, http.StatusForbidden, "open the address that Control printed")
		return
	}
	if !v.sameOrigin(r) {
		screenError(w, http.StatusForbidden, "cross-origin requests cannot use this screen")
		return
	}
	if screenSignal(r) {
		if err := stripOffer(w, r); err != nil {
			screenError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	v.proxy.ServeHTTP(w, r)
}

// sameOrigin rejects pages from other sites and from other local ports, which
// browsers treat as the same site and therefore send this view's cookie to.
func (v *screenView) sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if origin != "http://"+v.host && (origin != "" || !read) {
		return false
	}
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	}
	return read && r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document"
}

// screenSignal reports requests that carry an SDP offer and return an answer.
func screenSignal(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	return r.URL.Path == screenOfferPath || strings.HasPrefix(r.URL.Path, "/api/sessions/") && strings.HasSuffix(r.URL.Path, "/audio")
}

func rewriteSDP(raw []byte, rewrite func(string) (string, error)) ([]byte, error) {
	var body map[string]json.RawMessage
	var sdp string
	if json.Unmarshal(raw, &body) != nil || json.Unmarshal(body["sdp"], &sdp) != nil || sdp == "" {
		return nil, errors.New("the screen session description is invalid")
	}
	sdp, err := rewrite(sdp)
	if err != nil {
		return nil, err
	}
	body["sdp"] = model.JSON(sdp)
	return model.JSON(body), nil
}

func stripOffer(w http.ResponseWriter, r *http.Request) error {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, screenSignalLimit))
	if err != nil {
		return errors.New("the screen offer could not be read")
	}
	raw, err = rewriteSDP(raw, func(sdp string) (string, error) { return screen.StripCandidates(sdp), nil })
	if err != nil {
		return err
	}
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }
	r.Body, _ = r.GetBody()
	r.ContentLength = int64(len(raw))
	r.TransferEncoding = nil
	r.Header.Set("Content-Length", strconv.Itoa(len(raw)))
	return nil
}

func (v *screenView) rewrite(r *httputil.ProxyRequest) {
	r.Out.URL.Scheme = "http"
	r.Out.Header.Del("Cookie")
	r.Out.Header.Del("Referer")
	if screenSignal(r.In) {
		r.Out.Header.Del("Accept-Encoding")
	}
}

// RoundTrip adds the worker's session, and renews it once if TailRemote was
// restarted. A refused request had no effect, so sending it again is safe.
func (v *screenView) RoundTrip(r *http.Request) (*http.Response, error) {
	for renewed := false; ; renewed = true {
		session, err := v.signIn(r.Context())
		if err != nil {
			return nil, err
		}
		out := r.Clone(r.Context())
		if renewed && r.GetBody != nil {
			if out.Body, err = r.GetBody(); err != nil {
				return nil, err
			}
		}
		authority := net.JoinHostPort("127.0.0.1", strconv.Itoa(session.Port))
		out.URL.Host, out.Host = authority, authority
		if out.Header.Get("Origin") != "" {
			out.Header.Set("Origin", "http://"+authority)
		}
		// A standalone TailRemote host on Linux treats loopback callers as its own
		// user, and shows them the access code, unless a proxy names itself.
		out.Header.Set("Forwarded", "for=127.0.0.1")
		out.Header.Set("Cookie", screen.SessionCookie+"="+session.Cookie)
		response, err := v.transport.RoundTrip(out)
		if err != nil {
			return nil, err
		}
		response.Header.Del("Set-Cookie")
		// Wrong operating system passwords are also reported with this status.
		if response.StatusCode != http.StatusUnauthorized || r.URL.Path == "/api/auth" || r.URL.Path == "/api/unlock" {
			return response, nil
		}
		v.signOut(session)
		if renewed || r.Body != nil && r.Body != http.NoBody && r.GetBody == nil {
			return response, nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
		_ = response.Body.Close()
	}
}

func (v *screenView) modifyResponse(response *http.Response) error {
	response.Header.Set("X-Frame-Options", "DENY")
	response.Header.Set("Referrer-Policy", "no-referrer")
	r := response.Request
	if !screenSignal(r) || response.StatusCode != http.StatusOK {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, screenSignalLimit+1))
	_ = response.Body.Close()
	if err != nil || len(raw) > screenSignalLimit {
		return errors.New("the screen answer could not be read")
	}
	raw, err = rewriteSDP(raw, func(sdp string) (string, error) {
		return screen.RewriteAnswer(sdp, func(port int) ([]netip.AddrPort, error) {
			return v.relay(r.Context(), port, r.URL.Path == screenOfferPath)
		})
	})
	if err != nil {
		return fmt.Errorf("relay the screen: %w", err)
	}
	response.Body = io.NopCloser(bytes.NewReader(raw))
	response.ContentLength = int64(len(raw))
	response.TransferEncoding = nil
	response.Header.Set("Content-Length", strconv.Itoa(len(raw)))
	return nil
}
