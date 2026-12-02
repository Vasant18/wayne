// Package anthropic connects WAYNE to Claude through the official Go SDK.
//
// It only translates: llm.Request becomes a Messages API request, the
// response becomes an llm.Response, and SDK errors become *llm.Error. The
// SDK already retries 408, 409, 429 and 5xx with backoff, so this package
// does not retry again.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/Vasant18/wayne/llm"
)

// DefaultModel is used when Config.Model is empty.
const DefaultModel = "claude-opus-5"

// Config sets up a Model. The zero value works: it reads ANTHROPIC_API_KEY
// (and ANTHROPIC_BASE_URL, if set) from the environment.
type Config struct {
	Model string
	// Effort is "low", "medium", "high", "xhigh" or "max". Empty leaves the
	// API default, which is "high".
	Effort string
	// NoCache turns off automatic prompt caching. An agent resends the whole
	// transcript every turn, so caching is on by default.
	NoCache bool
	// NoEagerToolInput stops tool input from streaming while it is written.
	// Turn it on behind a proxy or gateway that rejects the field.
	NoEagerToolInput bool
	// Options go straight to the SDK client: API key, base URL, retries,
	// HTTP client.
	Options []option.RequestOption
}

// Model is an llm.Model backed by the Claude Messages API.
type Model struct {
	client sdk.Client
	cfg    Config
}

// New returns a Model.
func New(cfg Config) *Model {
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	return &Model{client: sdk.NewClient(cfg.Options...), cfg: cfg}
}

// Generate sends one turn to Claude.
func (m *Model) Generate(ctx context.Context, req llm.Request) (llm.Response, error) {
	params, err := m.params(req)
	if err != nil {
		return llm.Response{}, err
	}
	msg, err := m.client.Messages.New(ctx, params)
	if err != nil {
		return llm.Response{}, classify(ctx, err)
	}
	return fromMessage(msg, nil), nil
}

func (m *Model) params(req llm.Request) (sdk.MessageNewParams, error) {
	p := sdk.MessageNewParams{
		Model:     sdk.Model(m.cfg.Model),
		MaxTokens: int64(req.MaxTokens),
	}
	if req.System != "" {
		p.System = []sdk.TextBlockParam{{Text: req.System}}
	}
	if !m.cfg.NoCache {
		p.CacheControl = sdk.NewCacheControlEphemeralParam()
	}
	if m.cfg.Effort != "" {
		p.OutputConfig = sdk.OutputConfigParam{Effort: sdk.OutputConfigEffort(m.cfg.Effort)}
	}
	for _, spec := range req.Tools {
		t, err := toolParam(spec)
		if err != nil {
			return p, err
		}
		p.Tools = append(p.Tools, sdk.ToolUnionParam{OfTool: &t})
	}
	for _, msg := range req.Messages {
		blocks, err := toBlocks(msg.Blocks)
		if err != nil {
			return p, err
		}
		if msg.Role == llm.RoleAssistant {
			p.Messages = append(p.Messages, sdk.NewAssistantMessage(blocks...))
		} else {
			p.Messages = append(p.Messages, sdk.NewUserMessage(blocks...))
		}
	}
	return p, nil
}

// toolParam splits a JSON Schema into the SDK's typed fields and keeps
// everything else (additionalProperties, $defs...) as extra fields, so the
// schema reaches the API unchanged.
func toolParam(spec llm.ToolSpec) (sdk.ToolParam, error) {
	var schema map[string]any
	if err := json.Unmarshal(spec.InputSchema, &schema); err != nil {
		return sdk.ToolParam{}, fmt.Errorf("anthropic: tool %s: bad schema: %w", spec.Name, err)
	}
	in := sdk.ToolInputSchemaParam{Properties: schema["properties"], ExtraFields: map[string]any{}}
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			if s, ok := r.(string); ok {
				in.Required = append(in.Required, s)
			}
		}
	}
	for k, v := range schema {
		if k != "type" && k != "properties" && k != "required" {
			in.ExtraFields[k] = v
		}
	}
	t := sdk.ToolParam{Name: spec.Name, InputSchema: in}
	if spec.Description != "" {
		t.Description = sdk.String(spec.Description)
	}
	return t, nil
}

func toBlocks(blocks []llm.Block) ([]sdk.ContentBlockParamUnion, error) {
	out := make([]sdk.ContentBlockParamUnion, 0, len(blocks))
	for _, b := range blocks {
		switch b.Kind {
		case llm.KindText:
			out = append(out, sdk.NewTextBlock(b.Text))
		case llm.KindToolUse:
			input := b.Input
			if len(input) == 0 {
				input = json.RawMessage("{}")
			}
			out = append(out, sdk.NewToolUseBlock(b.ToolUseID, input, b.ToolName))
		case llm.KindToolResult:
			out = append(out, sdk.NewToolResultBlock(b.ToolUseID, b.Text, b.IsError))
		case llm.KindThinking:
			out = append(out, sdk.NewThinkingBlock(b.Signature, b.Text))
		case llm.KindRedactedThinking:
			out = append(out, sdk.NewRedactedThinkingBlock(b.Data))
		default:
			return nil, fmt.Errorf("anthropic: cannot send a %q block", b.Kind)
		}
	}
	return out, nil
}

// fromMessage converts a finished turn. invalid maps content indexes of
// tool calls whose streamed input was not valid JSON to that raw input.
func fromMessage(msg *sdk.Message, invalid map[int]string) llm.Response {
	resp := llm.Response{
		Message:    llm.Message{Role: llm.RoleAssistant},
		StopReason: llm.StopReason(msg.StopReason),
		ID:         msg.ID,
		Usage: llm.Usage{
			InputTokens:      int(msg.Usage.InputTokens),
			OutputTokens:     int(msg.Usage.OutputTokens),
			CacheReadTokens:  int(msg.Usage.CacheReadInputTokens),
			CacheWriteTokens: int(msg.Usage.CacheCreationInputTokens),
		},
	}
	if resp.StopReason == llm.StopRefusal {
		resp.RefusalCategory = string(msg.StopDetails.Category)
	}
	for i, c := range msg.Content {
		switch c.Type {
		case "text":
			resp.Message.Blocks = append(resp.Message.Blocks, llm.Text(c.Text))
		case "tool_use":
			b := llm.Block{
				Kind: llm.KindToolUse, ToolUseID: c.ID, ToolName: c.Name,
				Input: append(json.RawMessage(nil), c.Input...),
			}
			if raw, ok := invalid[i]; ok {
				b.Input, b.InvalidInput = json.RawMessage("{}"), raw
			}
			resp.Message.Blocks = append(resp.Message.Blocks, b)
		case "thinking":
			resp.Message.Blocks = append(resp.Message.Blocks, llm.Block{
				Kind: llm.KindThinking, Text: c.Thinking, Signature: c.Signature,
			})
		case "redacted_thinking":
			resp.Message.Blocks = append(resp.Message.Blocks, llm.Block{
				Kind: llm.KindRedactedThinking, Data: c.Data,
			})
		}
	}
	return resp
}

// classify turns an SDK error into an *llm.Error. A canceled context is
// returned as-is: the caller gave up, the provider did nothing wrong.
func classify(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var apiErr *sdk.Error
	if errors.As(err, &apiErr) {
		return &llm.Error{
			Kind:      llm.KindForStatus(apiErr.StatusCode),
			Status:    apiErr.StatusCode,
			RequestID: apiErr.RequestID,
			Message:   apiMessage(apiErr),
			Err:       err,
		}
	}
	return &llm.Error{Kind: llm.ErrTransport, Message: transportMessage(err), Err: err}
}

// apiMessage is the API's own explanation, without the request URL that
// the SDK's Error() puts in front of it.
func apiMessage(e *sdk.Error) string {
	var body struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(e.RawJSON()), &body) == nil && body.Error.Message != "" {
		return body.Error.Type + ": " + body.Error.Message
	}
	return http.StatusText(e.StatusCode)
}

// transportMessage drops the user info and query string from the URL in a
// network error, where gateways sometimes put credentials.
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
