package wayne

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Vasant18/wayne/llm"
)

// Run starts a new conversation with task as the first user message.
func (e *Engine) Run(ctx context.Context, task string) (*Result, error) {
	return e.RunMessages(ctx, []llm.Message{llm.UserText(task)})
}

// RunMessages continues a conversation. history must end with a user
// message: a new task, or the tool results of an earlier run.
func (e *Engine) RunMessages(ctx context.Context, history []llm.Message) (*Result, error) {
	if len(history) == 0 || history[len(history)-1].Role != llm.RoleUser {
		return nil, errors.New("wayne: history must end with a user message")
	}
	r := &run{
		Engine:    e,
		em:        &emitter{obs: e.cfg.Observer},
		maxTokens: e.cfg.MaxTokens,
		start:     time.Now(),
		task:      history[0].Text(),
		res:       &Result{Transcript: append([]llm.Message(nil), history...)},
	}
	if d := e.cfg.Budget.MaxDuration; d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, d, errTimeBudget)
		defer cancel()
	}
	r.em.emit(Event{Type: EventRunStart, Text: history[len(history)-1].Text()})
	err := r.loop(ctx)
	r.res.Duration = time.Since(r.start)
	end := Event{Type: EventRunEnd, Step: r.res.Steps, Status: r.res.Status, Usage: &r.res.Usage,
		DurationMS: r.res.Duration.Milliseconds()}
	if err != nil {
		end.Error = err.Error()
	}
	r.em.emit(end)
	return r.res, err
}

var errTimeBudget = errors.New("wayne: run time budget reached")

// run is the state of one Run call.
type run struct {
	*Engine
	em        *emitter
	maxTokens int
	start     time.Time
	res       *Result
	// task is the first user message, restated after a compaction.
	task string
	// contextTokens is the size of the latest turn's context, as the
	// provider counted it.
	contextTokens int
	compactOff    bool
}

// loop is the agent loop: model turn, tools, model turn, tools... It
// returns an error only for StatusFailed and the stops caused by ctx.
func (r *run) loop(ctx context.Context) error {
	budget := r.cfg.Budget
	for {
		if r.res.Steps >= budget.MaxSteps {
			return r.stop(StatusStepBudget, nil)
		}
		if budget.MaxTokens > 0 && r.res.Usage.Total() >= budget.MaxTokens {
			return r.stop(StatusTokenBudget, nil)
		}

		resp, err := r.callModel(ctx, r.request())
		if err != nil {
			if ctx.Err() != nil {
				return r.stopForContext(ctx)
			}
			return r.stop(StatusFailed, err)
		}

		switch resp.StopReason {
		case llm.StopMaxTokens:
			// The turn was cut off. A cut-off tool_use has half its input,
			// so running it would be wrong. Drop the turn and ask again
			// with more room; history stays as it was.
			if r.maxTokens < r.cfg.MaxTokensCeiling {
				r.maxTokens = min(2*r.maxTokens, r.cfg.MaxTokensCeiling)
				r.em.emit(Event{Type: EventRetryTurn, Step: r.res.Steps, MaxTokens: r.maxTokens})
				continue
			}
			r.res.Output = resp.Message.Text()
			return r.stop(StatusTruncated, nil)

		case llm.StopRefusal:
			// A refusal can stop mid-tool_use, so its tools never run.
			r.res.Output = resp.Message.Text()
			r.res.RefusalCategory = resp.RefusalCategory
			return r.stop(StatusRefused, nil)

		case llm.StopContextWindow:
			return r.stop(StatusContextFull, nil)

		case llm.StopPauseTurn:
			// The provider paused its own server-side loop. Sending the
			// paused turn back as-is tells it to carry on.
			r.appendMessage(resp.Message)
			continue
		}

		r.appendMessage(resp.Message)
		r.res.Output = resp.Message.Text()
		calls := resp.Message.ToolCalls()
		if len(calls) == 0 {
			return r.stop(StatusDone, nil)
		}

		results := r.runTools(ctx, calls)
		r.res.ToolCalls += len(calls)
		// Always append the results, even after a cancel, so every
		// tool_use in the transcript has its tool_result.
		r.appendMessage(llm.Message{Role: llm.RoleUser, Blocks: results})
		if ctx.Err() != nil {
			return r.stopForContext(ctx)
		}

		if r.shouldCompact() {
			if err := r.compact(ctx); err != nil {
				if ctx.Err() != nil {
					return r.stopForContext(ctx)
				}
				return r.stop(StatusFailed, err)
			}
		}
	}
}

// request is the next turn: the whole transcript, same system prompt and
// tools every time so the provider's prompt cache keeps matching.
func (r *run) request() llm.Request {
	return llm.Request{
		System:    r.cfg.System,
		Messages:  r.res.Transcript,
		Tools:     r.cfg.Tools.Specs(),
		MaxTokens: r.maxTokens,
	}
}

func (r *run) callModel(ctx context.Context, req llm.Request) (llm.Response, error) {
	r.res.Steps++
	step := r.res.Steps
	r.em.emit(Event{Type: EventModelCall, Step: step, MaxTokens: req.MaxTokens})
	start := time.Now()
	resp, err := r.generate(ctx, step, req)
	ev := Event{Type: EventModelReply, Step: step, DurationMS: time.Since(start).Milliseconds()}
	if err != nil {
		ev.Error = err.Error()
		r.em.emit(ev)
		return resp, err
	}
	r.res.Usage = r.res.Usage.Add(resp.Usage)
	u := resp.Usage
	r.contextTokens = u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens + u.OutputTokens
	ev.StopReason, ev.Usage, ev.Text, ev.ContextTokens = resp.StopReason, &resp.Usage, resp.Message.Text(), r.contextTokens
	r.em.emit(ev)
	return resp, nil
}

func (r *run) generate(ctx context.Context, step int, req llm.Request) (llm.Response, error) {
	if s, ok := r.cfg.Model.(llm.Streamer); ok && r.cfg.Stream {
		return s.Stream(ctx, req, func(d llm.Delta) {
			r.em.emit(Event{Type: EventDelta, Step: step, DeltaKind: d.Kind, Text: d.Text, Tool: d.ToolName})
		})
	}
	return r.cfg.Model.Generate(ctx, req)
}

func (r *run) appendMessage(m llm.Message) {
	if m.Role == "" {
		m.Role = llm.RoleAssistant
	}
	r.res.Transcript = append(r.res.Transcript, m)
}

func (r *run) stop(s Status, err error) error {
	r.res.Status = s
	if err != nil {
		return fmt.Errorf("wayne: step %d: %w", r.res.Steps, err)
	}
	return nil
}

// stopForContext tells our own time budget apart from the caller giving up.
func (r *run) stopForContext(ctx context.Context) error {
	if errors.Is(context.Cause(ctx), errTimeBudget) {
		return r.stop(StatusTimeBudget, nil)
	}
	r.res.Status = StatusCanceled
	return ctx.Err()
}
