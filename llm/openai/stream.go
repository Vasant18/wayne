package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Vasant18/wayne/llm"
)

type chunk struct {
	ID      string `json:"id"`
	Choices []struct {
		Delta struct {
			Content   *string    `json:"content"`
			Refusal   string     `json:"refusal"`
			ToolCalls []toolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *usage `json:"usage"`
}

// Stream sends one turn and reports it as it is written. A failure before
// the first byte of the answer is retried like Generate; after that the
// turn is lost, since its fragments have already been reported.
func (m *Model) Stream(ctx context.Context, req llm.Request, onDelta func(llm.Delta)) (llm.Response, error) {
	body, err := m.request(req, true)
	if err != nil {
		return llm.Response{}, err
	}
	resp, err := m.post(ctx, body)
	if err != nil {
		return llm.Response{}, err
	}
	defer resp.Body.Close()

	var (
		id, finish, refusal string
		text                strings.Builder
		hasText             bool
		calls               []*toolCall
		byIndex             = map[int]*toolCall{}
		u                   llm.Usage
		done                bool
		// Blocks are numbered in the order they first appear, the same order
		// the final message lists them in.
		textIndex = -1
		callIndex = map[*toolCall]int{}
		next      = 0
	)
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), maxResponse)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		data, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue // event:, id:, comments and blank lines
		}
		data = bytes.TrimSpace(data)
		if string(data) == "[DONE]" {
			done = true
			break
		}
		var c chunk
		if err := json.Unmarshal(data, &c); err != nil {
			// Some servers send their error as a data line mid-stream.
			if e := streamError(data); e != nil {
				return llm.Response{}, e
			}
			return llm.Response{}, &llm.Error{Kind: llm.ErrUnclassified, Message: fmt.Sprintf("bad stream chunk: %.120q", data)}
		}
		if c.ID != "" {
			id = c.ID
		}
		if c.Usage != nil {
			u = c.Usage.toLLM()
		}
		if len(c.Choices) == 0 {
			if e := streamError(data); e != nil {
				return llm.Response{}, e
			}
			continue
		}
		ch := c.Choices[0]
		if ch.FinishReason != "" {
			finish = ch.FinishReason
		}
		refusal += ch.Delta.Refusal
		if d := ch.Delta.Content; d != nil && *d != "" {
			if textIndex < 0 {
				textIndex, next = next, next+1
			}
			text.WriteString(*d)
			hasText = true
			onDelta(llm.Delta{Kind: llm.DeltaText, Index: textIndex, Text: *d})
		}
		for _, frag := range ch.Delta.ToolCalls {
			tc := callFor(frag, byIndex, &calls)
			if _, ok := callIndex[tc]; !ok {
				callIndex[tc], next = next, next+1
			}
			if frag.ID != "" {
				tc.ID = frag.ID
			}
			if frag.Function.Name != "" {
				tc.Function.Name = frag.Function.Name
			}
			tc.Function.Arguments += frag.Function.Arguments
			if frag.Function.Arguments != "" {
				onDelta(llm.Delta{Kind: llm.DeltaToolInput, Index: callIndex[tc], Text: frag.Function.Arguments, ToolName: tc.Function.Name})
			}
		}
	}
	if err := sc.Err(); err != nil {
		return llm.Response{}, m.transportError(ctx, fmt.Errorf("read stream: %w", err))
	}
	if !done && finish == "" {
		if ctx.Err() != nil {
			return llm.Response{}, ctx.Err()
		}
		return llm.Response{}, &llm.Error{Kind: llm.ErrTransport, Message: "the stream ended before the turn did"}
	}

	var content *string
	if hasText {
		content = ptr(text.String())
	}
	final := make([]toolCall, len(calls))
	for i, tc := range calls {
		final[i] = *tc
	}
	out := toResponse(id, content, refusal, final, finish, u)
	if hasText && textIndex > 0 {
		// The text came after a tool call: move it to where the deltas said.
		b := out.Message.Blocks
		t := b[0]
		copy(b, b[1:textIndex+1])
		b[textIndex] = t
	}
	return out, nil
}

// callFor finds the tool call a fragment belongs to. Fragments name their
// call by index, but some servers leave the index out or put every call at
// index 0, so a fragment with a new id always starts another call.
func callFor(frag toolCall, byIndex map[int]*toolCall, calls *[]*toolCall) *toolCall {
	start := func() *toolCall {
		tc := &toolCall{}
		*calls = append(*calls, tc)
		return tc
	}
	if frag.Index == nil {
		if n := len(*calls); n > 0 && (frag.ID == "" || frag.ID == (*calls)[n-1].ID) {
			return (*calls)[n-1] // a continuation of the last call
		}
		return start()
	}
	if tc, ok := byIndex[*frag.Index]; ok && (frag.ID == "" || tc.ID == "" || frag.ID == tc.ID) {
		return tc
	}
	tc := start()
	byIndex[*frag.Index] = tc
	return tc
}

func streamError(data []byte) *llm.Error {
	var body struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &body) != nil || len(body.Error) == 0 {
		return nil
	}
	var detail struct {
		Message string `json:"message"`
	}
	msg := string(body.Error)
	if json.Unmarshal(body.Error, &detail) == nil && detail.Message != "" {
		msg = detail.Message
	} else {
		_ = json.Unmarshal(body.Error, &msg)
	}
	return &llm.Error{Kind: llm.ErrUnclassified, Message: "the server reported an error mid-stream: " + msg}
}
