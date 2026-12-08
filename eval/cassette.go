package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"

	"github.com/Vasant18/wayne/llm"
)

// Cassette is the model's side of one trial: every request the engine
// sent and what came back. Recorded once against a real model, it replays
// the trial offline, for free, as often as CI likes.
type Cassette struct {
	Version int    `json:"version"`
	Turns   []Turn `json:"turns"`

	mu   sync.Mutex
	next int
}

// Turn is one model call.
type Turn struct {
	Request  llm.Request  `json:"request"`
	Response llm.Response `json:"response"`
	// Error is set when the call failed; Response is then empty.
	Error string `json:"error,omitempty"`
}

const cassetteVersion = 1

// LoadCassette reads a cassette written by Save.
func LoadCassette(path string) (*Cassette, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Cassette
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("cassette %s: %w", path, err)
	}
	if c.Version != cassetteVersion {
		return nil, fmt.Errorf("cassette %s: version %d, want %d", path, c.Version, cassetteVersion)
	}
	return &c, nil
}

// Save writes the cassette as indented JSON, so a re-recording shows up
// as a readable diff in review.
func (c *Cassette) Save(path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Version = cassetteVersion
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

func (c *Cassette) add(t Turn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Turns = append(c.Turns, t)
}

// Record wraps m so every call is added to c. It streams when m does.
func Record(m llm.Model, c *Cassette) llm.Model { return &recorder{m: m, c: c} }

type recorder struct {
	m llm.Model
	c *Cassette
}

func (r *recorder) Generate(ctx context.Context, req llm.Request) (llm.Response, error) {
	resp, err := r.m.Generate(ctx, req)
	r.save(req, resp, err)
	return resp, err
}

func (r *recorder) Stream(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	s, ok := r.m.(llm.Streamer)
	if !ok {
		return r.Generate(ctx, req)
	}
	resp, err := s.Stream(ctx, req, onDelta)
	r.save(req, resp, err)
	return resp, err
}

func (r *recorder) save(req llm.Request, resp llm.Response, err error) {
	if err != nil && canceled(err) {
		return // the caller gave up; nothing the model did
	}
	t := Turn{Request: req, Response: resp}
	if err != nil {
		t.Response, t.Error = llm.Response{}, err.Error()
	}
	r.c.add(t)
}

func canceled(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// ErrDrift means the engine sent a request the cassette did not record:
// a prompt, a tool, a tool result or the engine itself changed. Either it
// is a regression, or the cassette needs recording again.
var ErrDrift = errors.New("the request differs from the recording")

// Replay plays c back. Each call must send the request that was recorded
// at that point, or it fails with ErrDrift and says what changed.
func Replay(c *Cassette) llm.Model { return &replayer{c: c} }

type replayer struct{ c *Cassette }

func (r *replayer) Generate(_ context.Context, req llm.Request) (llm.Response, error) {
	r.c.mu.Lock()
	n := r.c.next
	r.c.next++
	r.c.mu.Unlock()
	if n >= len(r.c.Turns) {
		return llm.Response{}, &llm.Error{Kind: llm.ErrBadRequest, Message: fmt.Sprintf("%v: the recording has %d turns and this is turn %d", ErrDrift, len(r.c.Turns), n+1), Err: ErrDrift}
	}
	t := r.c.Turns[n]
	if d := diffRequest(t.Request, req); d != "" {
		return llm.Response{}, &llm.Error{Kind: llm.ErrBadRequest, Message: fmt.Sprintf("%v at turn %d: %s", ErrDrift, n+1, d), Err: ErrDrift}
	}
	if t.Error != "" {
		return llm.Response{}, &llm.Error{Kind: llm.ErrUnclassified, Message: "recorded failure: " + t.Error}
	}
	return t.Response, nil
}

// Stream replays the turn as one delta per block, so streaming observers
// see the same text.
func (r *replayer) Stream(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	resp, err := r.Generate(ctx, req)
	if err != nil {
		return resp, err
	}
	for i, b := range resp.Message.Blocks {
		switch b.Kind {
		case llm.KindText:
			onDelta(llm.Delta{Kind: llm.DeltaText, Index: i, Text: b.Text})
		case llm.KindToolUse:
			onDelta(llm.Delta{Kind: llm.DeltaToolInput, Index: i, Text: string(b.Input), ToolName: b.ToolName})
		}
	}
	return resp, nil
}

// Remaining is how many recorded turns were not replayed: a run that now
// finishes early has changed too.
func (c *Cassette) Remaining() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.Turns) - c.next
}

// diffRequest says where got first differs from want, or "" if it does not.
func diffRequest(want, got llm.Request) string {
	if want.System != got.System {
		return "the system prompt changed: " + snippet(want.System, got.System)
	}
	if want.MaxTokens != got.MaxTokens {
		return fmt.Sprintf("max_tokens changed from %d to %d", want.MaxTokens, got.MaxTokens)
	}
	names := func(specs []llm.ToolSpec) []string {
		var out []string
		for _, s := range specs {
			out = append(out, s.Name)
		}
		return out
	}
	if w, g := names(want.Tools), names(got.Tools); !slices.Equal(w, g) {
		return fmt.Sprintf("the tool list changed from %v to %v", w, g)
	}
	for i := range want.Tools {
		w, g := want.Tools[i], got.Tools[i]
		if w.Description != g.Description {
			return fmt.Sprintf("tool %s has a new description: %s", w.Name, snippet(w.Description, g.Description))
		}
		if !jsonEqual(w.InputSchema, g.InputSchema) {
			return fmt.Sprintf("tool %s has a new input schema", w.Name)
		}
	}
	for i := 0; i < min(len(want.Messages), len(got.Messages)); i++ {
		if d := diffMessage(want.Messages[i], got.Messages[i]); d != "" {
			return fmt.Sprintf("message %d (%s): %s", i+1, want.Messages[i].Role, d)
		}
	}
	if len(want.Messages) != len(got.Messages) {
		return fmt.Sprintf("the recording has %d messages, the run sent %d", len(want.Messages), len(got.Messages))
	}
	return ""
}

func diffMessage(want, got llm.Message) string {
	if want.Role != got.Role {
		return fmt.Sprintf("role changed to %s", got.Role)
	}
	if len(want.Blocks) != len(got.Blocks) {
		return fmt.Sprintf("%d blocks recorded, %d sent", len(want.Blocks), len(got.Blocks))
	}
	for j := range want.Blocks {
		w, g := want.Blocks[j], got.Blocks[j]
		switch {
		case w.Kind != g.Kind:
			return fmt.Sprintf("block %d is %s, was %s", j+1, g.Kind, w.Kind)
		case w.Text != g.Text:
			return fmt.Sprintf("block %d (%s) text: %s", j+1, w.Kind, snippet(w.Text, g.Text))
		case w.ToolName != g.ToolName || w.ToolUseID != g.ToolUseID || w.IsError != g.IsError || !jsonEqual(w.Input, g.Input):
			return fmt.Sprintf("block %d (%s %s) changed", j+1, w.Kind, w.ToolName)
		case w.Signature != g.Signature || w.Data != g.Data || w.InvalidInput != g.InvalidInput:
			return fmt.Sprintf("block %d (%s) changed", j+1, w.Kind)
		}
	}
	return ""
}

func jsonEqual(a, b json.RawMessage) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return string(a) == string(b)
	}
	return reflect.DeepEqual(x, y)
}

// snippet shows both sides around the first character that differs.
func snippet(want, got string) string {
	i := 0
	for i < len(want) && i < len(got) && want[i] == got[i] {
		i++
	}
	cut := func(s string) string {
		start, end := max(0, i-30), min(len(s), i+50)
		out := s[start:end]
		if start > 0 {
			out = "…" + out
		}
		if end < len(s) {
			out += "…"
		}
		return out
	}
	return fmt.Sprintf("recorded %q, now %q", cut(want), cut(got))
}
