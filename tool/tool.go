// Package tool defines what a WAYNE tool is and how its input is checked.
package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"time"

	"github.com/Vasant18/wayne/llm"
)

// Info is what the engine knows about a tool before it runs it.
type Info struct {
	Name        string
	Description string
	Schema      json.RawMessage

	// ReadOnly tools have no side effects, so the engine may run several of
	// them at once. Every other tool runs alone, in the order the model
	// asked for it.
	ReadOnly bool
	// NeedsApproval tools go through the engine's Approver first.
	NeedsApproval bool
	// Idempotent tools can safely run twice with the same input: writing
	// a whole file, or a call that passes CallKey to an API that dedupes
	// on it. After a crash the engine re-runs an interrupted idempotent
	// call; any other call with side effects is reported as interrupted.
	Idempotent bool
	// Timeout overrides the engine's default per-call timeout.
	Timeout time.Duration
}

// Spec is the part of Info the model sees.
func (i Info) Spec() llm.ToolSpec {
	return llm.ToolSpec{Name: i.Name, Description: i.Description, InputSchema: i.Schema}
}

// Tool is something the model can call. A returned error is sent back to
// the model as a failed tool result; it does not stop the run.
type Tool interface {
	Info() Info
	Run(ctx context.Context, input json.RawMessage) (string, error)
}

// InputError means the model sent input that does not match the schema.
type InputError struct{ Err error }

func (e *InputError) Error() string { return "invalid input: " + e.Err.Error() }
func (e *InputError) Unwrap() error { return e.Err }

// Option changes a tool built with New.
type Option func(*Info)

// ReadOnly marks a tool as safe to run in parallel with other read-only calls.
func ReadOnly() Option { return func(i *Info) { i.ReadOnly = true } }

// NeedsApproval routes every call through the engine's Approver.
func NeedsApproval() Option { return func(i *Info) { i.NeedsApproval = true } }

// Timeout sets a per-call timeout for this tool.
func Timeout(d time.Duration) Option { return func(i *Info) { i.Timeout = d } }

// Idempotent marks a tool as safe to repeat with the same input.
func Idempotent() Option { return func(i *Info) { i.Idempotent = true } }

type callKey struct{}

// WithCallKey attaches the idempotency key of one tool call to ctx.
func WithCallKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, callKey{}, key)
}

// CallKey is the idempotency key of the current call: the same on every
// attempt of one call, different for every other call. A tool that talks to
// an API with idempotency keys (payments, email, tickets) should send it, so
// a retry after a crash cannot do the thing twice.
func CallKey(ctx context.Context) string {
	key, _ := ctx.Value(callKey{}).(string)
	return key
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// New builds a Tool from a typed function. The schema comes from In, which
// must be a struct. Input is validated before fn runs, so fn only ever sees
// well-formed values. New panics on a bad name or an unsupported In, the
// same way regexp.MustCompile does: both are bugs found at startup.
func New[In any](name, description string, fn func(context.Context, In) (string, error), opts ...Option) Tool {
	if !validName.MatchString(name) {
		panic(fmt.Sprintf("tool: name %q must match %s", name, validName))
	}
	t := reflect.TypeFor[In]()
	if t.Kind() != reflect.Struct {
		panic(fmt.Sprintf("tool %s: input type %s must be a struct", name, t))
	}
	schema, err := SchemaFor(t)
	if err != nil {
		panic(fmt.Sprintf("tool %s: %v", name, err))
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		panic(fmt.Sprintf("tool %s: %v", name, err))
	}
	info := Info{Name: name, Description: description, Schema: raw}
	for _, opt := range opts {
		opt(&info)
	}
	return &funcTool[In]{info: info, schema: schema, fn: fn}
}

type funcTool[In any] struct {
	info   Info
	schema *Schema
	fn     func(context.Context, In) (string, error)
}

func (t *funcTool[In]) Info() Info { return t.info }

func (t *funcTool[In]) Run(ctx context.Context, input json.RawMessage) (string, error) {
	in, err := Decode[In](t.schema, input)
	if err != nil {
		return "", err
	}
	return t.fn(ctx, in)
}

// Decode validates input against schema, then unmarshals it into In.
func Decode[In any](schema *Schema, input json.RawMessage) (In, error) {
	var in In
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return in, &InputError{Err: fmt.Errorf("not valid JSON: %w", err)}
	}
	if err := schema.Validate(generic); err != nil {
		return in, &InputError{Err: err}
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return in, &InputError{Err: err}
	}
	return in, nil
}
