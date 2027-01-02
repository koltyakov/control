package client

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/koltyakov/control/internal/node"
	"github.com/koltyakov/control/internal/screen"
	"github.com/koltyakov/control/internal/screen/bdk"
)

// Run this test executable as the foreground host. Use the real HTTP upgrade
// and a synthetic video packet so neither test transport needs a desktop.
func init() {
	if os.Getenv("CONTROL_TEST_BLOODDESK") != "1" || len(os.Args) < 5 || os.Args[1] != "host" {
		return
	}
	if strings.Join(os.Args[2:], " ") != "--control-loopback --port "+os.Args[4]+" --no-shell --no-files --no-clipboard --no-takeover" || len(os.Getenv("BDK_PIN")) != 6 || os.Getenv("BDK_PASSWORD") != "" {
		os.Exit(2)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", fakeBloodSocket)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<meta name="control-blooddesk" content="4"><body>const rawSec = pinInput.value;</body>`)
	})
	server := http.Server{Addr: "127.0.0.1:" + os.Args[4], Handler: mux, ReadHeaderTimeout: time.Second}
	_ = server.ListenAndServe()
	os.Exit(1)
}

func bloodFrame(kind byte, payload string) []byte {
	b := make([]byte, 16)
	copy(b, "BDK1")
	b[4] = kind
	binary.LittleEndian.PutUint32(b[12:], uint32(len(payload)))
	return append(b, payload...)
}

func fakeBloodSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	host, err := bdk.Server(ctx, conn, os.Getenv("BDK_PIN"))
	if err != nil {
		return
	}
	send := func(kind byte, data string) error { return host.Write(ctx, bloodFrame(kind, data)) }
	if send(16, "\x01\x00") != nil || send(24, "blocked clipboard") != nil || send(18, "blocked UDP") != nil {
		return
	}
	packet, err := host.Read(ctx)
	if err != nil || string(packet) != string(bloodFrame(21, "\x00\x01")) {
		return
	}
	_ = send(14, "video")
	_, _, _ = conn.Read(ctx)
}

func TestScreenBloodDesk(t *testing.T) {
	for _, relay := range []bool{false, true} {
		t.Run(fmt.Sprintf("relay=%t", relay), func(t *testing.T) {
			t.Setenv("CONTROL_TEST_BLOODDESK", "1")
			t.Setenv("BDK_PASSWORD", "must-not-inherit")
			listener, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := listener.Addr().(*net.TCPAddr).Port
			_ = listener.Close()
			ctx, c, _ := screenWorker(t, relay, port, func(cfg *node.Config) { cfg.Screen.Backend = "" })
			ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			run := func(command string, running bool) {
				t.Helper()
				var result struct {
					Backend string `json:"backend"`
					Running bool   `json:"running"`
				}
				if err := c.Call(ctx, "screen", "screen.run", screen.Request{Args: []string{command}}, &result); err != nil || result.Backend != "blooddesk" || result.Running != running {
					t.Fatalf("%s: %+v, %v", command, result, err)
				}
			}
			run("status", false)
			run("start", true)
			run("start", true)
			f, err := c.StartScreenView(ctx, ScreenViewSpec{Node: "screen"})
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			jar, _ := cookiejar.New(nil)
			client := &http.Client{Jar: jar, Timeout: 10 * time.Second}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.Info().URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			page, err := io.ReadAll(res.Body)
			_ = res.Body.Close()
			if err != nil || res.StatusCode != 200 || !strings.Contains(string(page), "connectBtn") {
				t.Fatalf("viewer page: %d, %v", res.StatusCode, err)
			}
			origin := "http://" + res.Request.URL.Host
			ws, _, err := websocket.Dial(ctx, "ws://"+res.Request.URL.Host+"/ws", &websocket.DialOptions{
				HTTPClient: client, HTTPHeader: http.Header{"Origin": {origin}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ws.CloseNow() }()
			_, rest, _ := strings.Cut(string(page), `const rawSec = "`)
			secret, _, ok := strings.Cut(rest, `";`)
			if !ok || len(secret) < 20 {
				t.Fatal("missing independent viewer secret")
			}
			viewer, err := bdk.Client(ctx, ws, secret)
			if err != nil {
				t.Fatal(err)
			}
			if b, err := viewer.Read(ctx); err != nil || string(b) != string(bloodFrame(16, "\x01\x00")) {
				t.Fatalf("expected encrypted monitor information: %v", err)
			}
			for _, kind := range []byte{19, 24, 30, 35, 21} {
				if err := viewer.Write(ctx, bloodFrame(kind, "\x00\x01")); err != nil {
					t.Fatal(err)
				}
			}
			if b, err := viewer.Read(ctx); err != nil || string(b) != string(bloodFrame(14, "video")) {
				t.Fatalf("expected video after mouse down: %v", err)
			}
			run("stop", false)
			if _, _, err := ws.Read(ctx); err == nil || ctx.Err() != nil {
				t.Fatalf("stop did not close the viewer: %v", err)
			}
		})
	}
}
