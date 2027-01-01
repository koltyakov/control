package node

import (
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/screen"
	"github.com/koltyakov/control/internal/transport/transporttest"
)

func TestScreenOptInAndValidation(t *testing.T) {
	advertised := func(n *Node) bool {
		for _, capability := range n.Capabilities() {
			if capability.Name == "screen.run" {
				return true
			}
		}
		return false
	}
	if advertised(localNode(t, nil)) {
		t.Error("screen enabled without configuration")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if !advertised(localNode(t, func(c *Config) { c.Screen = &ScreenConfig{CLI: exe} })) {
		t.Error("configured screen is not advertised")
	}
	for _, invalid := range []ScreenConfig{{}, {CLI: "tailremote"}, {CLI: exe, Port: 80}, {CLI: exe, Port: 65536}, {CLI: exe, Backend: "unknown"}} {
		n, err := New(Config{Name: "invalid", Gateway: "http://127.0.0.1:1", Token: testToken, DataDir: t.TempDir(), WorkDir: t.TempDir(), Screen: &invalid})
		if err == nil {
			_ = n.Close()
			t.Errorf("accepted %+v", invalid)
		}
	}
}

func TestScreenBackendSelection(t *testing.T) {
	for _, name := range []string{"tailremote", "TailRemote", "tailremote.com", "TailRemote.exe"} {
		if (ScreenConfig{CLI: filepath.Join(t.TempDir(), name)}).backend() != "tailremote" {
			t.Errorf("lost compatibility with %s", name)
		}
	}
	n := localNode(t, func(c *Config) { c.Screen = &ScreenConfig{CLI: filepath.Join(t.TempDir(), "blooddesk-control")} })
	status, err := n.screenRun(t.Context(), json.RawMessage(`{"args":["status"]}`), Execution{})
	if err != nil || string(model.JSON(status)) != `{"backend":"blooddesk","ok":true,"port":21118,"running":false}` {
		t.Fatalf("default status = %v: %v", status, err)
	}
	for _, args := range [][]string{{"direct", "on"}, {"start", "--public"}, {"shell"}, {"host"}} {
		if _, err := n.screenRun(t.Context(), model.JSON(screen.Request{Args: args}), Execution{}); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestScreenOpenRequiresPermissionAndConfiguration(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source, _, _ := cluster(t, true, func(i int, cfg *Config) {
		switch i {
		case 1:
			cfg.Screen = &ScreenConfig{CLI: exe}
			cfg.Allow = map[string][]string{"source": {"screen.run", "tcp.open"}}
		case 2:
			cfg.Allow = map[string][]string{"source": {screen.OpenMethod}}
		}
	}, transporttest.Loopback())
	request := screen.OpenRequest{Protocol: screen.Protocol, Channel: screen.ChannelMedia, Port: 50000}
	for target, want := range map[string]string{"worker": "not authorized for screen.open", "consumer": "not configured"} {
		conn, _, err := testOpen(t, source, t.Context(), target, screen.OpenMethod, request)
		if err == nil {
			_ = conn.Close()
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", target, err, want)
		}
	}
	if err := source.Call(t.Context(), "worker", screen.OpenMethod, request, nil); err == nil || !strings.Contains(err.Error(), "control screen view") {
		t.Errorf("JSON call to a stream: %v", err)
	}
	if err := localNode(t, nil).Register(provider{cap: model.Capability{Name: screen.OpenMethod, InputSchema: json.RawMessage(`{}`)}}); err == nil {
		t.Error("a provider took the name of the stream")
	}
}

func TestScreenRunMasksCodesAndReportsFailure(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent")
	n := localNode(t, func(c *Config) { c.Screen = &ScreenConfig{CLI: missing, Backend: "tailremote"} })
	if _, err := n.screenRun(t.Context(), model.JSON(screen.Request{Args: []string{"status"}}), Execution{Dir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "screen.cli") {
		t.Errorf("missing executable: %v", err)
	}
	if _, err := n.screenRun(t.Context(), json.RawMessage(`{"args":["panel"]}`), Execution{Dir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "foreground") {
		t.Errorf("foreground command: %v", err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(screenFailVariable, "1")
	n = localNode(t, func(c *Config) { c.Screen = &ScreenConfig{CLI: exe, Backend: "tailremote"} })
	result, err := n.screenRun(t.Context(), model.JSON(screen.Request{Args: []string{"start"}}), Execution{Dir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "exited with code 3") || !strings.Contains(err.Error(), "no desktop session") {
		t.Errorf("failed command: %v", err)
	}
	text := string(model.JSON(result))
	if !strings.Contains(text, `"exitCode":3`) || !strings.Contains(text, `"ok":false`) || strings.Contains(text+err.Error(), "A3K9M7") {
		t.Errorf("result = %s, %v", text, err)
	}
}

const (
	screenHangFile     = "CONTROL_TEST_SCREEN_HANG"
	screenFailVariable = "CONTROL_TEST_SCREEN_FAIL"
)

// This test executable stands in for a TailRemote CLI that fails or does not
// return.
func init() {
	if len(os.Args) < 2 || strings.HasPrefix(os.Args[1], "-test.") {
		return
	}
	if os.Getenv(screenFailVariable) != "" {
		_, _ = os.Stdout.WriteString("Direct:   enabled (port 7444)\n  - http://192.0.2.7:7444/t/A3K9M7\n")
		_, _ = os.Stderr.WriteString("no desktop session\nToken: A3K9M7\n")
		os.Exit(3)
	}
	if path := os.Getenv(screenHangFile); path != "" {
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		_, _ = f.WriteString("x")
		_ = f.Close()
		time.Sleep(time.Minute)
		os.Exit(0)
	}
}

func TestScreenSignInIsSerializedAndEndsWithItsCaller(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(t.TempDir(), "started")
	t.Setenv(screenHangFile, started)
	n := localNode(t, func(c *Config) { c.Screen = &ScreenConfig{CLI: exe, Backend: "tailremote"} })
	processes := func() int { data, _ := os.ReadFile(started); return len(data) }
	open := func() (net.Conn, chan struct{}) {
		caller, stream := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() { _ = stream.Close() }()
			n.serveScreen(t.Context(), n.Identity.ID, stream, model.JSON(screen.OpenRequest{Protocol: screen.Protocol, Channel: screen.ChannelSession}))
		}()
		return caller, done
	}
	waitFor := func(count int) {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); processes() != count; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%d TailRemote processes, want %d", processes(), count)
			}
		}
	}
	first, firstDone := open()
	waitFor(1)
	second, secondDone := open()
	time.Sleep(200 * time.Millisecond)
	waitFor(1)
	_ = first.Close()
	waitFor(2)
	_ = second.Close()
	for _, done := range []chan struct{}{firstDone, secondDone} {
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("a sign-in survived its caller")
		}
	}
}

// The media stream reaches only WebRTC on this host, keeps flows apart and
// ends with its viewer.
func TestScreenMedia(t *testing.T) {
	host, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(screen.MediaAddress(t.Context()), 0)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close() }()
	viewer, stream := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveScreenMedia(t.Context(), stream, host.LocalAddr().(*net.UDPAddr).Port)
	}()
	deadline := time.Now().Add(10 * time.Second)
	_ = viewer.SetDeadline(deadline)
	_ = host.SetDeadline(deadline)

	sender := screen.NewSender(viewer)
	go func() { _ = sender.Run(t.Context()) }()
	sender.Send(0, []byte("GET / HTTP/1.1"))
	sources := map[netip.AddrPort]bool{}
	packet := make([]byte, screen.MaxDatagram)
	for flow := range uint8(2) {
		sender.Send(flow, []byte{1, flow})
		size, from, err := host.ReadFromUDPAddrPort(packet)
		if err != nil || size != 2 || packet[1] != flow {
			t.Fatalf("flow %d: host received % x, %v", flow, packet[:size], err)
		}
		sources[from] = true
		if _, err := host.WriteToUDPAddrPort([]byte{128, 10 + flow}, from); err != nil {
			t.Fatal(err)
		}
		id, size, err := screen.ReadDatagram(viewer, packet)
		if err != nil || id != flow || size != 2 || packet[1] != 10+flow {
			t.Fatalf("flow %d: viewer received % x on %d, %v", flow, packet[:size], id, err)
		}
	}
	if len(sources) != 2 {
		t.Errorf("two flows shared a socket: %v", sources)
	}
	_ = viewer.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("media stream survived its viewer")
	}
}
