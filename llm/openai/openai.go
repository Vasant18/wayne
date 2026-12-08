// Package openai connects WAYNE to any server that speaks the OpenAI Chat
// Completions API: OpenAI itself, and local servers such as Ollama, vLLM,
// llama.cpp and LM Studio.
//
// It is written on net/http, not an SDK, because the point is the many
// servers that are only roughly compatible. Where they differ it takes the
// tolerant reading: a tool call without an id gets one, arguments that are
// not JSON are flagged rather than run, and tool calls with finish_reason
// "stop" are still tool calls.
package openai

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Vasant18/wayne/llm"
)

// DefaultBaseURL is OpenAI's API. Ollama serves the same API at
// http://localhost:11434/v1.
const DefaultBaseURL = "https://api.openai.com/v1"

// Config sets up a Model. Model is required.
type Config struct {
	Model string
	// BaseURL is the API root, without /chat/completions. Default DefaultBaseURL.
	BaseURL string
	// APIKey is sent as a bearer token when set. It is not read from the
	// environment here, so a key meant for OpenAI is never sent to a local
	// server by accident.
	APIKey string
	// MaxCompletionTokens sends the turn's limit as max_completion_tokens,
	// which OpenAI's reasoning models require, instead of max_tokens, which
	// is what local servers understand.
	MaxCompletionTokens bool
	// ReasoningEffort is sent as reasoning_effort when set ("low",
	// "medium", "high").
	ReasoningEffort string
	// NoStreamUsage leaves out stream_options.include_usage, for servers
	// that reject it. Their streamed turns then report no tokens.
	NoStreamUsage bool
	// MaxRetries is how often a rate-limited, overloaded or unreachable
	// server is tried again. Default 2; negative for none.
	MaxRetries int
	Headers    map[string]string
	HTTPClient *http.Client
}

// Model is an llm.Model and llm.Streamer backed by Chat Completions.
type Model struct {
	cfg  Config
	http *http.Client
}

// New returns a Model.
func New(cfg Config) *Model {
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.MaxRetries == 0 {
		cfg.MaxRetries = 2
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{}
	}
	return &Model{cfg: cfg, http: hc}
}

// Wire types: only the fields WAYNE uses.

type chatRequest struct {
	Model               string         `json:"model"`
	Messages            []chatMessage  `json:"messages"`
	Tools               []chatTool     `json:"tools,omitempty"`
	MaxTokens           int            `json:"max_tokens,omitempty"`
	MaxCompletionTokens int            `json:"max_completion_tokens,omitempty"`
	ReasoningEffort     string         `json:"reasoning_effort,omitempty"`
	Stream              bool           `json:"stream,omitempty"`
	StreamOptions       *streamOptions `json:"stream_options,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Refusal    string     `json:"refusal,omitempty"`
}

type toolCall struct {
	Index    *int   `json:"index,omitempty"` // streaming only
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type chatTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description,omitempty"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type chatResponse struct {
	ID      string `json:"id"`
	Choices []struct {
		Message      chatMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage *usage `json:"usage"`
}

type usage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *usage) toLLM() llm.Usage {
	if u == nil {
		return llm.Usage{}
	}
	// prompt_tokens includes the cached ones; WAYNE counts them apart.
	cached := min(u.PromptTokensDetails.CachedTokens, u.PromptTokens)
	return llm.Usage{InputTokens: u.PromptTokens - cached, OutputTokens: u.CompletionTokens, CacheReadTokens: cached}
}

// Generate sends one turn.
func (m *Model) Generate(ctx context.Context, req llm.Request) (llm.Response, error) {
	body, err := m.request(req, false)
	if err != nil {
		return llm.Response{}, err
	}
	resp, err := m.post(ctx, body)
	if err != nil {
		return llm.Response{}, err
	}
	defer resp.Body.Close()
	var cr chatResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponse)).Decode(&cr); err != nil {
		return llm.Response{}, m.transportError(ctx, fmt.Errorf("read response: %w", err))
	}
	if len(cr.Choices) == 0 {
		return llm.Response{}, &llm.Error{Kind: llm.ErrUnclassified, Message: "the response has no choices"}
	}
	c := cr.Choices[0]
	return toResponse(cr.ID, c.Message.Content, c.Message.Refusal, c.Message.ToolCalls, c.FinishReason, cr.Usage.toLLM()), nil
}

const maxResponse = 64 << 20

func (m *Model) request(req llm.Request, stream bool) ([]byte, error) {
	cr := chatRequest{Model: m.cfg.Model, ReasoningEffort: m.cfg.ReasoningEffort, Stream: stream}
	if m.cfg.MaxCompletionTokens {
		cr.MaxCompletionTokens = req.MaxTokens
	} else {
		cr.MaxTokens = req.MaxTokens
	}
	if stream && !m.cfg.NoStreamUsage {
		cr.StreamOptions = &streamOptions{IncludeUsage: true}
	}
	if req.System != "" {
		cr.Messages = append(cr.Messages, chatMessage{Role: "system", Content: ptr(req.System)})
	}
	for _, msg := range req.Messages {
		cr.Messages = append(cr.Messages, toMessages(msg)...)
	}
	for _, spec := range req.Tools {
		t := chatTool{Type: "function"}
		t.Function.Name, t.Function.Description, t.Function.Parameters = spec.Name, spec.Description, spec.InputSchema
		cr.Tools = append(cr.Tools, t)
	}
	return json.Marshal(cr)
}

// toMessages converts one WAYNE message. Chat Completions has no tool
// result block: each result is its own "tool" message, and they must come
// straight after the assistant turn that asked, so any text in the same
// user message (the compaction prompt, say) follows them.
func toMessages(msg llm.Message) []chatMessage {
	var text []string
	var calls []toolCall
	var results []chatMessage
	for _, b := range msg.Blocks {
		switch b.Kind {
		case llm.KindText:
			text = append(text, b.Text)
		case llm.KindToolUse:
			var tc toolCall
			tc.ID, tc.Type = b.ToolUseID, "function"
			tc.Function.Name, tc.Function.Arguments = b.ToolName, string(b.Input)
			if len(b.Input) == 0 {
				tc.Function.Arguments = "{}"
			}
			calls = append(calls, tc)
		case llm.KindToolResult:
			content := b.Text
			if b.IsError {
				// No is_error field here, so the model is told in the text.
				content = "Error: " + content
			}
			results = append(results, chatMessage{Role: "tool", ToolCallID: b.ToolUseID, Content: ptr(content)})
		}
		// Thinking blocks belong to another provider's signed format.
	}
	if msg.Role == llm.RoleAssistant {
		out := chatMessage{Role: "assistant", ToolCalls: calls}
		if len(text) > 0 {
			out.Content = ptr(strings.Join(text, "\n\n"))
		}
		return []chatMessage{out}
	}
	if len(text) > 0 {
		results = append(results, chatMessage{Role: "user", Content: ptr(strings.Join(text, "\n\n"))})
	}
	return results
}

// toResponse builds the turn from its parts, shared by Generate and Stream.
func toResponse(id string, content *string, refusal string, calls []toolCall, finish string, u llm.Usage) llm.Response {
	resp := llm.Response{ID: id, Usage: u, Message: llm.Message{Role: llm.RoleAssistant}}
	if content != nil && *content != "" {
		resp.Message.Blocks = append(resp.Message.Blocks, llm.Text(*content))
	}
	seen := map[string]bool{}
	for _, tc := range calls {
		b := llm.Block{Kind: llm.KindToolUse, ToolUseID: tc.ID, ToolName: tc.Function.Name}
		if b.ToolUseID == "" || seen[b.ToolUseID] {
			b.ToolUseID = "call_" + crand.Text()[:12] // some local servers send none
		}
		seen[b.ToolUseID] = true
		b.Input, b.InvalidInput = arguments(tc.Function.Arguments)
		resp.Message.Blocks = append(resp.Message.Blocks, b)
	}
	switch {
	case refusal != "":
		resp.StopReason = llm.StopRefusal
		resp.Message.Blocks = append(resp.Message.Blocks, llm.Text(refusal))
	case finish == "content_filter":
		resp.StopReason, resp.RefusalCategory = llm.StopRefusal, "content_filter"
	case finish == "length":
		resp.StopReason = llm.StopMaxTokens
	case len(calls) > 0:
		// Whatever finish_reason says: local servers often say "stop".
		resp.StopReason = llm.StopToolUse
	default:
		resp.StopReason = llm.StopEndTurn
	}
	return resp
}

// arguments parses a tool call's arguments. Anything that is not a JSON
// object is kept as InvalidInput, so the engine refuses to run the call.
func arguments(raw string) (json.RawMessage, string) {
	if strings.TrimSpace(raw) == "" {
		return json.RawMessage("{}"), ""
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
		return json.RawMessage("{}"), raw
	}
	return json.RawMessage(raw), ""
}

func ptr(s string) *string { return &s }

// post sends the request, retrying what is worth retrying. On success the
// caller owns the response body.
func (m *Model) post(ctx context.Context, body []byte) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		resp, err := m.send(ctx, body)
		if err == nil && resp.StatusCode < 300 {
			return resp, nil
		}
		var e *llm.Error
		if err == nil {
			e = statusError(resp)
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		} else {
			e = &llm.Error{Kind: llm.ErrTransport, Message: transportMessage(err), Err: err}
		}
		if attempt >= m.cfg.MaxRetries || !retryable(e) {
			return nil, e
		}
		wait := backoff(attempt, resp)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (m *Model) send(ctx context.Context, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.cfg.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range m.cfg.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	if m.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+m.cfg.APIKey)
	}
	return m.http.Do(req)
}

// retryable is 408, 409, 429, 5xx and no response at all, the same set the
// Claude SDK retries.
func retryable(e *llm.Error) bool {
	return e.Retryable() || e.Status == http.StatusRequestTimeout || e.Status == http.StatusConflict
}

// backoff waits 0.5s, 1s, 2s... with jitter, or what Retry-After asks,
// up to 30s.
func backoff(attempt int, resp *http.Response) time.Duration {
	if resp != nil {
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 {
			return min(time.Duration(s)*time.Second, 30*time.Second)
		}
	}
	d := 500 * time.Millisecond << attempt
	return min(d/2+rand.N(d/2+1), 30*time.Second)
}

func statusError(resp *http.Response) *llm.Error {
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &llm.Error{Kind: llm.KindForStatus(resp.StatusCode), Status: resp.StatusCode, RequestID: resp.Header.Get("X-Request-Id")}
	var body struct {
		Error json.RawMessage `json:"error"`
	}
	var detail struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	switch {
	case json.Unmarshal(raw, &body) == nil && json.Unmarshal(body.Error, &detail) == nil && detail.Message != "":
		e.Message = strings.TrimPrefix(detail.Type+": "+detail.Message, ": ")
	case json.Unmarshal(body.Error, &e.Message) == nil && e.Message != "": // Ollama: {"error": "..."}
	default:
		e.Message = http.StatusText(resp.StatusCode)
	}
	return e
}

func (m *Model) transportError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return &llm.Error{Kind: llm.ErrTransport, Message: transportMessage(err), Err: err}
}

// transportMessage names the host but not the URL, which can carry a key.
func transportMessage(err error) string {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err.Error()
	}
	host := "the API"
	if u, perr := url.Parse(ue.URL); perr == nil {
		host = u.Host
	}
	return fmt.Sprintf("%s %s: %v", ue.Op, host, ue.Err)
}
