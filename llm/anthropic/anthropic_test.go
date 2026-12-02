package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/Vasant18/wayne/llm"
)

// fakeAPI answers POST /v1/messages with a canned status and body, and
// keeps the last request body so tests can check what went over the wire.
type fakeAPI struct {
	status int
	body   string
	got    map[string]any
}

func (f *fakeAPI) start(t *testing.T) *Model {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		f.got = nil
		_ = json.Unmarshal(raw, &f.got)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Request-Id", "req_test")
		w.WriteHeader(f.status)
		_, _ = io.WriteString(w, f.body)
	}))
	t.Cleanup(srv.Close)
	return New(Config{Effort: "medium", Options: []option.RequestOption{
		option.WithBaseURL(srv.URL),
		option.WithAPIKey("test-key"),
		option.WithMaxRetries(0),
	}})
}

const okBody = `{
  "id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5",
  "content": [
    {"type": "thinking", "thinking": "", "signature": "sig-abc"},
    {"type": "text", "text": "Adding."},
    {"type": "tool_use", "id": "toolu_1", "name": "add", "input": {"a": 2, "b": 3}}
  ],
  "stop_reason": "tool_use", "stop_details": null,
  "usage": {"input_tokens": 50, "output_tokens": 20, "cache_read_input_tokens": 900, "cache_creation_input_tokens": 100}
}`

var addSchema = json.RawMessage(`{"type":"object","properties":{"a":{"type":"integer"},"b":{"type":"integer"}},"required":["a","b"],"additionalProperties":false}`)

func TestRequestShape(t *testing.T) {
	api := &fakeAPI{status: 200, body: okBody}
	m := api.start(t)
	_, err := m.Generate(context.Background(), llm.Request{
		System:    "be brief",
		MaxTokens: 1234,
		Tools:     []llm.ToolSpec{{Name: "add", Description: "add ints", InputSchema: addSchema}},
		Messages: []llm.Message{
			llm.UserText("2+3?"),
			{Role: llm.RoleAssistant, Blocks: []llm.Block{
				{Kind: llm.KindThinking, Signature: "sig-abc"},
				{Kind: llm.KindToolUse, ToolUseID: "toolu_1", ToolName: "add", Input: json.RawMessage(`{"a":2,"b":3}`)},
			}},
			{Role: llm.RoleUser, Blocks: []llm.Block{llm.ToolResult("toolu_1", "5", false)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(api.got)
	for _, want := range []string{
		`"model":"claude-opus-5"`,
		`"max_tokens":1234`,
		`"system":[{"text":"be brief","type":"text"}]`,
		`"cache_control":{"type":"ephemeral"}`,
		`"output_config":{"effort":"medium"}`,
		`"input_schema":{"additionalProperties":false,"properties":{"a":{"type":"integer"},"b":{"type":"integer"}},"required":["a","b"],"type":"object"}`,
		`{"signature":"sig-abc","thinking":"","type":"thinking"}`,
		`{"id":"toolu_1","input":{"a":2,"b":3},"name":"add","type":"tool_use"}`,
		`{"content":[{"text":"5","type":"text"}],"is_error":false,"tool_use_id":"toolu_1","type":"tool_result"}`,
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("request is missing %s\nfull request: %s", want, got)
		}
	}
}

func TestResponseParsing(t *testing.T) {
	api := &fakeAPI{status: 200, body: okBody}
	resp, err := api.start(t).Generate(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}, MaxTokens: 10})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StopReason != llm.StopToolUse || resp.ID != "msg_1" {
		t.Errorf("stop %s id %s", resp.StopReason, resp.ID)
	}
	if want := (llm.Usage{InputTokens: 50, OutputTokens: 20, CacheReadTokens: 900, CacheWriteTokens: 100}); resp.Usage != want {
		t.Errorf("usage %+v", resp.Usage)
	}
	b := resp.Message.Blocks
	if len(b) != 3 || b[0].Kind != llm.KindThinking || b[0].Signature != "sig-abc" ||
		b[1].Text != "Adding." || b[2].ToolName != "add" || string(b[2].Input) != `{"a": 2, "b": 3}` {
		t.Errorf("blocks %+v", b)
	}
}

func TestRefusal(t *testing.T) {
	api := &fakeAPI{status: 200, body: `{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-5",
		"content":[],"stop_reason":"refusal",
		"stop_details":{"type":"refusal","category":"cyber","explanation":"no"},
		"usage":{"input_tokens":5,"output_tokens":0}}`}
	resp, err := api.start(t).Generate(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}, MaxTokens: 10})
	if err != nil || resp.StopReason != llm.StopRefusal || resp.RefusalCategory != "cyber" {
		t.Errorf("got %v %+v", err, resp)
	}
}

func TestErrorClassification(t *testing.T) {
	cases := []struct {
		status    int
		errType   string
		kind      llm.ErrorKind
		retryable bool
	}{
		{429, "rate_limit_error", llm.ErrRateLimited, true},
		{529, "overloaded_error", llm.ErrOverloaded, true},
		{401, "authentication_error", llm.ErrAuth, false},
		{400, "invalid_request_error", llm.ErrBadRequest, false},
	}
	for _, c := range cases {
		api := &fakeAPI{status: c.status, body: `{"type":"error","error":{"type":"` + c.errType + `","message":"nope"}}`}
		_, err := api.start(t).Generate(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}, MaxTokens: 10})
		var le *llm.Error
		if !errors.As(err, &le) || le.Kind != c.kind || le.Status != c.status || le.Retryable() != c.retryable || le.RequestID != "req_test" {
			t.Errorf("HTTP %d: got %#v", c.status, err)
		}
		if msg := err.Error(); !strings.Contains(msg, c.errType+": nope") || strings.Contains(msg, "http://") {
			t.Errorf("HTTP %d: message %q should carry the API message and no URL", c.status, msg)
		}
	}
}

func TestTransportError(t *testing.T) {
	m := New(Config{Options: []option.RequestOption{
		option.WithBaseURL("http://user:hunter2@127.0.0.1:1/?key=hunter2"), option.WithAPIKey("k"), option.WithMaxRetries(0),
	}})
	_, err := m.Generate(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("hi")}, MaxTokens: 10})
	var le *llm.Error
	if !errors.As(err, &le) || le.Kind != llm.ErrTransport || !le.Retryable() {
		t.Errorf("got %#v", err)
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("credentials leaked into the error: %s", err)
	}
}

func TestCanceledContextIsNotAProviderError(t *testing.T) {
	api := &fakeAPI{status: 200, body: okBody}
	m := api.start(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := m.Generate(ctx, llm.Request{Messages: []llm.Message{llm.UserText("hi")}, MaxTokens: 10})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	var le *llm.Error
	if errors.As(err, &le) {
		t.Error("a canceled call should not look like a provider failure")
	}
}
