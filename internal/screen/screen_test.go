package screen

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/netip"
	"strings"
	"testing"
	"testing/synctest"
)

func TestDecode(t *testing.T) {
	for _, valid := range []string{`{"args":["status"]}`, `{"args":["--version"]}`, `{"args":["direct","on","--port","7444"]}`} {
		if _, err := Decode(json.RawMessage(valid)); err != nil {
			t.Errorf("%s: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		`{}`, `{"args":[]}`, `{"args":[""]}`, `{"args":["status"],"stdin":"x"}`, `{"args":["status"]} {}`,
		`{"args":["up"]}`, `{"args":["panel"]}`, `{"args":["--hidden"]}`, `{"args":["direct","token"]}`, `{"args":["a\u0000b"]}`,
	} {
		if _, err := Decode(json.RawMessage(invalid)); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
}

func TestOpenRequestStaysOnLoopbackServices(t *testing.T) {
	for _, valid := range []OpenRequest{{1, ChannelSession, 0}, {1, ChannelHTTP, 0}, {1, ChannelMedia, 50000}} {
		if err := valid.Validate(); err != nil {
			t.Errorf("%+v: %v", valid, err)
		}
	}
	for _, invalid := range []OpenRequest{{}, {2, ChannelHTTP, 0}, {1, ChannelHTTP, 22}, {1, ChannelMedia, 0}, {1, ChannelMedia, 53}, {1, ChannelMedia, 65536}, {1, "tcp", 0}} {
		if invalid.Validate() == nil {
			t.Errorf("accepted %+v", invalid)
		}
	}
}

const (
	linuxStatus = "Direct:   enabled (port 7444)\nToken:    abcd-1234\n  http://192.168.1.5:7444/t/abcd-1234\n"
	// macOS and Windows print the same lines.
	macStatus = "Status:   Ready\nURL:      https://mac.example.ts.net:7443\nDirect:   enabled (port 7555)\n  - http://10.0.0.2:7555/t/WXYZ23\n  - http://192.168.1.5:7555/t/WXYZ23\nDisplays: none\n"
)

func TestAccessCodesAreRedacted(t *testing.T) {
	for _, output := range []string{linuxStatus, macStatus, "Auth Token: abcd-1234\n"} {
		clean := Redact(output)
		if strings.Contains(clean, "abcd-1234") || strings.Contains(clean, "WXYZ23") {
			t.Errorf("access code survived in %q", clean)
		}
		if Redact(clean) != clean {
			t.Errorf("redaction is not stable: %q", clean)
		}
	}
	if clean := Redact("Status: Running\nhttps://host.example.ts.net/\n"); !strings.Contains(clean, "https://host.example.ts.net/") {
		t.Errorf("unrelated output changed: %q", clean)
	}
}

func TestAccessCode(t *testing.T) {
	for _, tc := range []struct{ output, port, code, enabled string }{
		{linuxStatus, "7444", "abcd-1234", ""},
		{linuxStatus, "7000", "", "7444"},
		{macStatus, "7555", "WXYZ23", ""},
		{macStatus, "7444", "", "7555"},
		{"Status:   Action required\nDirect:   enabled (port 7444)\nDisplays: none\n", "7444", "", "7444"},
		{"Direct:   disabled (port 7444)\nToken:    abcd-1234\n", "7444", "", ""},
		{"Direct:   enabled (port 7444)\nToken:    abcd-1234\n", "7444", "abcd-1234", ""},
		{"Direct:   enabled (port 7444)\nToken:    abcd-1234\n", "7445", "", "7444"},
		{"Direct:     disabled\n", "7444", "", ""},
	} {
		if code, enabled := AccessCode(tc.output, tc.port); code != tc.code || enabled != tc.enabled {
			t.Errorf("AccessCode(%q, %s) = %q, %q", tc.output, tc.port, code, enabled)
		}
	}
}

func TestStripCandidates(t *testing.T) {
	offer := "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=candidate:1 1 udp 1 192.168.1.9 5000 typ host\r\na=ice-ufrag:x\r\n"
	if got := StripCandidates(offer); got != "v=0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\na=ice-ufrag:x\r\n" {
		t.Fatalf("offer = %q", got)
	}
}

func TestRewriteAnswer(t *testing.T) {
	answer := "v=0\r\no=- 1 1 IN IP4 0.0.0.0\r\nm=video 50000 UDP/TLS/RTP/SAVPF 96\r\nc=IN IP4 192.168.1.5\r\n" +
		"a=candidate:1 1 udp 100 192.168.1.5 50000 typ host generation 0\r\na=candidate:2 1 udp 99 10.0.0.5 50000 typ host generation 0\r\n" +
		"a=candidate:3 1 tcp 98 10.0.0.5 50001 typ host tcptype passive\r\na=end-of-candidates\r\nm=audio 0 UDP/TLS/RTP/SAVPF 111\r\nc=IN IP4 192.168.1.5\r\n"
	var ports []int
	got, err := RewriteAnswer(answer, func(port int) ([]netip.AddrPort, error) {
		ports = append(ports, port)
		return []netip.AddrPort{netip.MustParseAddrPort("127.0.0.1:6000"), netip.MustParseAddrPort("192.168.7.7:6001")}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ports) != 1 || ports[0] != 50000 {
		t.Fatalf("relayed ports %v", ports)
	}
	for _, leaked := range []string{"192.168.1.5", "10.0.0.5", "50000", "50001"} {
		if strings.Contains(got, leaked) {
			t.Errorf("answer still has %s:\n%s", leaked, got)
		}
	}
	for _, required := range []string{"m=video 9 UDP", "m=audio 0 UDP", " 127.0.0.1 6000 typ host\r\n", " 192.168.7.7 6001 typ host\r\n", "a=end-of-candidates\r\n"} {
		if !strings.Contains(got, required) {
			t.Errorf("answer lacks %q:\n%s", required, got)
		}
	}
	if _, err := RewriteAnswer("v=0\r\n", nil); err == nil {
		t.Error("accepted an answer without media")
	}
	failure := errors.New("no stream")
	if _, err := RewriteAnswer(answer, func(int) ([]netip.AddrPort, error) { return nil, failure }); !errors.Is(err, failure) {
		t.Errorf("relay failure = %v", err)
	}
	many := strings.Builder{}
	for _, port := range []string{"2001", "2002", "2003", "2004", "2005"} {
		many.WriteString("a=candidate:1 1 udp 100 192.168.1.5 " + port + " typ host\r\n")
	}
	if _, err := RewriteAnswer(many.String(), func(int) ([]netip.AddrPort, error) { return nil, nil }); err == nil {
		t.Error("accepted an unbounded number of ports")
	}
}

func TestDatagramsKeepBoundariesAndFlows(t *testing.T) {
	r, w := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sender := NewSender(w)
	go func() { _ = sender.Run(ctx) }()
	sent := [][]byte{{1}, bytes.Repeat([]byte{2}, MaxDatagram), {3, 4}}
	for i, payload := range sent {
		sender.Send(uint8(i), payload)
	}
	buf := make([]byte, MaxDatagram)
	for i, payload := range sent {
		flow, n, err := ReadDatagram(r, buf)
		if err != nil || int(flow) != i || !bytes.Equal(buf[:n], payload) {
			t.Fatalf("datagram %d: flow %d, %d bytes, %v", i, flow, n, err)
		}
	}
	sender.Send(MaxFlows, []byte{1})
	sender.Send(0, nil)
	sender.Send(0, make([]byte, MaxDatagram+1))
	if sender.Dropped() != 3 {
		t.Errorf("dropped %d invalid datagrams, want 3", sender.Dropped())
	}
	for _, invalid := range [][]byte{{MaxFlows, 0, 1, 1}, {0, 0, 0}, {0, 255, 255}} {
		if _, _, err := ReadDatagram(bytes.NewReader(invalid), buf); err == nil {
			t.Errorf("accepted frame % x", invalid)
		}
	}
}

// A stalled stream must cost packets, not memory or time on the media path.
func TestSenderDropsInsteadOfBlocking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, w := io.Pipe()
		sender := NewSender(w)
		ctx, cancel := context.WithCancel(t.Context())
		go func() { _ = sender.Run(ctx) }()
		for range 3 * maxQueued {
			sender.Send(0, make([]byte, 1200))
		}
		if sender.Dropped() == 0 {
			t.Error("a stalled stream dropped nothing")
		}
		cancel()
		_ = w.Close()
		synctest.Wait()
	})
}

func TestWebRTCPacket(t *testing.T) {
	for first, want := range map[byte]bool{0: true, 3: true, 4: false, 19: false, 22: true, 63: true, 64: false, 127: false, 128: true, 191: true, 192: false} {
		if WebRTCPacket([]byte{first}) != want {
			t.Errorf("first byte %d: want %v", first, want)
		}
	}
	if WebRTCPacket(nil) {
		t.Error("accepted an empty packet")
	}
}

// On Windows an unknown command would open TailRemote's window and never return.
func TestCheckPlatform(t *testing.T) {
	for _, tc := range []struct {
		goos, command string
		ok            bool
	}{
		{"windows", "status", true}, {"windows", "direct", true}, {"windows", "--help", true},
		{"windows", "--version", false}, {"windows", "statsu", false}, {"windows", "Status", false},
		{"darwin", "--version", true}, {"linux", "--version", true}, {"linux", "statsu", true},
	} {
		if err := (Request{Args: []string{tc.command}}).CheckPlatform(tc.goos); (err == nil) != tc.ok {
			t.Errorf("%s %s: %v", tc.goos, tc.command, err)
		}
	}
}

func TestOfferHidesEveryAddress(t *testing.T) {
	offer := "v=0\r\no=- 1 2 IN IP4 127.0.0.1\r\nc=IN IP4 192.0.2.7\r\nm=video 50000 UDP/TLS/RTP/SAVPF 96\r\nc=IN IP6 2001:db8::7\r\na=rtcp:50001 IN IP4 192.0.2.7\r\na=candidate:1 1 udp 1 192.0.2.7 50000 typ host\r\na=mid:0\r\nm=audio 0 UDP/TLS/RTP/SAVPF 111\r\n"
	want := "v=0\r\no=- 1 2 IN IP4 127.0.0.1\r\nc=IN IP4 0.0.0.0\r\nm=video 9 UDP/TLS/RTP/SAVPF 96\r\nc=IN IP4 0.0.0.0\r\na=rtcp:9 IN IP4 0.0.0.0\r\na=mid:0\r\nm=audio 0 UDP/TLS/RTP/SAVPF 111\r\n"
	if got := StripCandidates(offer); got != want {
		t.Errorf("offer = %q", got)
	}
}
