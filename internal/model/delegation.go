package model

import (
	"bytes"
	"context"
	"encoding/json"
	"time"
)

// Delegation permits one instruction, or the lifecycle of one named task.
// It is bound to its destination, subject and orchestrator owner. Instruction-only
// destinations can also bind a direct grant to the requesting account client.
type Delegation struct {
	ID         string           `json:"id"`
	Target     string           `json:"target"`
	Alias      string           `json:"alias,omitempty"`
	Subject    string           `json:"subject"`
	Owner      string           `json:"owner"`
	Method     string           `json:"method"`
	Params     json.RawMessage  `json:"params"`
	InputsFrom []DelegatedInput `json:"inputsFrom,omitempty"`
	DeliverTo  []string         `json:"deliverTo,omitempty"`
	Expires    time.Time        `json:"expires"`
}

type DelegatedInput struct {
	Node     string `json:"node"`
	Path     string `json:"path"`
	TaskID   string `json:"taskId"`
	Artifact int    `json:"artifact"`
}

// ArtifactGrant is the signed payload of an artifact token. Only the source
// and destination verify authority; clients can compare recorded provenance.
type ArtifactGrant struct {
	Subject  string `json:"subject"`
	Artifact string `json:"artifact"`
	Expires  int64  `json:"expires"`
	Access   string `json:"access,omitempty"`
	TaskID   string `json:"taskId,omitempty"`
	Output   int    `json:"output,omitempty"`
}

// SameJSON compares decoded JSON, preserving numeric precision.
func SameJSON(a, b json.RawMessage) bool {
	x, errX := CanonicalJSON(a)
	y, errY := CanonicalJSON(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

// CanonicalJSON re-encodes one JSON value with sorted object keys, without
// insignificant space and with the last of any duplicate keys. Number literals
// are unchanged. Values that are equal under SameJSON have the same form.
func CanonicalJSON(raw json.RawMessage) (json.RawMessage, error) {
	// Unmarshal also refuses anything after the first value.
	var value json.RawMessage
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(value))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte{'\n'}), nil
}

// DecodeParams decodes method parameters from their canonical form, refusing
// unknown fields. Grants compare that same form, so a method using this helper
// cannot read an instruction differently from the grant that admitted it:
// duplicate keys and nulls would otherwise decode differently into a struct.
// Empty parameters mean an empty object. Numbers decoded into an any field are
// json.Number.
func DecodeParams(params json.RawMessage, dst any) error {
	if len(params) == 0 {
		params = json.RawMessage("{}")
	}
	canonical, err := CanonicalJSON(params)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(canonical))
	d.UseNumber()
	d.DisallowUnknownFields()
	return d.Decode(dst)
}

func (d Delegation) TaskID() string {
	if d.Method != "tasks.start" {
		return ""
	}
	var spec TaskSpec
	_ = json.Unmarshal(d.Params, &spec)
	return spec.ID
}

// Matches checks instruction arguments, not just a method or capability name.
// Artifact ownership and permitted output recipients are also checked by nodes.
func (d Delegation) Matches(method string, params json.RawMessage) bool {
	if d.Method == "artifacts.open" && method == d.Method {
		var expected, actual struct {
			ID string `json:"id"`
		}
		return json.Unmarshal(d.Params, &expected) == nil && json.Unmarshal(params, &actual) == nil && expected.ID != "" && expected.ID == actual.ID
	}
	if d.Method == "artifacts.pull" && method == d.Method {
		var expected, actual struct {
			Artifact Artifact `json:"artifact"`
		}
		if json.Unmarshal(d.Params, &expected) != nil || json.Unmarshal(params, &actual) != nil {
			return false
		}
		actual.Artifact.Grant = ""
		expected.Artifact.Grant = ""
		return SameJSON(JSON(expected), JSON(actual))
	}
	if d.Method != "tasks.start" {
		return method == d.Method && SameJSON(d.Params, params)
	}
	var spec TaskSpec
	if json.Unmarshal(d.Params, &spec) != nil || spec.ID == "" {
		return false
	}
	switch method {
	case "tasks.start":
		var actual TaskSpec
		if json.Unmarshal(params, &actual) != nil || len(actual.Inputs) != len(spec.Inputs)+len(d.InputsFrom) {
			return false
		}
		for i, input := range d.InputsFrom {
			v := actual.Inputs[len(spec.Inputs)+i]
			if v.Path != input.Path || v.Artifact.Node != input.Node || v.Artifact.Grant == "" {
				return false
			}
		}
		actual.Inputs = actual.Inputs[:len(spec.Inputs)]
		return SameJSON(JSON(spec), JSON(actual))
	case "tasks.get", "tasks.cancel", "tasks.logs":
		var q struct {
			ID string `json:"id"`
		}
		return json.Unmarshal(params, &q) == nil && q.ID == spec.ID
	case "artifacts.grant":
		var q struct {
			Target string `json:"target"`
		}
		if json.Unmarshal(params, &q) != nil {
			return false
		}
		for _, target := range d.DeliverTo {
			if target == q.Target {
				return true
			}
		}
	}
	return false
}

type delegationContextKey struct{}

func WithDelegations(ctx context.Context, grants []Delegation) context.Context {
	return context.WithValue(ctx, delegationContextKey{}, grants)
}

func Delegations(ctx context.Context) []Delegation {
	grants, _ := ctx.Value(delegationContextKey{}).([]Delegation)
	return grants
}
