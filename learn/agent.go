// Package learn is an agent in one function. Read it before the engine.
//
// An agent is a loop:
//
//  1. Send the conversation and the list of tools to the model.
//  2. If the model answered in text, you are done.
//  3. If it asked for tools, run them, add the results to the conversation,
//     and go back to 1.
//
// That is the whole idea. The production engine in the parent package is
// the same loop plus what this one skips:
//
//   - parallel tool calls, and ordering around ones with side effects (tools.go)
//   - timeouts and panic recovery per tool call (tools.go)
//   - approval before tools that change things (approve.go)
//   - token and time budgets, not just a step count (run.go)
//   - retrying a turn that was cut off at max_tokens (run.go)
//   - checking tool input against its schema (tool/schema.go)
//   - a trace of every step (events.go)
//   - any model other than Claude (llm/)
package learn

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
)

// MaxSteps stops a model that keeps calling tools forever.
const MaxSteps = 10

// tools is what the model is told it can call.
var tools = []anthropic.ToolUnionParam{
	{OfTool: &anthropic.ToolParam{
		Name:        "add",
		Description: anthropic.String("Add two numbers."),
		InputSchema: anthropic.ToolInputSchemaParam{
			Properties: map[string]any{
				"a": map[string]any{"type": "number"},
				"b": map[string]any{"type": "number"},
			},
			Required: []string{"a", "b"},
		},
	}},
	{OfTool: &anthropic.ToolParam{
		Name:        "now",
		Description: anthropic.String("The current date and time."),
		InputSchema: anthropic.ToolInputSchemaParam{Properties: map[string]any{}},
	}},
}

// runTool is the other half of the tool list: the code behind each name.
func runTool(name string, input json.RawMessage) (string, error) {
	switch name {
	case "add":
		var in struct{ A, B float64 }
		if err := json.Unmarshal(input, &in); err != nil {
			return "", err
		}
		return fmt.Sprint(in.A + in.B), nil
	case "now":
		return time.Now().Format(time.RFC1123), nil
	}
	return "", fmt.Errorf("no tool called %q", name)
}

// Run gives the model a task and loops until it answers.
func Run(ctx context.Context, client anthropic.Client, model, task string) (string, error) {
	messages := []anthropic.MessageParam{
		anthropic.NewUserMessage(anthropic.NewTextBlock(task)),
	}

	for step := 1; step <= MaxSteps; step++ {
		// 1. Ask the model. It sees the whole conversation every time: the
		//    API keeps no state between calls.
		resp, err := client.Messages.New(ctx, anthropic.MessageNewParams{
			Model:     anthropic.Model(model),
			MaxTokens: 16000,
			Messages:  messages,
			Tools:     tools,
		})
		if err != nil {
			return "", err
		}

		// Its turn becomes part of the conversation, tool calls included.
		messages = append(messages, resp.ToParam())

		// 2. No tool calls means this is the answer.
		switch resp.StopReason {
		case anthropic.StopReasonToolUse:
		case anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence:
			return text(resp), nil
		default:
			// max_tokens or refusal: a tool call in this turn may be cut
			// off halfway, so it is not safe to run.
			return text(resp), fmt.Errorf("model stopped with %s", resp.StopReason)
		}

		// 3. Run every tool it asked for. A failing tool is not fatal: the
		//    error goes back to the model, which can try something else.
		var results []anthropic.ContentBlockParamUnion
		for _, block := range resp.Content {
			if block.Type != "tool_use" {
				continue
			}
			out, err := runTool(block.Name, block.Input)
			if err != nil {
				out = err.Error()
			}
			results = append(results, anthropic.NewToolResultBlock(block.ID, out, err != nil))
		}

		// All results go back in one user message, matched to the calls
		// by tool_use_id.
		messages = append(messages, anthropic.NewUserMessage(results...))
	}
	return "", fmt.Errorf("no answer after %d steps", MaxSteps)
}

func text(resp *anthropic.Message) string {
	var b strings.Builder
	for _, block := range resp.Content {
		if block.Type == "text" {
			b.WriteString(block.Text)
		}
	}
	return b.String()
}
