package openai

import (
	"context"
	"strings"
	"testing"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/tool"
)

func TestEngineOverChatCompletions(t *testing.T) {
	f, m := newFake(t,
		sse(`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"add","arguments":"{\"a\":2,\"b\":3}"}}]},"finish_reason":"tool_calls"}]}`, `[DONE]`),
		sse(`{"choices":[{"delta":{"content":"2+3=5"},"finish_reason":"stop"}]}`, `[DONE]`),
	)
	add := tool.New("add", "add two integers", func(_ context.Context, in struct {
		A int `json:"a"`
		B int `json:"b"`
	}) (string, error) {
		return "5", nil
	}, tool.ReadOnly())
	reg, _ := tool.NewRegistry(add)
	e, _ := wayne.New(wayne.Config{Model: m, Tools: reg, Stream: true})
	res, err := e.Run(context.Background(), "what is 2+3?")
	if err != nil || res.Output != "2+3=5" || res.Status != wayne.StatusDone {
		t.Fatalf("%v %+v", err, res)
	}
	// The second request carries the tool result as a "tool" message.
	msgs := f.bodies[1]["messages"].([]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if last["role"] != "tool" || last["tool_call_id"] != "c1" || last["content"] != "5" {
		t.Errorf("last message %v", last)
	}
	if !strings.Contains(f.bodies[0]["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)["parameters"].(map[string]any)["type"].(string), "object") {
		t.Error("schema not sent")
	}
}
