package model

import (
	"bytes"
	"encoding/json"
)

// Normalized returns the instruction used for acceptance, preflight and
// reconciliation. It neither allocates a task ID nor changes the caller's tags.
func (spec TaskSpec) Normalized() (TaskSpec, error) {
	if len(spec.Args) == 0 {
		spec.Args = json.RawMessage(`{}`)
	}
	var args any
	decoder := json.NewDecoder(bytes.NewReader(spec.Args))
	decoder.UseNumber()
	if err := decoder.Decode(&args); err != nil {
		return spec, err
	}
	spec.Args = JSON(args)
	if spec.TimeoutSeconds == 0 {
		spec.TimeoutSeconds = 3600
	}
	tags, err := NormalizeTaskTags(spec.Tags)
	if err != nil {
		return spec, err
	}
	spec.Tags = tags
	return spec, nil
}
