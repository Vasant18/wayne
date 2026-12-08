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

	sink := &usageSink{}
	out, err := r.execute(withParent(ctx, &parentLink{run: r, sink: sink}), step, c)
	if err != nil {
		out = err.Error()
	} else if out == "" {
		out = "(no output)"
	}
	out = truncate(out, r.cfg.MaxToolOutput)

	res := llm.ToolResult(c.ToolUseID, out, err != nil)
	rec := Record{Type: RecordCallFinished, ToolUseID: c.ToolUseID, Tool: c.ToolName, Result: &res}
	// Tokens a sub-agent spent belong to this run, and to its journal.
	if u := sink.get(); u != (llm.Usage{}) {
		r.addUsage(u)
		rec.Usage = &u
	}
	// A failed append is caught when the round's results are appended.
	_ = r.record(rec)
	r.em.emit(Event{Type: EventToolEnd, Step: step, ToolUseID: c.ToolUseID, Tool: c.ToolName,
		Output: out, IsError: err != nil, DurationMS: time.Since(start).Milliseconds()})
	return res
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
	// From here the call may take effect, so the journal must know first.
	if err := r.record(Record{Type: RecordCallStarted, ToolUseID: c.ToolUseID, Tool: c.ToolName}); err != nil {
		return "", fmt.Errorf("not run: %w", err)
	}
	return runWithTimeout(tool.WithCallKey(ctx, r.runID+"/"+c.ToolUseID), t, c, timeout)
}

const interruptedResult = "interrupted: this call started before the run stopped, and it is not known whether it took effect. Check the current state before you try it again."

// recoverTools finishes a tool round that a crash or cancel cut short:
//
//   - a call with a journaled result is not run again; the result is reused
//   - a call that never started runs now, as normal
//   - a call that started but never finished may or may not have taken
//     effect. Read-only and idempotent tools run again, under the same
//     idempotency key. Anything else is reported to the model as
//     interrupted, because running it twice could do the thing twice.
func (r *run) recoverTools(ctx context.Context, calls []llm.Block, s *replayed) []llm.Block {
	results := make([]llm.Block, len(calls))
	var again []int
	for i, c := range calls {
		if res, ok := s.finished[c.ToolUseID]; ok {
			results[i] = res
			r.emitRecovered(c, "reused the journaled result")
			continue
		}
		if s.started[c.ToolUseID] {
			if !r.safeToRepeat(c) {
				res := llm.ToolResult(c.ToolUseID, interruptedResult, true)
				_ = r.record(Record{Type: RecordCallFinished, ToolUseID: c.ToolUseID, Tool: c.ToolName, Result: &res})
				results[i] = res
				r.emitRecovered(c, "interrupted; not repeated, because it has side effects and is not idempotent")
				continue
			}
			r.emitRecovered(c, "interrupted; running again, because it is read-only or idempotent")
		}
		again = append(again, i)
	}
	if len(again) > 0 {
		sub := make([]llm.Block, len(again))
		for j, i := range again {
			sub[j] = calls[i]
		}
		for j, res := range r.runTools(ctx, sub) {
			results[again[j]] = res
		}
	}
	return results
}

func (r *run) safeToRepeat(c llm.Block) bool {
	t, ok := r.cfg.Tools.Get(c.ToolName)
	if !ok {
		return true // it will fail as an unknown tool, which does nothing
	}
	info := t.Info()
	return info.ReadOnly || info.Idempotent
}

func (r *run) emitRecovered(c llm.Block, what string) {
	r.em.emit(Event{Type: EventRecovered, Step: r.res.Steps, ToolUseID: c.ToolUseID, Tool: c.ToolName, Text: what})
}

func (r *run) approve(ctx context.Context, step int, c llm.Block) Decision {
	d := Decision{Reason: "no approver is configured"}
	if a := r.approver(); a != nil {
		d = a.Approve(ctx, Call{Agent: r.agent, Step: step, ToolUseID: c.ToolUseID, Tool: c.ToolName, Input: c.Input})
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
