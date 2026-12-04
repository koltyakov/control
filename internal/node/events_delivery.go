package node

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/koltyakov/control/internal/model"
)

// Environment variables that describe an event to an exec.run action, next to
// model.EventHopsEnv. An action cannot set any of them itself.
const (
	eventIDEnv           = "CONTROL_EVENT_ID"
	eventTypeEnv         = "CONTROL_EVENT_TYPE"
	eventTimeEnv         = "CONTROL_EVENT_TIME"
	eventSourceEnv       = "CONTROL_EVENT_SOURCE"
	eventSourceNameEnv   = "CONTROL_EVENT_SOURCE_NAME"
	eventSubscriptionEnv = "CONTROL_EVENT_SUBSCRIPTION"
)

var eventEnvNames = []string{eventIDEnv, eventTypeEnv, eventTimeEnv, eventSourceEnv, eventSourceNameEnv, eventSubscriptionEnv, model.EventHopsEnv}

// eventEnvelope is the JSON document an action receives. Hops already counts
// the action, like model.EventHopsEnv, so passing it on unchanged with a new
// event keeps the loop guard working.
type eventEnvelope struct {
	ID           string              `json:"id"`
	Type         string              `json:"type"`
	Time         time.Time           `json:"time"`
	Seq          uint64              `json:"seq"`
	Source       eventEnvelopeSource `json:"source"`
	Data         json.RawMessage     `json:"data,omitempty"`
	Subscription string              `json:"subscription"`
	Hops         int                 `json:"hops"`
}

type eventEnvelopeSource struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// validateEventDelivery checks at subscribe time what delivery relies on: that
// the action's arguments leave room for the event and would be read by the
// provider as they are read here.
func validateEventDelivery(action model.EventAction) error {
	switch action.Capability {
	case "exec.run":
		args, err := eventActionArgs(action, "command", "stdin", "stdinSecret", "env", "envSecrets")
		if err != nil {
			return err
		}
		if args["stdin"] != nil || args["stdinSecret"] != nil {
			return errors.New("an exec.run event action receives the event on stdin and cannot set stdin or stdinSecret")
		}
		var input struct {
			Command
			EnvSecrets map[string]string `json:"envSecrets"`
		}
		if err := decodeActionArgs(args, &input); err != nil {
			return fmt.Errorf("invalid exec.run event action: %w", err)
		}
		if input.Command.Command == "" {
			return errors.New("an exec.run event action requires a command")
		}
		return validateActionEnv(input.Env, input.EnvSecrets)
	case "http.request":
		args, err := eventActionArgs(action, "url", "method", "body", "headers", "headerSecrets")
		if err != nil {
			return err
		}
		var input struct {
			URL           string                  `json:"url"`
			Method        string                  `json:"method"`
			Body          string                  `json:"body"`
			Headers       map[string]string       `json:"headers"`
			HeaderSecrets map[string]headerSecret `json:"headerSecrets"`
		}
		if err := decodeActionArgs(args, &input); err != nil {
			return fmt.Errorf("invalid http.request event action: %w", err)
		}
		if input.URL == "" {
			return errors.New("an http.request event action requires a url")
		}
	}
	return nil
}

func decodeActionArgs(args map[string]json.RawMessage, input any) error {
	data, err := json.Marshal(args)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, input)
}

// eventActionArgs returns an action's top-level arguments without nulls, which
// providers read as absent. Providers match field names ignoring case, so
// another spelling of one of fields could hide a value from the checks above or
// compete with a delivered one.
func eventActionArgs(action model.EventAction, fields ...string) (map[string]json.RawMessage, error) {
	args := map[string]json.RawMessage{}
	if len(action.Args) != 0 {
		if err := json.Unmarshal(action.Args, &args); err != nil {
			return nil, fmt.Errorf("invalid %s event action: %w", action.Capability, err)
		}
	}
	for name, value := range args {
		for _, field := range fields {
			if name != field && strings.EqualFold(name, field) {
				return nil, fmt.Errorf("%s event action: write %q as %q", action.Capability, name, field)
			}
		}
		if string(value) == "null" {
			delete(args, name)
		}
	}
	return args, nil
}

// eventTaskSpec builds the task for one event. It depends only on its
// arguments, so reading an event again produces the same task. The event is
// untrusted input from another machine: it reaches exec.run only on stdin and
// in fixed environment variables, http.request only as a body the action left
// out, and no other capability at all.
func eventTaskSpec(sub model.EventSubscription, sourceName, epoch string, event model.Event) (model.TaskSpec, error) {
	spec := model.TaskSpec{
		ID:         model.EventTaskID(sub.ID, event.Source, epoch, event.Seq),
		Capability: sub.Action.Capability, Args: sub.Action.Args, TimeoutSeconds: sub.Action.TimeoutSeconds,
	}
	if spec.Capability != "exec.run" && spec.Capability != "http.request" {
		return spec, nil
	}
	args, err := eventActionArgs(sub.Action)
	if err != nil {
		return spec, err
	}
	data, err := model.NormalizeEventData(event.Data)
	if err != nil {
		return spec, err
	}
	hops := event.Hops + 1
	document, err := json.Marshal(eventEnvelope{
		ID: event.ID, Type: event.Type, Time: event.Time.UTC(), Seq: event.Seq,
		Source: eventEnvelopeSource{ID: event.Source, Name: sourceName}, Data: data, Subscription: sub.ID, Hops: hops,
	})
	if err != nil {
		return spec, err
	}
	envelope := model.JSON(string(document))
	switch spec.Capability {
	case "exec.run":
		env := map[string]string{}
		if args["env"] != nil {
			if err := json.Unmarshal(args["env"], &env); err != nil {
				return spec, err
			}
		}
		env[eventIDEnv], env[eventTypeEnv] = event.ID, event.Type
		env[eventTimeEnv] = event.Time.UTC().Format(time.RFC3339Nano)
		env[eventSourceEnv], env[eventSourceNameEnv] = event.Source, sourceName
		env[eventSubscriptionEnv], env[model.EventHopsEnv] = sub.ID, strconv.Itoa(hops)
		args["stdin"], args["env"] = envelope, model.JSON(env)
	case "http.request":
		if args["body"] != nil {
			return spec, nil
		}
		args["body"] = envelope
		if args["method"] == nil || string(args["method"]) == `""` {
			args["method"] = model.JSON("POST")
		}
		var headers map[string]json.RawMessage
		typed := false
		for _, field := range []string{"headerSecrets", "headers"} {
			headers = map[string]json.RawMessage{}
			if args[field] != nil {
				if err := json.Unmarshal(args[field], &headers); err != nil {
					return spec, err
				}
			}
			for name := range headers {
				typed = typed || strings.EqualFold(name, "Content-Type")
			}
		}
		if !typed {
			headers["Content-Type"] = model.JSON("application/json")
			args["headers"] = model.JSON(headers)
		}
	}
	spec.Args, err = json.Marshal(args)
	return spec, err
}

// printable makes text from another machine safe for an environment variable, a
// log line or a listing.
func printable(text string, limit int) string {
	return bounded(strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, text), limit)
}
