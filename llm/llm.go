// Package llm is the provider-neutral language WAYNE speaks to models.
//
// The engine never imports a provider SDK. It builds a Request out of these
// types, hands it to a Model, and reads a Response back. Adapters such as
// llm/anthropic translate to and from the wire format.
package llm

import (
	"context"
	"encoding/json"
)

// Role is who wrote a message.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// BlockKind is the type of one piece of a message.
type BlockKind string

const (
	KindText       BlockKind = "text"
	KindToolUse    BlockKind = "tool_use"
	KindToolResult BlockKind = "tool_result"
	// Thinking blocks are opaque to the engine. They carry a signature that
	// the provider checks, so they must go back exactly as they came.
	KindThinking         BlockKind = "thinking"
	KindRedactedThinking BlockKind = "redacted_thinking"
)

// Block is one piece of a message. Only the fields for its Kind are set.
type Block struct {
	Kind BlockKind `json:"kind"`

	Text string `json:"text,omitempty"`

	// KindToolUse
	ToolUseID string          `json:"tool_use_id,omitempty"`
	ToolName  string          `json:"tool_name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	// InvalidInput holds what the model sent when it was not valid JSON,
	// which can happen when tool input is streamed. Input is then {} so the
	// block can still be sent back, and the tool must not run.
	InvalidInput string `json:"invalid_input,omitempty"`

	// KindToolResult (ToolUseID links it to the call)
	IsError bool `json:"is_error,omitempty"`

	// KindThinking / KindRedactedThinking
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
}

// Text returns a text block.
func Text(s string) Block { return Block{Kind: KindText, Text: s} }

// ToolResult returns the answer to one tool call.
func ToolResult(toolUseID, content string, isError bool) Block {
	return Block{Kind: KindToolResult, ToolUseID: toolUseID, Text: content, IsError: isError}
}

// Message is one turn of the conversation.
type Message struct {
	Role   Role    `json:"role"`
	Blocks []Block `json:"blocks"`
}

// UserText is the common case of a user turn with one text block.
func UserText(s string) Message {
	return Message{Role: RoleUser, Blocks: []Block{Text(s)}}
}

// Text joins the text blocks of a message.
func (m Message) Text() string {
	var out string
	for _, b := range m.Blocks {
		if b.Kind == KindText {
			out += b.Text
		}
	}
	return out
}

// ToolCalls returns the tool_use blocks of a message, in order.
func (m Message) ToolCalls() []Block {
	var calls []Block
	for _, b := range m.Blocks {
		if b.Kind == KindToolUse {
			calls = append(calls, b)
		}
	}
	return calls
}

// ToolSpec describes a tool to the model. InputSchema is a JSON Schema object.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// Request is everything the model needs for one turn.
type Request struct {
	System    string     `json:"system,omitempty"`
	Messages  []Message  `json:"messages"`
	Tools     []ToolSpec `json:"tools,omitempty"`
	MaxTokens int        `json:"max_tokens"`
}

// StopReason says why the model stopped generating.
type StopReason string

const (
	StopEndTurn       StopReason = "end_turn"
	StopToolUse       StopReason = "tool_use"
	StopMaxTokens     StopReason = "max_tokens"
	StopSequence      StopReason = "stop_sequence"
	StopPauseTurn     StopReason = "pause_turn"
	StopRefusal       StopReason = "refusal"
	StopContextWindow StopReason = "model_context_window_exceeded"
)

// Usage counts tokens. Adapters fill in what their provider reports.
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

// Add returns the sum of two usages.
func (u Usage) Add(o Usage) Usage {
	return Usage{
		InputTokens:      u.InputTokens + o.InputTokens,
		OutputTokens:     u.OutputTokens + o.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens + o.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens + o.CacheWriteTokens,
	}
}

// Total is every token the provider processed, cached or not.
func (u Usage) Total() int {
	return u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

// Response is one model turn.
type Response struct {
	Message    Message    `json:"message"`
	StopReason StopReason `json:"stop_reason"`
	Usage      Usage      `json:"usage"`
	// RefusalCategory is set when StopReason is StopRefusal and the provider
	// says why.
	RefusalCategory string `json:"refusal_category,omitempty"`
	// ID is the provider's id for this response, for support tickets.
	ID string `json:"id,omitempty"`
}

// Model generates one turn. Implementations retry transient failures
// themselves and return an *Error when they give up.
type Model interface {
	Generate(ctx context.Context, req Request) (Response, error)
}

// DeltaKind is what a streamed fragment belongs to.
type DeltaKind string

const (
	DeltaText      DeltaKind = "text"
	DeltaThinking  DeltaKind = "thinking"
	DeltaToolInput DeltaKind = "tool_input" // partial JSON, not parseable on its own
)

// Delta is a fragment of a turn, delivered while the model is still
// generating it.
type Delta struct {
	Kind DeltaKind
	// Index is the block of the turn the fragment belongs to.
	Index int
	Text  string
	// ToolName is set on DeltaToolInput fragments.
	ToolName string
}

// Streamer is a Model that can report a turn as it is generated. The
// Response it returns is the same one Generate would have returned.
type Streamer interface {
	Model
	Stream(ctx context.Context, req Request, onDelta func(Delta)) (Response, error)
}

// ModelFunc lets a plain function act as a Model.
type ModelFunc func(ctx context.Context, req Request) (Response, error)

func (f ModelFunc) Generate(ctx context.Context, req Request) (Response, error) { return f(ctx, req) }
