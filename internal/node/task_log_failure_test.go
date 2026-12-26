package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/koltyakov/control/internal/model"
	"github.com/koltyakov/control/internal/transport"
)

// lockedBuffer collects writes from several goroutines.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// captureLogs redirects the default logger. Tests using it must not be parallel.
func captureLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	logs := &lockedBuffer{}
	previous, output, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		// SetDefault also points the log package at the replaced handler.
		log.SetOutput(output)
		log.SetFlags(flags)
	})
	return logs
}

// fullDisk accepts room bytes, writes partially, then fails until freed.
type fullDisk struct {
	bytes.Buffer
	room  int
	calls int
}

func (w *fullDisk) Write(b []byte) (int, error) {
	w.calls++
	if len(b) <= w.room {
		w.room -= len(b)
		return w.Buffer.Write(b)
	}
	n, _ := w.Buffer.Write(b[:w.room])
	w.room = 0
	return n, errors.New("no space left on device")
}

func TestTaskLogKeepsOffsetsAfterFailedWrite(t *testing.T) {
	disk := &fullDisk{room: 6}
	failures, wakes := 0, 0
	w := &limitedLog{w: disk, remaining: 100, tail: &logTail{}, started: time.Now(), failed: func(error) { failures++ }, notify: func() { wakes++ }}
	write := func(text string) {
		t.Helper()
		if n, err := w.Write([]byte(text)); n != len(text) || err != nil {
			t.Fatalf("write %q returned %d, %v to the copier", text, n, err)
		}
	}
	write("0123")
	if w.logError() != "" {
		t.Fatal("reported a failure early", w.logError())
	}
	write("456789") // Two of these bytes still fit.
	// Room that appears later must not leave a gap in the head file.
	disk.room = 100
	write("abc")
	if disk.String() != "012345" || disk.calls != 2 || failures != 1 || wakes != 2 || w.logError() != "no space left on device" {
		t.Fatal("head after a failed write", disk.String(), disk.calls, failures, wakes, w.logError())
	}
	state, data, ok := w.tailView(0, taskLogTail)
	if !ok || state != (logTailState{head: 6, start: 6, size: 13}) || string(data) != "6789abc" {
		t.Fatal("tail does not continue the head", state, string(data), ok)
	}
	if got := w.progress(time.Now()).Bytes; got != 13 {
		t.Fatal("progress lost output", got)
	}
	// Output beyond the ring is counted as omitted, as for a long log.
	write(strings.Repeat("x", taskLogTail))
	write("end")
	state, data, _ = w.tailView(0, taskLogTail)
	if size := int64(16 + taskLogTail); state != (logTailState{head: 6, start: size - taskLogTail, size: size}) || !bytes.HasSuffix(data, []byte("xend")) {
		t.Fatal("tail accounting", state)
	}

	// The failing write can cross the head limit, and can store nothing.
	for _, room := range []int{0, 3} {
		w = &limitedLog{w: &fullDisk{room: room}, remaining: 4, tail: &logTail{}, started: time.Now()}
		write("abcdefgh")
		state, data, _ = w.tailView(0, taskLogTail)
		if state != (logTailState{head: int64(room), start: int64(room), size: 8}) || string(data) != "abcdefgh"[room:] {
			t.Fatal("failure across the head limit", room, state, string(data))
		}
	}
}

// brokenLogTask runs command after the task's log file stopped accepting
// writes. The closed file fails like a full disk, on every platform.
func brokenLogTask(t *testing.T, n *Node, run func(context.Context, Execution) (any, error)) {
	t.Helper()
	err := n.Register(provider{cap: model.Capability{Name: "test.brokenlog", InputSchema: schema(nil)}, run: func(ctx context.Context, _ json.RawMessage, e Execution) (any, error) {
		if _, err := io.WriteString(e.Log, "kept\n"); err != nil {
			return nil, err
		}
		if err := e.Log.(*limitedLog).w.(*os.File).Close(); err != nil {
			return nil, err
		}
		return run(ctx, e)
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.startTaskContext(t.Context(), "owner", model.TaskSpec{ID: "broken-log", Capability: "test.brokenlog", Args: json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
}

func logErrorOf(t *testing.T, n *Node, method string) string {
	t.Helper()
	value, err := n.taskMethod(t.Context(), "owner", method, json.RawMessage(`{"id":"broken-log"}`))
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		LogError string `json:"logError"`
	}
	if err := json.Unmarshal(model.JSON(value), &response); err != nil {
		t.Fatal(err)
	}
	return response.LogError
}

func TestProgramSurvivesTaskLogWriteFailure(t *testing.T) {
	logs := captureLogs(t)
	cfg := Config{Name: "local", Gateway: "http://127.0.0.1:1", Token: testToken, DataDir: t.TempDir(), WorkDir: t.TempDir()}
	n := openLocalNode(t, cfg)
	finished, release := make(chan struct{}), make(chan struct{})
	brokenLogTask(t, n, func(ctx context.Context, e Execution) (any, error) {
		// More output than a pipe buffers: a stopped reader would end it.
		process := tailProcess(t, "big-stdout")
		result, err := runCommand(ctx, Command{Command: process["command"].(string), Args: process["args"].([]string), Env: process["env"].(map[string]string)}, e, "")
		close(finished)
		<-release
		return result, err
	})
	<-finished
	for _, method := range []string{"tasks.get", "tasks.logs"} {
		if got := logErrorOf(t, n, method); !strings.Contains(got, "closed") {
			t.Errorf("%s of the running task hides the log failure: %q", method, got)
		}
	}
	close(release)
	task := waitTerminalState(t, n, "owner", "broken-log")
	if task.ResultArtifact == nil {
		t.Fatal("no large result", task.State, task.Error)
	}
	raw, err := os.ReadFile(n.artifactPath(task.ResultArtifact.ID))
	if err != nil {
		t.Fatal(err)
	}
	var result commandResult
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if task.State != "succeeded" || result.ExitCode != 0 || !strings.HasSuffix(result.Stdout, "FINAL ERROR\n") || result.Stderr != "stderr-ok" {
		t.Fatal("a log failure changed the program's result", task.State, task.Error, result.ExitCode)
	}
	if count := strings.Count(logs.String(), "write task log"); count != 1 || !strings.Contains(logs.String(), "task=broken-log") {
		t.Fatalf("want one warning for the task, got %d: %s", count, logs.String())
	}

	check := func(n *Node) {
		t.Helper()
		for _, method := range []string{"tasks.get", "tasks.logs"} {
			if got := logErrorOf(t, n, method); !strings.Contains(got, "closed") {
				t.Errorf("%s of the finished task hides the log failure: %q", method, got)
			}
		}
		size := int64(len("kept\n") + 3<<20 + len("FINAL ERROR\n") + len("stderr-ok"))
		head := readTailLog(t, n, "broken-log", 0, false)
		if head.Text != "kept\n" || head.Offset != 5 || head.Size != size || head.Omitted == nil || *head.Omitted != size-5-taskLogTail {
			t.Error("head read after a failure", head.Text, head.Offset, head.Size, head.Omitted)
		}
		if end := readTailLog(t, n, "broken-log", size-40, true); !end.Tail || end.Offset != size || !strings.Contains(end.Text, "FINAL ERROR\n") {
			t.Error("tail read after a failure", end)
		}
	}
	check(n)
	if err := n.Close(); err != nil {
		t.Fatal(err)
	}
	check(openLocalNode(t, cfg))
}

// Masked output is written to the log after the command finished. A failed log
// must neither fail that command nor put anything unmasked in the tail.
func TestSecretCommandSurvivesTaskLogWriteFailure(t *testing.T) {
	n := localNode(t, nil)
	setTestSecret(t, n, "log.password", "private-log-token")
	args := execSecretArgs(t, "echo")
	args["envSecrets"] = map[string]string{"CONTROL_TEST_PASSWORD": "log.password"}
	args["stdinSecret"] = "log.password"
	brokenLogTask(t, n, func(ctx context.Context, e Execution) (any, error) { return n.execRun(ctx, model.JSON(args), e) })
	task := waitTerminalState(t, n, "owner", "broken-log")
	tail := readTailLog(t, n, "broken-log", 0, true)
	if task.State != "succeeded" || task.LogError == "" || !tail.Tail || !strings.Contains(tail.Text, "[REDACTED]") {
		t.Fatal("secret-bearing command after a log failure", task.State, task.Error, task.LogError, tail)
	}
	data, err := os.ReadFile(n.logTailPath("broken-log"))
	if err != nil || bytes.Contains(data, []byte("private-log-token")) || bytes.Contains(model.JSON(task), []byte("private-log-token")) {
		t.Fatal("a log failure exposed the credential", err)
	}
}

func TestLogTailPersistenceFailureIsReported(t *testing.T) {
	logs := captureLogs(t)
	n := localNode(t, nil)
	brokenLogTask(t, n, func(_ context.Context, e Execution) (any, error) {
		// A directory in place of the tail file fails its replacement.
		if err := os.MkdirAll(n.logTailPath("broken-log")+"/occupied", 0700); err != nil {
			return nil, err
		}
		output := e.Log.(*limitedLog)
		output.w, output.remaining = io.Discard, 0 // A full head, not a failed one.
		_, err := io.WriteString(e.Log, "beyond the head")
		return nil, err
	})
	task := waitTerminalState(t, n, "owner", "broken-log")
	if task.State != "succeeded" || task.LogError == "" || !strings.Contains(logs.String(), "persist task log tail") {
		t.Fatal("lost tail was not reported", task.State, task.LogError, logs.String())
	}
}

func TestTaskCompletionPersistenceFailureIsLogged(t *testing.T) {
	logs := captureLogs(t)
	n, _ := pipelineNode(t)
	n.writeTaskUpdate = func(string, any) error { return errors.New("injected completion write failure") }
	if _, err := n.startTaskContext(t.Context(), "owner", pipelineSpec("unpersisted", pipelineArgs{})); err != nil {
		t.Fatal(err)
	}
	waitTerminalState(t, n, "owner", "unpersisted")
	if got := logs.String(); !strings.Contains(got, "level=ERROR") || !strings.Contains(got, "task=unpersisted") || !strings.Contains(got, "injected completion write failure") {
		t.Fatalf("completion failure not logged: %s", got)
	}
}

func TestTaskLogChunksKeepCharacters(t *testing.T) {
	n := localNode(t, nil)
	n.tasks["text"] = &model.Task{ID: "text", Owner: "owner", State: "running"}
	if err := os.MkdirAll(filepath.Dir(n.logPath("text")), 0700); err != nil {
		t.Fatal(err)
	}
	read := func(content []byte) (joined []byte, chunks []tailLogResponse) {
		t.Helper()
		if err := os.WriteFile(n.logPath("text"), content, 0600); err != nil {
			t.Fatal(err)
		}
		for offset := int64(0); ; {
			chunk := readTailLog(t, n, "text", offset, false)
			if chunk.Text == "" {
				return joined, chunks
			}
			if chunk.Offset <= offset || len(chunks) > 10 {
				t.Fatal("read did not advance", offset, chunk.Offset)
			}
			joined = append(joined, content[offset:chunk.Offset]...)
			chunks = append(chunks, chunk)
			offset = chunk.Offset
		}
	}
	// The prefixes put every possible cut of a character on the first boundary.
	for _, character := range []string{"é", "€", "😀"} {
		for prefix := range len(character) {
			content := []byte(strings.Repeat("x", prefix) + strings.Repeat(character, 3*transport.MaxLogChunk/len(character)))
			joined, chunks := read(content)
			text, offset := "", int64(0)
			for _, chunk := range chunks {
				if !utf8.ValidString(chunk.Text) || strings.ContainsRune(chunk.Text, utf8.RuneError) || chunk.Offset != offset+int64(len(chunk.Text)) {
					t.Fatalf("%s after %d bytes: chunk ending at %d is corrupt or misplaced", character, prefix, chunk.Offset)
				}
				text, offset = text+chunk.Text, chunk.Offset
			}
			if !bytes.Equal(joined, content) || text != string(content) {
				t.Fatalf("%s after %d bytes: chunks do not add up to the log", character, prefix)
			}
		}
	}
	// A running task may still complete the last character.
	for _, tc := range []struct{ content, text string }{{"done €\xe2\x82", "done €"}, {strings.Repeat("x", transport.MaxLogChunk-1) + "\xe2", strings.Repeat("x", transport.MaxLogChunk-1)}} {
		if joined, _ := read([]byte(tc.content)); string(joined) != tc.text {
			t.Fatalf("read of a running task ended at %d instead of %d", len(joined), len(tc.text))
		}
	}
	n.tasks["text"].State = "succeeded"
	// Binary logs still advance to their end.
	for _, b := range []byte{0x80, 0xE2, 0xF0, 0xFF} {
		content := bytes.Repeat([]byte{b}, 2*transport.MaxLogChunk+5)
		if joined, _ := read(content); !bytes.Equal(joined, content) {
			t.Fatalf("log of %#x bytes was not read completely", b)
		}
	}
	// A full chunk that ends the log of a finished task has nothing to wait for.
	content := append(bytes.Repeat([]byte("x"), transport.MaxLogChunk-1), 0xE2)
	if _, chunks := read(content); len(chunks) != 1 || chunks[0].Offset != transport.MaxLogChunk {
		t.Fatal("trimmed the last chunk", len(chunks))
	}
}
