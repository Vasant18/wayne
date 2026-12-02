// Package scripted is a fake Model that plays back a fixed list of turns.
// It makes engine tests deterministic and free: no network, no API key.
package scripted

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/Vasant18/wayne/llm"
)

// Turn produces one model response. It sees the request, so a test can
// assert on what the engine sent before answering.
type Turn func(req llm.Request) (llm.Response, error)

// Model replays Turns in order and records every request it receives.
type Model struct {
	mu       sync.Mutex
	turns    []Turn
	requests []llm.Request
}

// New returns a Model that answers with turns, one per Generate call.
func New(turns ...Turn) *Model { return &Model{turns: turns} }

func (m *Model) Generate(ctx context.Context, req llm.Request) (llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	m.mu.Lock()
	n := len(m.requests)
	m.requests = append(m.requests, clone(req))
	if n >= len(m.turns) {
		m.mu.Unlock()
		return llm.Response{}, fmt.Errorf("scripted: no turn %d (script has %d)", n+1, len(m.turns))
	}
	turn := m.turns[n]
	m.mu.Unlock()
	return turn(req)
}

// Stream plays the turn back as deltas, a few words at a time, then
// returns the full response.
func (m *Model) Stream(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	resp, err := m.Generate(ctx, req)
	if err != nil {
		return resp, err
	}
	for i, b := range resp.Message.Blocks {
		switch b.Kind {
		case llm.KindText:
			for _, chunk := range chunks(b.Text, 3) {
				onDelta(llm.Delta{Kind: llm.DeltaText, Index: i, Text: chunk})
			}
		case llm.KindToolUse:
			raw := string(b.Input)
			if b.InvalidInput != "" {
				raw = b.InvalidInput
			}
			for _, chunk := range chunks(raw, 1) {
				onDelta(llm.Delta{Kind: llm.DeltaToolInput, Index: i, Text: chunk, ToolName: b.ToolName})
			}
		}
	}
	return resp, nil
}

// chunks splits s into pieces of n words, keeping the spaces, so joining
// the pieces gives back s.
func chunks(s string, n int) []string {
	var out []string
	words := strings.SplitAfter(s, " ")
	for len(words) > n {
		out = append(out, strings.Join(words[:n], ""))
		words = words[n:]
	}
	if rest := strings.Join(words, ""); rest != "" {
		out = append(out, rest)
	}
	return out
}

// Requests returns copies of every request seen so far.
func (m *Model) Requests() []llm.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]llm.Request(nil), m.requests...)
}

// Say ends the run with a text answer.
func Say(text string) Turn {
	return func(llm.Request) (llm.Response, error) {
		return Reply(llm.StopEndTurn, llm.Text(text)), nil
	}
}

// Call asks for one or more tool calls.
func Call(calls ...llm.Block) Turn {
	return func(llm.Request) (llm.Response, error) {
		return Reply(llm.StopToolUse, calls...), nil
	}
}

// Fail returns err from Generate.
func Fail(err error) Turn {
	return func(llm.Request) (llm.Response, error) { return llm.Response{}, err }
}

// Reply builds an assistant response with a token count per call, so
// budget tests have something to add up.
func Reply(stop llm.StopReason, blocks ...llm.Block) llm.Response {
	return llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant, Blocks: blocks},
		StopReason: stop,
		Usage:      llm.Usage{InputTokens: 100, OutputTokens: 10},
	}
}

// Use builds a tool_use block. input is marshalled to JSON.
func Use(id, name string, input any) llm.Block {
	raw, err := json.Marshal(input)
	if err != nil {
		panic(err)
	}
	return llm.Block{Kind: llm.KindToolUse, ToolUseID: id, ToolName: name, Input: raw}
}

func clone(req llm.Request) llm.Request {
	out := req
	out.Messages = make([]llm.Message, len(req.Messages))
	for i, m := range req.Messages {
		out.Messages[i] = llm.Message{Role: m.Role, Blocks: append([]llm.Block(nil), m.Blocks...)}
	}
	out.Tools = append([]llm.ToolSpec(nil), req.Tools...)
	return out
}
