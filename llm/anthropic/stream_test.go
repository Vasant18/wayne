package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/Vasant18/wayne/llm"
)

// sse turns a list of JSON events into a server-sent event stream.
func sse(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		var head struct{ Type string }
		_ = json.Unmarshal([]byte(e), &head)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", head.Type, e)
	}
	return b.String()
}

func streamTurn(stop string, toolInputParts ...string) string {
	events := []string{
		`{"type":"message_start","message":{"id":"msg_s","type":"message","role":"assistant","model":"claude-opus-5","content":[],"stop_reason":null,"usage":{"input_tokens":30,"output_tokens":1,"cache_read_input_tokens":500}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Let me "}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"add."}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"add","input":{}}}`,
	}
	for _, p := range toolInputParts {
		q, _ := json.Marshal(p)
		events = append(events, `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":`+string(q)+`}}`)
	}
	events = append(events,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"`+stop+`","stop_sequence":null},"usage":{"output_tokens":25}}`,
		`{"type":"message_stop"}`,
	)
	return sse(events...)
}

type fakeStream struct {
	status int
	body   string
	got    map[string]any
}

func (f *fakeStream) start(t *testing.T, cfg Config) *Model {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &f.got)
		if f.status != 200 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(f.status)
			_, _ = io.WriteString(w, f.body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, f.body)
	}))
	t.Cleanup(srv.Close)
	cfg.Options = []option.RequestOption{option.WithBaseURL(srv.URL), option.WithAPIKey("k"), option.WithMaxRetries(0)}
	return New(cfg)
}

var streamReq = llm.Request{
	MaxTokens: 64000,
	Messages:  []llm.Message{llm.UserText("2+3?")},
	Tools:     []llm.ToolSpec{{Name: "add", InputSchema: addSchema}},
}

func TestStream(t *testing.T) {
	f := &fakeStream{status: 200, body: streamTurn("tool_use", `{"a": 2`, `, "b": 3}`)}
	m := f.start(t, Config{})
	var text, input strings.Builder
	resp, err := m.Stream(context.Background(), streamReq, func(d llm.Delta) {
		switch d.Kind {
		case llm.DeltaText:
			text.WriteString(d.Text)
		case llm.DeltaToolInput:
			if d.ToolName != "add" || d.Index != 1 {
				t.Errorf("tool delta %+v", d)
			}
			input.WriteString(d.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "Let me add." || input.String() != `{"a": 2, "b": 3}` {
		t.Errorf("deltas: text %q input %q", text.String(), input.String())
	}
	if resp.StopReason != llm.StopToolUse || resp.Message.Text() != "Let me add." {
		t.Errorf("response %+v", resp)
	}
	call := resp.Message.ToolCalls()[0]
	if string(call.Input) != `{"a": 2, "b": 3}` || call.InvalidInput != "" {
		t.Errorf("tool call %+v", call)
	}
	if want := (llm.Usage{InputTokens: 30, OutputTokens: 25, CacheReadTokens: 500}); resp.Usage != want {
		t.Errorf("usage %+v", resp.Usage)
	}
	if f.got["stream"] != true {
		t.Error("request did not ask for a stream")
	}
	tools, _ := f.got["tools"].([]any)
	if tool, _ := tools[0].(map[string]any); tool["eager_input_streaming"] != true {
		t.Errorf("eager_input_streaming not set: %v", tool)
	}
}

func TestStreamMarksBrokenToolInput(t *testing.T) {
	f := &fakeStream{status: 200, body: streamTurn("max_tokens", `{"a": 2, "b`)}
	resp, err := f.start(t, Config{}).Stream(context.Background(), streamReq, func(llm.Delta) {})
	if err != nil {
		t.Fatal(err)
	}
	call := resp.Message.ToolCalls()[0]
	if call.InvalidInput != `{"a": 2, "b` || string(call.Input) != "{}" {
		t.Errorf("broken input should be flagged, got input %s invalid %q", call.Input, call.InvalidInput)
	}
	if resp.StopReason != llm.StopMaxTokens {
		t.Errorf("stop %s", resp.StopReason)
	}
}

func TestStreamWithoutEagerInput(t *testing.T) {
	f := &fakeStream{status: 200, body: streamTurn("tool_use", `{"a":1,"b":1}`)}
	if _, err := f.start(t, Config{NoEagerToolInput: true}).Stream(context.Background(), streamReq, func(llm.Delta) {}); err != nil {
		t.Fatal(err)
	}
	tools, _ := f.got["tools"].([]any)
	if tool, _ := tools[0].(map[string]any); tool["eager_input_streaming"] != nil {
		t.Errorf("eager_input_streaming sent although disabled: %v", tool)
	}
}

func TestStreamError(t *testing.T) {
	f := &fakeStream{status: 529, body: `{"type":"error","error":{"type":"overloaded_error","message":"busy"}}`}
	_, err := f.start(t, Config{}).Stream(context.Background(), streamReq, func(llm.Delta) {})
	var le *llm.Error
	if !errors.As(err, &le) || le.Kind != llm.ErrOverloaded || !strings.Contains(err.Error(), "busy") {
		t.Errorf("got %v", err)
	}
}
