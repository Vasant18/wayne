package wayne

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/tool"
)

// runTools executes one turn's tool calls and returns one result per call,
// in the order the model asked.
//
// Read-only calls next to each other run in parallel. Any other call is a
// barrier: everything before it finishes first, and nothing after it starts
// until it is done. "read a.txt, write a.txt, read a.txt" therefore sees
// the file before and after the write, never a race between them.
func (r *run) runTools(ctx context.Context, calls []llm.Block) []llm.Block {
	results := make([]llm.Block, len(calls))
	var batch []int

	flush := func() {
		var wg sync.WaitGroup
		sem := make(chan struct{}, r.cfg.MaxParallel)
		for _, i := range batch {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer func() { <-sem; wg.Done() }()
				results[i] = r.runOne(ctx, calls[i])
			}()
		}
		wg.Wait()
		batch = batch[:0]
	}

	for i, c := range calls {
		if t, ok := r.cfg.Tools.Get(c.ToolName); ok && t.Info().ReadOnly {
			batch = append(batch, i)
			continue
		}
		flush()
		results[i] = r.runOne(ctx, c)
	}
	flush()
	return results
}

// runOne turns a single tool call into a tool_result. Every failure,
// including a panic, becomes an error result the model can read and react
// to. Only the caller's context can end the run from here.
func (r *run) runOne(ctx context.Context, c llm.Block) llm.Block {
	step := r.res.Steps
	r.em.emit(Event{Type: EventToolStart, Step: step, ToolUseID: c.ToolUseID, Tool: c.ToolName, Input: c.Input})
	start := time.Now()

	out, err := r.execute(ctx, step, c)
	if err != nil {
		out = err.Error()
	} else if out == "" {
		out = "(no output)"
	}
	out = truncate(out, r.cfg.MaxToolOutput)

	r.em.emit(Event{Type: EventToolEnd, Step: step, ToolUseID: c.ToolUseID, Tool: c.ToolName,
		Output: out, IsError: err != nil, DurationMS: time.Since(start).Milliseconds()})
	return llm.ToolResult(c.ToolUseID, out, err != nil)
}

func (r *run) execute(ctx context.Context, step int, c llm.Block) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("not run: %w", err)
	}
	if c.InvalidInput != "" {
		// A tolerant parser could turn this into a smaller valid object; the
		// tool would then run on input the model never meant. Send it back.
		body, _ := json.Marshal(map[string]string{"INVALID_JSON": c.InvalidInput})
		return "", errors.New(string(body))
	}
	t, ok := r.cfg.Tools.Get(c.ToolName)
	if !ok {
		return "", fmt.Errorf("unknown tool %q", c.ToolName)
	}
	info := t.Info()
	if info.NeedsApproval {
		if d := r.approve(ctx, step, c); !d.Allow {
			return "", fmt.Errorf("denied: %s", d.Reason)
		}
	}
	timeout := info.Timeout
	if timeout <= 0 {
		timeout = r.cfg.ToolTimeout
	}
	return runWithTimeout(ctx, t, c, timeout)
}

func (r *run) approve(ctx context.Context, step int, c llm.Block) Decision {
	d := Decision{Reason: "no approver is configured"}
	if r.cfg.Approver != nil {
		d = r.cfg.Approver.Approve(ctx, Call{Step: step, ToolUseID: c.ToolUseID, Tool: c.ToolName, Input: c.Input})
	}
	if !d.Allow && d.Reason == "" {
		d.Reason = "the user said no"
	}
	r.em.emit(Event{Type: EventApproval, Step: step, ToolUseID: c.ToolUseID, Tool: c.ToolName,
		Allowed: &d.Allow, Text: d.Reason})
	return d
}

var errToolTimeout = errors.New("tool timed out")

// runWithTimeout runs the tool in its own goroutine so the engine can move
// on when the deadline passes, even if the tool ignores its context. A tool
// that ignores ctx then leaks its goroutine until it returns: the engine
// cannot kill a goroutine, only stop waiting for it.
func runWithTimeout(ctx context.Context, t tool.Tool, c llm.Block, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, timeout, errToolTimeout)
	defer cancel()

	type outcome struct {
		out string
		err error
	}
	done := make(chan outcome, 1) // buffered: a late tool must not block forever
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- outcome{err: fmt.Errorf("tool panicked: %v", p)}
			}
		}()
		out, err := t.Run(ctx, c.Input)
		done <- outcome{out, err}
	}()

	select {
	case o := <-done:
		return o.out, o.err
	case <-ctx.Done():
		if errors.Is(context.Cause(ctx), errToolTimeout) {
			return "", fmt.Errorf("tool timed out after %s", timeout)
		}
		return "", fmt.Errorf("not finished: %w", ctx.Err())
	}
}

// truncate keeps the first n bytes of s, cut on a UTF-8 boundary, and says
// how much was dropped so the model knows the output is partial.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return fmt.Sprintf("%s\n[truncated: %d of %d bytes shown]", s[:cut], cut, len(s))
}
