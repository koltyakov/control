package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/koltyakov/control/internal/shellpty"
	"github.com/koltyakov/control/internal/vaultstore"
)

func TestReadPromptLine(t *testing.T) {
	for _, test := range []struct {
		name, input, want, echoed string
		visible                   bool
		err                       error
	}{
		{name: "hidden interrupt", input: "partial\x03", err: errPromptInterrupted},
		{name: "approval needs Enter", visible: true, input: "yes\x03", echoed: "yes", err: errPromptInterrupted},
		{name: "approval", visible: true, input: "yes\r", echoed: "yes\r\n", want: "yes"},
		{name: "edit hidden", input: "a界\bb\r", want: "ab"},
		{name: "incomplete approval", visible: true, input: "yes", echoed: "yes", err: io.EOF},
	} {
		t.Run(test.name, func(t *testing.T) {
			var out strings.Builder
			var echo io.Writer
			if test.visible {
				echo = &out
			}
			value, err := readPromptLine(strings.NewReader(test.input), echo)
			if !errors.Is(err, test.err) || string(value) != test.want || out.String() != test.echoed {
				t.Fatalf("value %q, error %v, echo %q", value, err, &out)
			}
		})
	}
}

func TestReadPromptLineRejectsOverlongApproval(t *testing.T) {
	input := strings.NewReader("yes" + strings.Repeat(" ", 16) + "rest\rnext\r")
	if value, err := readPromptLine(input, io.Discard); err == nil || value != nil {
		t.Fatalf("accepted oversized approval: %q, %v", value, err)
	}
	if value, err := readPromptLine(input, nil); err != nil || string(value) != "next" {
		t.Fatalf("next line: %q, %v", value, err)
	}
}

// promptTerminal runs a real shell on a pseudo-terminal, so that keyboard
// interrupts reach the CLI as they do for a user.
type promptTerminal struct {
	*shellpty.Terminal
	mu   sync.Mutex
	text strings.Builder
	read int // Output before this offset was already matched.
}

func startPromptTerminal(t *testing.T) *promptTerminal {
	t.Helper()
	shell := "bash"
	if runtime.GOOS == "windows" {
		shell = "cmd"
	}
	terminal, err := shellpty.Start(t.Context(), shell, 200, 50, "", t.TempDir())
	if err != nil {
		t.Skip("no interactive shell:", err)
	}
	p := &promptTerminal{Terminal: terminal}
	t.Cleanup(func() { _ = terminal.Close() })
	go func() {
		chunk := make([]byte, 4096)
		for {
			n, err := terminal.Read(chunk)
			p.mu.Lock()
			p.text.Write(chunk[:n])
			p.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	return p
}

func (p *promptTerminal) send(t *testing.T, text string) {
	t.Helper()
	if _, err := p.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
}

// expect returns the first new match, or an empty string after the timeout.
func (p *promptTerminal) expect(pattern string, timeout time.Duration) string {
	match := regexp.MustCompile(pattern)
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		p.mu.Lock()
		text := p.text.String()
		found := match.FindStringIndex(text[p.read:])
		if found != nil {
			value := text[p.read+found[0] : p.read+found[1]]
			p.read += found[1]
			p.mu.Unlock()
			return value
		}
		p.mu.Unlock()
	}
	return ""
}

func (p *promptTerminal) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.text.String()
}

// promptEnvironment provides a profile and a gateway that authenticates the
// caller in the given role and accepts nothing else.
func promptEnvironment(t *testing.T, role string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/auth" {
			t.Errorf("interrupted prompt continued with %s %s", r.Method, r.URL.Path)
			http.Error(w, "fixture", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(`{"role":"` + role + `","username":"fixture"}`))
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CONTROL_HOME", home)
	t.Setenv("CONTROL_CONFIG", filepath.Join(home, "node.json"))
	t.Setenv("CONTROL_GATEWAY", server.URL)
	for _, name := range []string{"CONTROL_API", "CONTROL_USER_KEY", "CONTROL_SUPERUSER_KEY", "CONTROL_TOKEN", "CONTROL_SERVICE_MODE"} {
		t.Setenv(name, "")
	}
	t.Setenv("CONTROL_TEST_CLI_MAIN", "1")
	return home
}

func TestInterruptedPromptExitsAndRestoresTerminal(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, args, prompt string
		key, config        bool
	}{
		{name: "login", args: "login", prompt: "Gateway API key: "},
		{name: "setup", args: "setup --name prompt-test --service process", prompt: "Gateway API key: "},
		{name: "secret", args: "secrets set prompt-test", prompt: "Secret value: ", config: true},
		{name: "browser password", args: "console password", prompt: "New browser password: ", key: true},
		{name: "update authorization", args: "update authorize", prompt: "Gateway superuser key: ", key: true},
		{name: "vault passphrase", args: "__test-vault-secret", prompt: "Vault passphrase: "},
		{name: "vault approval", args: "__test-vault-confirm", prompt: "Type yes to approve: "},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := promptEnvironment(t, "user")
			if test.key {
				t.Setenv("CONTROL_USER_KEY", "fixture-key")
			}
			if test.config {
				if err := createNodeConfig(filepath.Join(home, "node.json"), "prompt-test", "http://127.0.0.1:1", "fixture", "127.0.0.1:1", false); err != nil {
					t.Fatal(err)
				}
			}
			terminal := startPromptTerminal(t)
			// The arithmetic keeps the marker out of the echoed command line.
			command := `"` + binary + `" ` + test.args + `; echo "status=$((40+$?))"; stty -a` + "\n"
			if runtime.GOOS == "windows" {
				command = `"` + binary + `" ` + test.args + "\r"
			}
			terminal.send(t, command)
			if terminal.expect(regexp.QuoteMeta(test.prompt), 20*time.Second) == "" {
				t.Fatalf("no prompt: %q", terminal.output())
			}
			terminal.send(t, "partial")
			time.Sleep(100 * time.Millisecond)
			terminal.send(t, "\x03")
			if runtime.GOOS == "windows" {
				// cmd shows its own prompt again only after the CLI has exited.
				if terminal.expect(`control: interrupted`, 10*time.Second) == "" || terminal.expect(`>`, 10*time.Second) == "" {
					t.Fatalf("Ctrl-C did not end the prompt: %q", terminal.output())
				}
				return
			}
			if got := terminal.expect(`status=\d+`, 5*time.Second); got != "status=41" {
				t.Fatalf("Ctrl-C at the prompt gave %q, want a prompt exit with status 1: %q", got, terminal.output())
			}
			if got := terminal.expect(`[ -]echo[ ;]`, 5*time.Second); !strings.HasPrefix(got, " ") {
				t.Fatalf("terminal echo was not restored (%q): %q", got, terminal.output())
			}
			if !strings.Contains(terminal.output(), "control: interrupted") {
				t.Fatalf("interruption was not reported: %q", terminal.output())
			}
		})
	}
}

// A service manager or an administrator ends a waiting CLI with SIGTERM.
func TestTerminatedPromptExitsAndRestoresTerminal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no SIGTERM")
	}
	promptEnvironment(t, "user")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	terminal := startPromptTerminal(t)
	terminal.send(t, `bash -c 'echo pid=$$; exec "$0" login' "`+binary+`"; echo "status=$((40+$?))"; stty -a`+"\n")
	id := terminal.expect(`pid=\d+`, 20*time.Second)
	if id == "" || terminal.expect("Gateway API key: ", 20*time.Second) == "" {
		t.Fatalf("no prompt: %q", terminal.output())
	}
	pid, err := strconv.Atoi(strings.TrimPrefix(id, "pid="))
	if err != nil {
		t.Fatal(err)
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if got := terminal.expect(`status=\d+`, 5*time.Second); got != "status=41" {
		t.Fatalf("SIGTERM at the prompt gave %q: %q", got, terminal.output())
	}
	if got := terminal.expect(`[ -]echo[ ;]`, 5*time.Second); !strings.HasPrefix(got, " ") {
		t.Fatalf("terminal echo was not restored (%q): %q", got, terminal.output())
	}
}

func TestPromptStillReadsTheAnswer(t *testing.T) {
	promptEnvironment(t, "user")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	terminal := startPromptTerminal(t)
	newline := "\n"
	if runtime.GOOS == "windows" {
		newline = "\r"
	}
	terminal.send(t, `"`+binary+`" __test-vault-secret`+newline)
	if terminal.expect("Vault passphrase: ", 20*time.Second) == "" {
		t.Fatalf("no prompt: %q", terminal.output())
	}
	terminal.send(t, "typed value"+newline)
	if terminal.expect("read 11 bytes", 10*time.Second) == "" {
		t.Fatalf("answer was not read: %q", terminal.output())
	}
	if strings.Contains(terminal.output(), "typed value") {
		t.Fatal("hidden prompt echoed its answer")
	}
}

// testPromptFixture reaches the Vault prompts, which otherwise need a broker.
func testPromptFixture() bool {
	if len(os.Args) != 2 || !strings.HasPrefix(os.Args[1], "__test-vault-") {
		return false
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var err error
	if os.Args[1] == "__test-vault-confirm" {
		err = confirmVault(ctx, &vaultstore.Marker{Gateway: "https://gateway.test"}, "CODE", "fixture", time.Hour)
	} else {
		var value []byte
		if value, err = readVaultSecret(ctx, "Vault passphrase: "); err == nil {
			fmt.Println("read", len(value), "bytes")
		}
	}
	if err != nil {
		os.Exit(exitStatus(runtime.GOOS, err, os.Stderr))
	}
	return true
}
