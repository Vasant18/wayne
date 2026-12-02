package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	sdk "github.com/anthropics/anthropic-sdk-go"

	"github.com/Vasant18/wayne/llm"
)

// Stream sends one turn and reports it fragment by fragment as Claude
// writes it. Long turns should stream: a non-streaming request with a large
// max_tokens can outlast the HTTP timeout.
//
// Tool input streams too (eager_input_streaming), so a large write_file
// argument arrives as it is written instead of in one burst at the end. The
// API then no longer checks that the input is valid JSON, and the SDK's
// accumulator quietly turns invalid input into {}. So the raw fragments are
// kept here, and a tool call whose input does not parse is returned with
// InvalidInput set. The engine answers it with an error instead of running
// the tool.
func (m *Model) Stream(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	params, err := m.params(req)
	if err != nil {
		return llm.Response{}, err
	}
	if !m.cfg.NoEagerToolInput {
		for _, t := range params.Tools {
			t.OfTool.EagerInputStreaming = sdk.Bool(true)
		}
	}

	stream := m.client.Messages.NewStreaming(ctx, params)
	defer stream.Close()

	var msg sdk.Message
	rawInput := map[int]*strings.Builder{}
	toolName := map[int]string{}
	for stream.Next() {
		ev := stream.Current()
		if err := msg.Accumulate(ev); err != nil {
			return llm.Response{}, &llm.Error{Kind: llm.ErrUnclassified, Message: "bad stream: " + err.Error(), Err: err}
		}
		i := int(ev.Index)
		switch ev.Type {
		case "content_block_start":
			if ev.ContentBlock.Type == "tool_use" {
				toolName[i] = ev.ContentBlock.Name
				rawInput[i] = &strings.Builder{}
			}
		case "content_block_delta":
			switch ev.Delta.Type {
			case "text_delta":
				onDelta(llm.Delta{Kind: llm.DeltaText, Index: i, Text: ev.Delta.Text})
			case "thinking_delta":
				onDelta(llm.Delta{Kind: llm.DeltaThinking, Index: i, Text: ev.Delta.Thinking})
			case "input_json_delta":
				if b := rawInput[i]; b != nil {
					b.WriteString(ev.Delta.PartialJSON)
				}
				onDelta(llm.Delta{Kind: llm.DeltaToolInput, Index: i, Text: ev.Delta.PartialJSON, ToolName: toolName[i]})
			}
		}
	}
	if err := stream.Err(); err != nil {
		return llm.Response{}, classify(ctx, err)
	}

	invalid := map[int]string{}
	for i, b := range rawInput {
		if raw := b.String(); raw != "" && !json.Valid([]byte(raw)) {
			invalid[i] = raw
		}
	}
	if msg.ID == "" {
		return llm.Response{}, &llm.Error{Kind: llm.ErrTransport, Message: fmt.Sprintf("stream ended before message_start (%d blocks)", len(msg.Content))}
	}
	return fromMessage(&msg, invalid), nil
}
