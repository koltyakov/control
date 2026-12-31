package screen

import (
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// maxMediaPorts bounds the relays that one answer can request. TailRemote
// bundles all media on one port.
const maxMediaPorts = 4

func sdpLines(sdp string) []string {
	return strings.Split(strings.TrimRight(strings.ReplaceAll(sdp, "\r\n", "\n"), "\n"), "\n")
}

// hideAddress replaces the address of a line that describes the default path.
// Port 9 defers to the candidates. Port 0 rejects the media.
func hideAddress(line string) string {
	switch {
	case strings.HasPrefix(line, "c="):
		return "c=IN IP4 0.0.0.0"
	case strings.HasPrefix(line, "a=rtcp:"):
		return "a=rtcp:9 IN IP4 0.0.0.0"
	case strings.HasPrefix(line, "m="):
		if kind, rest, ok := strings.Cut(line, " "); ok {
			if port, rest, ok := strings.Cut(rest, " "); ok && port != "0" {
				return kind + " 9 " + rest
			}
		}
	}
	return line
}

// StripCandidates removes the viewer's network addresses from an offer. The
// host would otherwise send its own checks to them, outside of Control.
func StripCandidates(sdp string) string {
	var out strings.Builder
	for _, line := range sdpLines(sdp) {
		if strings.HasPrefix(line, "a=candidate:") {
			continue
		}
		out.WriteString(hideAddress(line) + "\r\n")
	}
	return out.String()
}

// RewriteAnswer replaces the host's media addresses with those of local relays.
// relay is called once for every UDP port in the answer.
func RewriteAnswer(sdp string, relay func(port int) ([]netip.AddrPort, error)) (string, error) {
	var out strings.Builder
	relayed := map[int]bool{}
	for _, line := range sdpLines(sdp) {
		if !strings.HasPrefix(line, "a=candidate:") {
			out.WriteString(hideAddress(line) + "\r\n")
			continue
		}
		port, ok := candidatePort(line)
		if !ok || relayed[port] {
			continue
		}
		if len(relayed) == maxMediaPorts {
			return "", errors.New("the screen host offered too many media ports")
		}
		relayed[port] = true
		addresses, err := relay(port)
		if err != nil {
			return "", err
		}
		for i, address := range addresses {
			// Component 1, host type preference, addresses in order.
			priority := 126<<24 | (65535-i)<<8 | 255
			fmt.Fprintf(&out, "a=candidate:%d%d 1 udp %d %s %d typ host\r\n", len(relayed), i, priority, address.Addr(), address.Port())
		}
	}
	if len(relayed) == 0 {
		return "", errors.New("the screen host offered no UDP media address")
	}
	return out.String(), nil
}

// candidatePort reads "a=candidate:ID COMPONENT udp PRIORITY ADDRESS PORT typ TYPE".
func candidatePort(line string) (int, bool) {
	fields := strings.Fields(line)
	if len(fields) < 8 || fields[1] != "1" || !strings.EqualFold(fields[2], "udp") {
		return 0, false
	}
	port, err := strconv.Atoi(fields[5])
	return port, err == nil && port >= 1024 && port <= 65535
}
