// Package scripted is a fake Model that plays back a fixed list of turns.
// It makes engine tests deterministic and free: no network, no API key.
package scripted

import (
	"context"
	"encoding/json"
	"fmt"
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
