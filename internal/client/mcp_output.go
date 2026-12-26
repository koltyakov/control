package client

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"

	"github.com/koltyakov/control/internal/model"
)

// mcpOutputBudget bounds the command output in one MCP result, as serialized
// text. A worker keeps up to 2 MiB per stream, far more than an agent's context
// should receive unasked.
const mcpOutputBudget = 32 << 10

// mcpOmittedField stands beside shortened output. Only the MCP adapter sets it:
// a worker's own truncated, stdoutOmitted and stderrOmitted keep describing
// what the worker dropped.
const mcpOmittedField = "mcpOmitted"

type mcpOmission struct {
	StdoutBytes int `json:"stdoutBytes"`
	StderrBytes int `json:"stderrBytes"`
	// Rest is set for tasks only. Nothing keeps the output of a direct call.
	Rest string `json:"rest,omitempty"`
}

const taskKeepsOutput = "kept by the task: read control_task_logs, or control_task_get with fullOutput"

// shortenOutput limits the command output in the result of method to
// mcpOutputBudget. Every other value stays as the worker sent it.
func shortenOutput(method string, params any, result json.RawMessage) json.RawMessage {
	if len(result) <= mcpOutputBudget {
		return result
	}
	args := rawParams(params)
	var sizes []int
	editCommands(method, args, result, false, func(command json.RawMessage, _ bool) json.RawMessage {
		if output, ok := decodeOutput(command); ok {
			sizes = append(sizes, textSize(output.Stdout), textSize(output.Stderr))
		}
		return command
	})
	share := fairShare(sizes, mcpOutputBudget)
	if share == math.MaxInt {
		return result
	}
	return editCommands(method, args, result, false, func(command json.RawMessage, kept bool) json.RawMessage {
		return shortenCommand(command, share, kept)
	})
}

// editCommands applies edit to each command result within the result of method:
// the result itself, or the inline result of a task or of a workflow's steps.
// kept says that a task retains the output.
func editCommands(method string, params, result json.RawMessage, kept bool, edit func(command json.RawMessage, kept bool) json.RawMessage) json.RawMessage {
	switch method {
	case "exec.run", "agent.run":
		return edit(result, kept)
	case "peers.call":
		var call struct {
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(params, &call) == nil {
			return editCommands(call.Method, call.Params, result, kept, edit)
		}
	case "tasks.start", "tasks.get", "tasks.cancel":
		return editTaskCommands(result, edit)
	case "workflow.run":
		return editObject(result, func(_ string, step json.RawMessage) (json.RawMessage, bool) {
			return editTaskCommands(step, edit), true
		})
	}
	return result
}

func editTaskCommands(record json.RawMessage, edit func(json.RawMessage, bool) json.RawMessage) json.RawMessage {
	var task struct {
		Spec struct {
			Capability string          `json:"capability"`
			Args       json.RawMessage `json:"args"`
		} `json:"spec"`
	}
	if json.Unmarshal(record, &task) != nil {
		return record
	}
	return editObject(record, func(key string, value json.RawMessage) (json.RawMessage, bool) {
		if key == "result" {
			value = editCommands(task.Spec.Capability, task.Spec.Args, value, true, edit)
		}
		return value, true
	})
}

type commandOutput struct {
	Stdout string          `json:"stdout"`
	Stderr string          `json:"stderr"`
	Marked json.RawMessage `json:"mcpOmitted"`
}

// decodeOutput refuses anything that does not look like a command result.
func decodeOutput(command json.RawMessage) (commandOutput, bool) {
	var output commandOutput
	err := json.Unmarshal(command, &output)
	return output, err == nil && output.Marked == nil
}

// shortenCommand cuts each stream of a command result to share.
func shortenCommand(command json.RawMessage, share int, kept bool) json.RawMessage {
	output, ok := decodeOutput(command)
	if !ok {
		return command
	}
	var cut mcpOmission
	output.Stdout, cut.StdoutBytes = cutText(output.Stdout, share)
	output.Stderr, cut.StderrBytes = cutText(output.Stderr, share)
	if cut == (mcpOmission{}) {
		return command
	}
	if kept {
		cut.Rest = taskKeepsOutput
	}
	command = editObject(command, func(key string, value json.RawMessage) (json.RawMessage, bool) {
		switch {
		case key == "stdout" && cut.StdoutBytes > 0:
			value = model.JSON(output.Stdout)
		case key == "stderr" && cut.StderrBytes > 0:
			value = model.JSON(output.Stderr)
		}
		return value, true
	})
	// The object has at least the shortened stream, so a comma is needed.
	command = append(command[:len(command)-1], `,"`+mcpOmittedField+`":`...)
	return append(append(command, model.JSON(cut)...), '}')
}

// fairShare returns the size up to which each output is kept so that all of
// them fit the budget. Outputs below it stay whole and leave what they do not
// need to the others. It returns math.MaxInt if nothing has to be cut.
func fairShare(sizes []int, budget int) int {
	slices.Sort(sizes)
	for i, size := range sizes {
		share := budget / (len(sizes) - i)
		if size > share {
			return share
		}
		budget -= size
	}
	return math.MaxInt
}

// cutText keeps the first and last characters of s within size and says between
// them how many bytes are missing.
func cutText(s string, size int) (string, int) {
	if textSize(s) <= size {
		return s, 0
	}
	head, tail := 0, len(s)
	for left := size / 2; ; {
		r, n := utf8.DecodeRuneInString(s[head:])
		if left -= runeSize(r); left < 0 {
			break
		}
		head += n
	}
	for left := size / 2; ; {
		r, n := utf8.DecodeLastRuneInString(s[:tail])
		if left -= runeSize(r); left < 0 {
			break
		}
		tail -= n
	}
	return s[:head] + fmt.Sprintf("\n... [control: %d bytes left out of this MCP result] ...\n", tail-head) + s[tail:], tail - head
}

// textSize is the length of s inside the JSON text that toolText produces.
func textSize(s string) int {
	size := 0
	for _, r := range s {
		size += runeSize(r)
	}
	return size
}

func runeSize(r rune) int {
	switch r {
	case '"', '\\', '\b', '\f', '\n', '\r', '\t':
		return 2
	case '\u2028', '\u2029':
		return 6
	}
	if r < ' ' {
		return 6
	}
	return utf8.RuneLen(r)
}
