package learn

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// fakeClaude plays back Messages API responses in order and keeps every
// request body, so the test can see the conversation grow.
func fakeClaude(t *testing.T, replies ...string) (anthropic.Client, *[]string) {
	t.Helper()
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		if len(bodies) > len(replies) {
			http.Error(w, `{"type":"error","error":{"type":"api_error","message":"script ended"}}`, 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, replies[len(bodies)-1])
	}))
	t.Cleanup(srv.Close)
	client := anthropic.NewClient(option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	return client, &bodies
}

func reply(stop string, content ...string) string {
	return `{"id":"msg","type":"message","role":"assistant","model":"m","stop_reason":"` + stop +
		`","usage":{"input_tokens":1,"output_tokens":1},"content":[` + strings.Join(content, ",") + `]}`
}

func TestLoop(t *testing.T) {
	client, bodies := fakeClaude(t,
		reply("tool_use",
			`{"type":"text","text":"Let me add."}`,
			`{"type":"tool_use","id":"t1","name":"add","input":{"a":2,"b":3}}`,
			`{"type":"tool_use","id":"t2","name":"nope","input":{}}`),
		reply("end_turn", `{"type":"text","text":"2 + 3 = 5"}`),
	)

	got, err := Run(context.Background(), client, "claude-opus-5", "what is 2+3?")
	if err != nil {
		t.Fatal(err)
	}
	if got != "2 + 3 = 5" {
		t.Errorf("answer %q", got)
	}

	// The second request carries the model's tool calls and both results,
	// the failed one marked is_error.
	var second struct {
		Messages []struct {
			Role    string            `json:"role"`
			Content []json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte((*bodies)[1]), &second); err != nil {
		t.Fatal(err)
	}
	if n := len(second.Messages); n != 3 {
		t.Fatalf("want user, assistant, user; got %d messages", n)
	}
	results := string(second.Messages[2].Content[0]) + string(second.Messages[2].Content[1])
	for _, want := range []string{`"tool_use_id":"t1"`, `"text":"5"`, `"tool_use_id":"t2"`, `"is_error":true`, `no tool called \"nope\"`} {
		if !strings.Contains(results, want) {
			t.Errorf("tool results missing %s: %s", want, results)
		}
	}
}

func TestCutOffTurnIsNotRun(t *testing.T) {
	client, bodies := fakeClaude(t,
		reply("max_tokens", `{"type":"tool_use","id":"t1","name":"add","input":{"a":2}}`),
	)
	if _, err := Run(context.Background(), client, "m", "go"); err == nil {
		t.Error("want an error for a cut-off turn")
	}
	if len(*bodies) != 1 {
		t.Errorf("the loop went on after max_tokens: %d requests", len(*bodies))
	}
}
