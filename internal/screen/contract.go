// Package screen defines the opt-in TailRemote integration: the CLI request, the
// stream that reaches a worker's TailRemote host, and its datagram framing.
package screen

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// OpenMethod is a streaming peer method, not a JSON call.
	OpenMethod = "screen.open"
	Protocol   = 1

	// DefaultPort is TailRemote's Direct Network port.
	DefaultPort = 7444

	// SessionCookie authenticates a viewer to TailRemote's Direct listener.
	SessionCookie = "tr_sess"

	maxArgs  = 64
	maxInput = 64 << 10
)

// Channels of OpenMethod.
const (
	// ChannelSession signs in on the worker and returns a Session.
	ChannelSession = "session"
	// ChannelHTTP is one TCP connection to the Direct listener.
	ChannelHTTP = "http"
	// ChannelMedia carries framed UDP datagrams to one port of the worker.
	ChannelMedia = "media"
)

// OpenRequest never names a host: the worker reaches only itself.
type OpenRequest struct {
	Protocol int    `json:"protocol"`
	Channel  string `json:"channel"`
	Port     int    `json:"port,omitempty"` // ChannelMedia only.
}

func (r OpenRequest) Validate() error {
	if r.Protocol != Protocol {
		return errors.New("unsupported screen protocol; upgrade the client and the worker to the same version")
	}
	switch r.Channel {
	case ChannelSession, ChannelHTTP:
		if r.Port != 0 {
			return errors.New("port applies only to the media channel")
		}
	case ChannelMedia:
		if r.Port < 1024 || r.Port > 65535 {
			return errors.New("media port must be 1024..65535")
		}
	default:
		return errors.New("unknown screen channel")
	}
	return nil
}

// Session is what a viewer needs to use the Direct listener. The access code
// that produced it stays on the worker.
type Session struct {
	Port   int    `json:"port"`
	Cookie string `json:"cookie"`
}

// Request runs the installed TailRemote CLI without a shell.
type Request struct {
	Args []string `json:"args"`
}

func Schema() map[string]any {
	return map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"args"},
		"properties": map[string]any{
			"args": map[string]any{"type": "array", "minItems": 1, "maxItems": maxArgs, "items": map[string]any{"type": "string"}},
		},
	}
}

func Decode(raw json.RawMessage) (Request, error) {
	var r Request
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var extra any
	if !utf8.Valid(raw) || d.Decode(&r) != nil || d.Decode(&extra) != io.EOF || len(r.Args) < 1 || len(r.Args) > maxArgs {
		return Request{}, errors.New("invalid screen request: args must hold 1..64 strings")
	}
	size := 0
	for _, arg := range r.Args {
		if strings.ContainsRune(arg, 0) {
			return Request{}, errors.New("invalid screen arguments")
		}
		size += len(arg)
	}
	if size > maxInput {
		return Request{}, errors.New("screen arguments exceed 64 KiB")
	}
	// Without a command TailRemote opens its window or runs a host in the
	// foreground, which would then die with this invocation.
	switch first := r.Args[0]; {
	case first == "up" || first == "panel":
		return Request{}, errors.New("this TailRemote command runs in the foreground; use start")
	case first == "" || strings.HasPrefix(first, "-") && first != "--version" && first != "--help" && first != "-h":
		return Request{}, errors.New("screen arguments must start with a TailRemote command")
	case first == "direct" && len(r.Args) > 1 && r.Args[1] == "token":
		return Request{}, errors.New("the access code stays on the worker; open the screen with control screen view")
	}
	return r, nil
}

// windowsCommands is what TailRemote for Windows accepts. It takes anything else,
// even --version, as a request to open its window and run the host there.
var windowsCommands = []string{"start", "stop", "url", "status", "update", "direct", "display", "wake", "help", "--help", "-h"}

// CheckPlatform refuses commands that would not return on the worker's system.
func (r Request) CheckPlatform(goos string) error {
	if goos == "windows" && !slices.Contains(windowsCommands, r.Args[0]) {
		return errors.New("TailRemote for Windows has no such command and would open its window instead; see help")
	}
	return nil
}

// TailRemote prints the code that signs in to the Direct listener at the end of
// its share links. On Linux it also prints the code by itself.
var (
	accessLink  = regexp.MustCompile(`:([0-9]{1,5})/[tT]/([0-9A-Za-z_-]{4,64})`)
	accessToken = regexp.MustCompile(`(?m)^([ \t]*(?:Auth )?Token:[ \t]*)(\S+)`)
	// Unlike directPort, this matches one line of an encoded result.
	directEnabled = regexp.MustCompile(`Direct:[ \t]*enabled \(port [0-9]{1,5}\)`)
	directPort    = regexp.MustCompile(`(?m)^[ \t]*Direct:[ \t]*enabled \(port ([0-9]{1,5})`)
)

// ExitedPrefix starts the error for a command that ran and failed.
const ExitedPrefix = "TailRemote exited with code "

// Sharing reports whether status output, also inside a JSON result, describes a
// running host with its Direct listener on.
func Sharing(status string) bool {
	return directEnabled.MatchString(status)
}

// Redact removes access codes from CLI output.
func Redact(output string) string {
	output = accessLink.ReplaceAllString(output, ":$1/t/[REDACTED]")
	return accessToken.ReplaceAllString(output, "$1[REDACTED]")
}

// AccessCode finds the code for the listener on port. Without one, enabled is
// the port of a listener that the output reports, to explain what is wrong.
func AccessCode(output, port string) (code, enabled string) {
	for _, match := range accessLink.FindAllStringSubmatch(output, -1) {
		if match[1] == port {
			return match[2], ""
		}
		enabled = match[1]
	}
	if direct := directPort.FindStringSubmatch(output); direct != nil {
		if token := accessToken.FindStringSubmatch(output); token != nil && direct[1] == port {
			return token[2], ""
		}
		enabled = direct[1]
	}
	return "", enabled
}
