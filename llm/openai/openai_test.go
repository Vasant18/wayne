package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Vasant18/wayne/llm"
)

// fakeAPI answers each request with the next handler and keeps the bodies.
type fakeAPI struct {
	mu       sync.Mutex
	bodies   []map[string]any
	headers  []http.Header
	handlers []http.HandlerFunc
}

func newFake(t *testing.T, handlers ...http.HandlerFunc) (*fakeAPI, *Model) {
	f := &fakeAPI{handlers: handlers}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path %s", r.URL.Path)
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		n := len(f.bodies)
		f.bodies = append(f.bodies, body)
		f.headers = append(f.headers, r.Header.Clone())
		f.mu.Unlock()
		if n >= len(f.handlers) {
			http.Error(w, `{"error":{"message":"script ended"}}`, 500)
			return
		}
		f.handlers[n](w, r)
	}))
	t.Cleanup(srv.Close)
	return f, New(Config{Model: "m", BaseURL: srv.URL + "/v1/", APIKey: "sk-test", MaxRetries: 2})
}

func jsonReply(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, body)
	}
}

func status(code int, body string, hdr ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i+1 < len(hdr); i += 2 {
			w.Header().Set(hdr[i], hdr[i+1])
		}
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
}

func completion(message, finish, usage string) string {
	return `{"id":"chatcmpl-1","choices":[{"index":0,"message":` + message + `,"finish_reason":"` + finish + `"}],"usage":` + usage + `}`
}

const someUsage = `{"prompt_tokens":120,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":100}}`

func TestRequestShape(t *testing.T) {
	f, m := newFake(t, jsonReply(completion(`{"role":"assistant","content":"ok"}`, "stop", someUsage)))
	req := llm.Request{
		System:    "be brief",
		MaxTokens: 1000,
		Tools:     []llm.ToolSpec{{Name: "read", Description: "read a file", InputSchema: json.RawMessage(`{"type":"object"}`)}},
		Messages: []llm.Message{
			llm.UserText("read a and b"),
			{Role: llm.RoleAssistant, Blocks: []llm.Block{
				{Kind: llm.KindThinking, Text: "hmm", Signature: "sig"},
				llm.Text("reading"),
				{Kind: llm.KindToolUse, ToolUseID: "c1", ToolName: "read", Input: json.RawMessage(`{"p":"a"}`)},
				{Kind: llm.KindToolUse, ToolUseID: "c2", ToolName: "read"},
			}},
			// Results plus text in one user message, as compaction sends.
			{Role: llm.RoleUser, Blocks: []llm.Block{
				llm.ToolResult("c1", "alpha", false),
				llm.ToolResult("c2", "no such file", true),
				llm.Text("now summarize"),
			}},
		},
	}
	if _, err := m.Generate(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(f.bodies[0])
	want := `{"max_tokens":1000,"messages":[` +
		`{"content":"be brief","role":"system"},` +
		`{"content":"read a and b","role":"user"},` +
		`{"content":"reading","role":"assistant","tool_calls":[{"function":{"arguments":"{\"p\":\"a\"}","name":"read"},"id":"c1","type":"function"},{"function":{"arguments":"{}","name":"read"},"id":"c2","type":"function"}]},` +
		`{"content":"alpha","role":"tool","tool_call_id":"c1"},` +
		`{"content":"Error: no such file","role":"tool","tool_call_id":"c2"},` +
		`{"content":"now summarize","role":"user"}],` +
		`"model":"m","tools":[{"function":{"description":"read a file","name":"read","parameters":{"type":"object"}},"type":"function"}]}`
	if string(got) != want {
		t.Errorf("request\n got %s\nwant %s", got, want)
	}
	if f.headers[0].Get("Authorization") != "Bearer sk-test" {
		t.Errorf("auth header %q", f.headers[0].Get("Authorization"))
	}

	f, m = newFake(t, jsonReply(completion(`{"role":"assistant","content":"ok"}`, "stop", someUsage)))
	m.cfg.MaxCompletionTokens, m.cfg.ReasoningEffort = true, "low"
	m.Generate(context.Background(), llm.Request{MaxTokens: 50, Messages: []llm.Message{llm.UserText("hi")}})
	if b := f.bodies[0]; b["max_completion_tokens"] != 50.0 || b["max_tokens"] != nil || b["reasoning_effort"] != "low" || b["tools"] != nil {
		t.Errorf("request %v", b)
	}
}

func TestResponseMapping(t *testing.T) {
	cases := []struct {
		name, message, finish string
		stop                  llm.StopReason
		check                 func(t *testing.T, r llm.Response)
	}{
		{"text", `{"role":"assistant","content":"hello"}`, "stop", llm.StopEndTurn, func(t *testing.T, r llm.Response) {
			if r.Message.Text() != "hello" || r.Usage != (llm.Usage{InputTokens: 20, CacheReadTokens: 100, OutputTokens: 7}) || r.ID != "chatcmpl-1" {
				t.Errorf("%+v", r)
			}
		}},
		{"tool calls", `{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read","arguments":"{\"p\":\"a\"}"}},{"id":"c2","type":"function","function":{"name":"list","arguments":""}}]}`, "tool_calls", llm.StopToolUse, func(t *testing.T, r llm.Response) {
			calls := r.Message.ToolCalls()
			if len(calls) != 2 || string(calls[0].Input) != `{"p":"a"}` || string(calls[1].Input) != "{}" || calls[1].ToolUseID != "c2" {
				t.Errorf("%+v", calls)
			}
		}},
		// Local servers often say "stop" and leave the ids out.
		{"tool calls, stop, no ids", `{"role":"assistant","tool_calls":[{"function":{"name":"a","arguments":"{}"}},{"function":{"name":"b","arguments":"{}"}}]}`, "stop", llm.StopToolUse, func(t *testing.T, r llm.Response) {
			calls := r.Message.ToolCalls()
			if len(calls) != 2 || calls[0].ToolUseID == "" || calls[0].ToolUseID == calls[1].ToolUseID {
				t.Errorf("ids %q %q", calls[0].ToolUseID, calls[1].ToolUseID)
			}
		}},
		{"bad arguments", `{"role":"assistant","tool_calls":[{"id":"c1","function":{"name":"w","arguments":"{\"path\": \"a"}},{"id":"c2","function":{"name":"w","arguments":"[1]"}}]}`, "tool_calls", llm.StopToolUse, func(t *testing.T, r llm.Response) {
			calls := r.Message.ToolCalls()
			if calls[0].InvalidInput != `{"path": "a` || string(calls[0].Input) != "{}" || calls[1].InvalidInput != "[1]" {
				t.Errorf("%+v", calls)
			}
		}},
		{"length", `{"role":"assistant","content":"cut"}`, "length", llm.StopMaxTokens, nil},
		{"content filter", `{"role":"assistant","content":""}`, "content_filter", llm.StopRefusal, func(t *testing.T, r llm.Response) {
			if r.RefusalCategory != "content_filter" {
				t.Errorf("category %q", r.RefusalCategory)
			}
		}},
		{"refusal", `{"role":"assistant","content":null,"refusal":"I can't help with that."}`, "stop", llm.StopRefusal, func(t *testing.T, r llm.Response) {
			if r.Message.Text() != "I can't help with that." {
				t.Errorf("text %q", r.Message.Text())
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, m := newFake(t, jsonReply(completion(c.message, c.finish, someUsage)))
			r, err := m.Generate(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("x")}})
			if err != nil {
				t.Fatal(err)
			}
			if r.StopReason != c.stop {
				t.Errorf("stop %s, want %s", r.StopReason, c.stop)
			}
			if c.check != nil {
				c.check(t, r)
			}
		})
	}
}

func TestErrors(t *testing.T) {
	ask := func(m *Model) error {
		_, err := m.Generate(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("x")}})
		return err
	}
	f, m := newFake(t, status(401, `{"error":{"type":"invalid_request_error","message":"Incorrect API key"}}`, "X-Request-Id", "req_9"))
	var e *llm.Error
	if err := ask(m); !errors.As(err, &e) || e.Kind != llm.ErrAuth || e.RequestID != "req_9" || e.Message != "invalid_request_error: Incorrect API key" || len(f.bodies) != 1 {
		t.Errorf("401: %v (%d requests)", err, len(f.bodies))
	}
	// Ollama's error shape: a bare string.
	_, m = newFake(t, status(404, `{"error":"model \"llama9\" not found, try pulling it first"}`))
	if err := ask(m); !errors.As(err, &e) || e.Kind != llm.ErrBadRequest || !strings.Contains(e.Message, "try pulling it first") {
		t.Errorf("404: %v", err)
	}
	// A rate limit is waited out, as long as Retry-After says.
	f, m = newFake(t, status(429, `{}`, "Retry-After", "0"), jsonReply(completion(`{"content":"ok"}`, "stop", someUsage)))
	if err := ask(m); err != nil || len(f.bodies) != 2 {
		t.Errorf("429 then ok: %v (%d requests)", err, len(f.bodies))
	}
	f, m = newFake(t, status(503, ``), status(503, ``), status(503, ``), status(503, ``))
	start := time.Now()
	if err := ask(m); !errors.As(err, &e) || e.Kind != llm.ErrOverloaded || len(f.bodies) != 3 {
		t.Errorf("503s: %v (%d requests)", err, len(f.bodies))
	}
	if time.Since(start) > 3*time.Second {
		t.Error("backoff is too slow")
	}
	f, m = newFake(t, status(400, `{"error":{"message":"bad schema"}}`), jsonReply(`{}`))
	if err := ask(m); !errors.As(err, &e) || len(f.bodies) != 1 {
		t.Errorf("400 must not be retried: %v (%d requests)", err, len(f.bodies))
	}
}

func TestTransportErrorKeepsTheKeyOut(t *testing.T) {
	m := New(Config{Model: "m", BaseURL: "http://user:SECRET@127.0.0.1:1/v1?key=SECRET", MaxRetries: -1})
	_, err := m.Generate(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("x")}})
	var e *llm.Error
	if !errors.As(err, &e) || e.Kind != llm.ErrTransport || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v", err)
	}
}

func TestCanceledIsNotRetried(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	f, m := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		cancel()
		w.WriteHeader(503)
	})
	_, err := m.Generate(ctx, llm.Request{Messages: []llm.Message{llm.UserText("x")}})
	if !errors.Is(err, context.Canceled) || len(f.bodies) != 1 {
		t.Errorf("err = %v (%d requests)", err, len(f.bodies))
	}
}

func sse(chunks ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", c)
		}
	}
}

func TestStream(t *testing.T) {
	f, m := newFake(t, sse(
		`{"id":"s1","choices":[{"index":0,"delta":{"role":"assistant","content":"Let me "}}]}`,
		`{"id":"s1","choices":[{"index":0,"delta":{"content":"look."}}]}`,
		`{"id":"s1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"read","arguments":""}}]}}]}`,
		`{"id":"s1","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"c2","type":"function","function":{"name":"list","arguments":"{}"}}]}}]}`,
		`{"id":"s1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"p\":"}}]}}]}`,
		`{"id":"s1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a\"}"}}]}}]}`,
		`{"id":"s1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"id":"s1","choices":[],"usage":`+someUsage+`}`,
		`[DONE]`,
	))
	var deltas []llm.Delta
	r, err := m.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("x")}}, func(d llm.Delta) { deltas = append(deltas, d) })
	if err != nil {
		t.Fatal(err)
	}
	if b := f.bodies[0]; b["stream"] != true || b["stream_options"] == nil {
		t.Errorf("request %v", b)
	}
	calls := r.Message.ToolCalls()
	if r.Message.Text() != "Let me look." || len(calls) != 2 || string(calls[0].Input) != `{"p":"a"}` || calls[1].ToolName != "list" ||
		r.StopReason != llm.StopToolUse || r.Usage.CacheReadTokens != 100 || r.ID != "s1" {
		t.Errorf("response %+v", r)
	}
	var text, args strings.Builder
	for _, d := range deltas {
		switch d.Kind {
		case llm.DeltaText:
			text.WriteString(d.Text)
		case llm.DeltaToolInput:
			if d.Index == 1 {
				args.WriteString(d.Text)
			}
		}
	}
	if text.String() != "Let me look." || args.String() != `{"p":"a"}` {
		t.Errorf("deltas: text %q, call 1 args %q", text.String(), args.String())
	}
}

func TestStreamFromLooseServers(t *testing.T) {
	// No index, every call whole in one chunk, no [DONE], no usage.
	_, m := newFake(t, sse(
		`{"choices":[{"delta":{"tool_calls":[{"id":"a","function":{"name":"x","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"id":"b","function":{"name":"y","arguments":"{\"q\":1"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
	))
	r, err := m.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("x")}}, func(llm.Delta) {})
	if err != nil {
		t.Fatal(err)
	}
	calls := r.Message.ToolCalls()
	if len(calls) != 2 || calls[0].ToolName != "x" || string(calls[1].Input) != `{"q":1}` || r.StopReason != llm.StopToolUse {
		t.Errorf("%+v", r)
	}

	// Every call at index 0, told apart only by id.
	_, m = newFake(t, sse(
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"x","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"b","function":{"name":"y","arguments":"{}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	))
	r, _ = m.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("x")}}, func(llm.Delta) {})
	if calls := r.Message.ToolCalls(); len(calls) != 2 || calls[1].ToolUseID != "b" {
		t.Errorf("%+v", calls)
	}
}

func TestStreamFailures(t *testing.T) {
	_, m := newFake(t, sse(`{"choices":[{"delta":{"content":"half"}}]}`))
	if _, err := m.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("x")}}, func(llm.Delta) {}); err == nil ||
		!strings.Contains(err.Error(), "ended before the turn did") {
		t.Errorf("cut stream: %v", err)
	}
	_, m = newFake(t, sse(`{"error":{"message":"out of memory"}}`))
	if _, err := m.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("x")}}, func(llm.Delta) {}); err == nil ||
		!strings.Contains(err.Error(), "out of memory") {
		t.Errorf("error chunk: %v", err)
	}
	// Before any byte is read, a stream is retried like any request.
	f, m := newFake(t, status(502, ``), sse(`{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, `[DONE]`))
	if r, err := m.Stream(context.Background(), llm.Request{Messages: []llm.Message{llm.UserText("x")}}, func(llm.Delta) {}); err != nil || r.Message.Text() != "ok" || len(f.bodies) != 2 {
		t.Errorf("retry: %v %+v", err, r)
	}
}
