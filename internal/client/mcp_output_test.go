package client

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/koltyakov/control/internal/model"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// shortened is a command result as an MCP caller reads it.
type shortened struct {
	ExitCode      int    `json:"exitCode"`
	Stdout        string `json:"stdout"`
	Stderr        string `json:"stderr"`
	Truncated     bool   `json:"truncated"`
	StdoutOmitted int64  `json:"stdoutOmitted"`
	McpOmitted    *struct {
		StdoutBytes, StderrBytes int
		Rest                     string
	} `json:"mcpOmitted"`
}

func commandJSON(stdout, stderr string) json.RawMessage {
	return model.JSON(map[string]any{"exitCode": 3, "stdout": stdout, "stderr": stderr, "truncated": true, "stdoutOmitted": 12345678901, "usage": map[string]any{"cpuSeconds": 1.50}})
}

func readShortened(t *testing.T, result json.RawMessage) shortened {
	t.Helper()
	var got shortened
	if err := json.Unmarshal([]byte(toolText(result)), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

// checkCut verifies that text is the start and end of original with an exact
// count between them.
func checkCut(t *testing.T, original, text string, omitted int) {
	t.Helper()
	if omitted == 0 {
		if text != original {
			t.Fatalf("changed whole output of %d bytes", len(original))
		}
		return
	}
	head, rest, ok := strings.Cut(text, "\n... [control: ")
	_, tail, closed := strings.Cut(rest, "] ...\n")
	if !ok || !closed || !strings.HasPrefix(original, head) || !strings.HasSuffix(original, tail) || len(head)+omitted+len(tail) != len(original) {
		t.Fatalf("%d omitted bytes do not join %d and %d of %d", omitted, len(head), len(tail), len(original))
	}
	if !utf8.ValidString(head) || !utf8.ValidString(tail) || head == "" || tail == "" {
		t.Fatalf("a cut split a character or lost an end: %q, %q", head[max(0, len(head)-8):], tail[:min(8, len(tail))])
	}
}

func TestShortenOutput(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("line of output\n", 20_000)
	for _, tc := range []struct {
		name           string
		stdout, stderr string
		cutOut, cutErr bool
	}{
		{name: "small", stdout: "ok\n", stderr: "warning\n"},
		{name: "within budget", stdout: strings.Repeat("a", mcpOutputBudget/2), stderr: strings.Repeat("b", mcpOutputBudget/2)},
		{name: "one byte more", stdout: strings.Repeat("a", mcpOutputBudget), stderr: "b", cutOut: true},
		{name: "long stdout keeps short stderr", stdout: long, stderr: "make: *** [all] Error 2\n", cutOut: true},
		{name: "long stderr keeps short stdout", stdout: "partial", stderr: long, cutErr: true},
		{name: "both long", stdout: long, stderr: long + long, cutOut: true, cutErr: true},
		{name: "two bytes per character", stdout: strings.Repeat("é", 50_000), cutOut: true},
		{name: "unaligned characters", stdout: "x" + strings.Repeat("€", 30_000) + "yz", stderr: strings.Repeat("😀", 30_000), cutOut: true, cutErr: true},
		// Escapes make the text longer than the output.
		{name: "escaped", stdout: strings.Repeat("\"\\\n\t", 5_000), cutOut: true},
		{name: "control characters", stdout: strings.Repeat("\x1b[0m", 5_000), cutOut: true},
		{name: "HTML is not escaped", stdout: strings.Repeat("<&>", 10_000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			original := commandJSON(tc.stdout, tc.stderr)
			before := bytes.Clone(original)
			for _, method := range []string{"exec.run", "agent.run"} {
				result := shortenOutput(method, json.RawMessage(`{}`), original)
				if !bytes.Equal(original, before) {
					t.Fatal("changed its input")
				}
				got := readShortened(t, result)
				if !tc.cutOut && !tc.cutErr {
					if !bytes.Equal(result, original) {
						t.Fatal("changed output within the budget")
					}
					continue
				}
				if got.McpOmitted == nil || got.McpOmitted.StdoutBytes > 0 != tc.cutOut || got.McpOmitted.StderrBytes > 0 != tc.cutErr {
					t.Fatalf("omitted %+v", got.McpOmitted)
				}
				if got.McpOmitted.Rest != "" {
					t.Fatal("a direct call claims that its output is kept")
				}
				checkCut(t, tc.stdout, got.Stdout, got.McpOmitted.StdoutBytes)
				checkCut(t, tc.stderr, got.Stderr, got.McpOmitted.StderrBytes)
				if size := len(toolText(result)); size > mcpOutputBudget+512 || size < mcpOutputBudget*3/4 {
					t.Fatalf("the result has %d bytes", size)
				}
				if got.ExitCode != 3 || !got.Truncated || got.StdoutOmitted != 12345678901 {
					t.Fatalf("the worker's own fields changed: %+v", got)
				}
			}
		})
	}
}

// withoutOutput decodes a result without what shortening may change.
func withoutOutput(t *testing.T, result json.RawMessage) any {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(result))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("%s: %v", result, err)
	}
	var strip func(any)
	strip = func(value any) {
		switch value := value.(type) {
		case map[string]any:
			for _, key := range []string{"stdout", "stderr", mcpOmittedField} {
				delete(value, key)
			}
			for _, child := range value {
				strip(child)
			}
		case []any:
			for _, child := range value {
				strip(child)
			}
		}
	}
	strip(value)
	return value
}

func TestShortenOutputOfTasks(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("ü", 40_000)
	task := func(capability string, args, result any) model.Task {
		return model.Task{ID: "job", State: "failed", Error: "exit status 3: " + long[:200], Spec: model.TaskSpec{Capability: capability, Args: model.JSON(args)},
			Result: model.JSON(result), Artifacts: []model.Artifact{{ID: "a", Node: "n", Size: 1 << 60}}, LogError: "disk full"}
	}
	command := commandJSON(long, "short")
	delegated := map[string]any{"target": "peer", "method": "exec.run", "params": map[string]any{"command": "make"}}
	for _, tc := range []struct {
		name   string
		method string
		params any
		result any
		// command finds the command result.
		command func(json.RawMessage) json.RawMessage
	}{
		{"get", "tasks.get", map[string]string{"id": "job"}, task("exec.run", nil, command), taskResultOf},
		{"start", "tasks.start", nil, task("agent.run", nil, command), taskResultOf},
		{"cancel", "tasks.cancel", nil, task("exec.run", nil, command), taskResultOf},
		{"task on another worker", "peers.call", map[string]any{"target": "peer", "method": "tasks.get", "params": map[string]string{"id": "job"}}, task("exec.run", nil, command), taskResultOf},
		{"task that calls another worker", "tasks.get", nil, task("peers.call", delegated, command), taskResultOf},
		{"workflow step", "tasks.get", nil, task("workflow.run", nil, map[string]any{"build": task("exec.run", nil, command)}), func(b json.RawMessage) json.RawMessage {
			var steps map[string]json.RawMessage
			_ = json.Unmarshal(taskResultOf(b), &steps)
			return taskResultOf(steps["build"])
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			original := model.JSON(tc.result)
			result := shortenOutput(tc.method, tc.params, original)
			got := readShortened(t, tc.command(result))
			if got.McpOmitted == nil || got.McpOmitted.Rest != taskKeepsOutput {
				t.Fatalf("omitted %+v", got.McpOmitted)
			}
			checkCut(t, long, got.Stdout, got.McpOmitted.StdoutBytes)
			checkCut(t, "short", got.Stderr, got.McpOmitted.StderrBytes)
			if !reflect.DeepEqual(withoutOutput(t, result), withoutOutput(t, original)) {
				t.Fatal("shortening changed the task record")
			}
		})
	}
	// The budget is for the whole result, however many commands it holds.
	steps := map[string]any{}
	for _, name := range []string{"a", "b", "c", "d"} {
		steps[name] = task("exec.run", nil, command)
	}
	steps["short"] = task("exec.run", nil, commandJSON("whole", ""))
	result := shortenOutput("workflow.run", nil, model.JSON(steps))
	if size := len(toolText(result)); size > mcpOutputBudget+8<<10 {
		t.Fatalf("four commands take %d bytes", size)
	}
	var records map[string]json.RawMessage
	if err := json.Unmarshal(result, &records); err != nil {
		t.Fatal(err)
	}
	if got := readShortened(t, taskResultOf(records["short"])); got.Stdout != "whole" || got.McpOmitted != nil {
		t.Fatalf("short output changed: %+v", got)
	}
}

func taskResultOf(record json.RawMessage) json.RawMessage {
	var task struct{ Result json.RawMessage }
	_ = json.Unmarshal(record, &task)
	return task.Result
}

// Only Control's own command results have a meaning that allows cutting them.
func TestShortenOutputLeavesOtherResultsAlone(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 4*mcpOutputBudget)
	command := commandJSON(long, long)
	taskOf := func(capability string, result any) json.RawMessage {
		return model.JSON(model.Task{ID: "job", State: "succeeded", Spec: model.TaskSpec{Capability: capability}, Result: model.JSON(result)})
	}
	for name, tc := range map[string]struct {
		method string
		params any
		result json.RawMessage
	}{
		"provider":               {"custom.build", nil, command},
		"provider task":          {"tasks.get", nil, taskOf("custom.build", command)},
		"MCP tool":               {"mcp.call", nil, command},
		"MCP tool task":          {"tasks.get", nil, taskOf("mcp.call", command)},
		"file":                   {"files.read", nil, model.JSON(map[string]string{"data": long})},
		"logs":                   {"tasks.logs", nil, model.JSON(map[string]any{"text": long, "offset": len(long)})},
		"desktop":                {"desktop.run", nil, command},
		"another worker":         {"peers.call", map[string]any{"method": "mcp.call"}, command},
		"unreadable delegation":  {"peers.call", "text", command},
		"text":                   {"exec.run", nil, model.JSON(long)},
		"list":                   {"exec.run", nil, model.JSON([]string{long})},
		"structured output":      {"exec.run", nil, model.JSON(map[string]any{"stdout": map[string]string{"text": long}, "stderr": ""})},
		"no output fields":       {"exec.run", nil, model.JSON(map[string]string{"other": long})},
		"field already in use":   {"exec.run", nil, model.JSON(map[string]string{"stdout": long, mcpOmittedField: "worker"})},
		"task without a spec":    {"tasks.get", nil, model.JSON(map[string]any{"id": "job", "result": command})},
		"large task error":       {"tasks.get", nil, model.JSON(model.Task{Error: long, Spec: model.TaskSpec{Capability: "exec.run"}, Result: commandJSON("ok", "")})},
		"workflow without tasks": {"workflow.run", nil, model.JSON(map[string]string{"stdout": long})},
	} {
		if result := shortenOutput(tc.method, tc.params, tc.result); !bytes.Equal(result, tc.result) {
			t.Errorf("%s: the result changed", name)
		}
	}
}

func FuzzShortenOutput(f *testing.F) {
	f.Add("plain", "é€😀\n", uint16(700), uint16(9000), "é")
	f.Add("\x00\x1b\"\\", "<b>&amp;</b>", uint16(5000), uint16(3), `"`)
	f.Fuzz(func(t *testing.T, a, b string, timesA, timesB uint16, other string) {
		if len(a) > 64 || len(b) > 64 {
			return
		}
		// Encode first: JSON cannot carry invalid UTF-8.
		original := model.JSON(map[string]any{"stdout": strings.Repeat(a, int(timesA)), "stderr": strings.Repeat(b, int(timesB)), "exitCode": 0, "other": other, "number": json.Number("12345678901234567890.10")})
		before := readShortened(t, original)
		result := shortenOutput("exec.run", nil, original)
		after := readShortened(t, result)
		if !reflect.DeepEqual(withoutOutput(t, []byte(toolText(result))), withoutOutput(t, original)) {
			t.Fatal("another value changed")
		}
		if after.McpOmitted == nil {
			if !bytes.Equal(result, original) {
				t.Fatal("changed without a mark")
			}
			return
		}
		for _, stream := range []struct {
			before, after string
			omitted       int
		}{{before.Stdout, after.Stdout, after.McpOmitted.StdoutBytes}, {before.Stderr, after.Stderr, after.McpOmitted.StderrBytes}} {
			if stream.omitted == 0 {
				if stream.before != stream.after {
					t.Fatal("changed a whole stream")
				}
				continue
			}
			kept := len(stream.before) - stream.omitted
			marker := len(stream.after) - kept
			if marker <= 0 || !utf8.ValidString(stream.after) || textSize(stream.after) > mcpOutputBudget+128 {
				t.Fatalf("kept %d bytes in %d", kept, len(stream.after))
			}
		}
	})
}

func TestTextSizeMatchesToolText(t *testing.T) {
	t.Parallel()
	var all strings.Builder
	for r := rune(0); r < 0x300; r++ {
		all.WriteRune(r)
	}
	all.WriteString("\u2027\u2028\u2029\u202a\ufffd😀")
	for _, r := range all.String() {
		if got, want := textSize(string(r)), len(toolText(model.JSON(string(r))))-2; got != want {
			t.Errorf("%U takes %d bytes, counted %d", r, want, got)
		}
	}
	if share := fairShare([]int{10, 90, 200}, 100); share != 45 {
		t.Errorf("share %d", share)
	}
	if share := fairShare([]int{10, 40, 50}, 100); share != math.MaxInt {
		t.Errorf("share %d of output that fits", share)
	}
}

func TestMCPShortensCommandOutput(t *testing.T) {
	long := strings.Repeat("Zeile für Zeile\n", 10_000)
	command := commandJSON(long, "note")
	eachMCPServer(t, func(_ context.Context, call model.APICall) (any, error) {
		if strings.Contains(string(call.Params), "fullOutput") {
			t.Errorf("%s received an MCP option: %s", call.Method, call.Params)
		}
		if method, _, nested := strings.Cut(call.Method, "."); nested && method == "tasks" {
			return model.Task{ID: "job", State: "succeeded", Spec: model.TaskSpec{ID: "job", Capability: "exec.run"}, Result: command}, nil
		}
		return command, nil
	}, func(t *testing.T, worker *fakeTaskWorker, session *mcp.ClientSession) {
		run := map[string]any{"command": "make"}
		for _, tc := range []struct {
			tool string
			args map[string]any
			task bool
		}{
			{"control_call", map[string]any{"node": "worker", "method": "exec.run", "params": run}, false},
			{"control_call", map[string]any{"node": "worker", "method": "tasks.get", "params": map[string]any{"id": "job"}}, true},
			{"control_delegate", map[string]any{"node": "worker", "target": "peer", "method": "agent.run", "params": run}, false},
			{"control_task_get", map[string]any{"node": "worker", "id": "job"}, true},
			{"control_task_start", map[string]any{"node": "worker", "task": map[string]any{"id": "job", "capability": "exec.run", "args": run}, "waitSeconds": 5}, true},
		} {
			for _, full := range []bool{false, true} {
				if full {
					tc.args["fullOutput"] = true
				}
				text, isError := callVaultTool(t, session, tc.tool, tc.args)
				if isError {
					t.Fatalf("%s: %s", tc.tool, text)
				}
				result := json.RawMessage(text)
				if tc.task {
					result = taskResultOf(result)
				}
				got := readShortened(t, result)
				if full {
					if got.McpOmitted != nil || got.Stdout != long {
						t.Errorf("%s with fullOutput returned %d bytes, %+v", tc.tool, len(got.Stdout), got.McpOmitted)
					}
					continue
				}
				if got.McpOmitted == nil || got.McpOmitted.Rest != "" != tc.task || len(text) > mcpOutputBudget+1024 {
					t.Fatalf("%s returned %d bytes, %+v", tc.tool, len(text), got.McpOmitted)
				}
				checkCut(t, long, got.Stdout, got.McpOmitted.StdoutBytes)
			}
		}
		if text, isError := callVaultTool(t, session, "control_call", map[string]any{"node": "worker", "method": "exec.run", "fullOutput": "yes"}); !isError || !strings.Contains(text, "not_sent") {
			t.Fatalf("accepted an invalid option: %s", text)
		}
		_ = worker
	})
}
