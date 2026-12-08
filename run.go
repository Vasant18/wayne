package wayne

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Vasant18/wayne/llm"
)

// RunOption changes one run.
type RunOption func(*runOptions)

type runOptions struct {
	journal  Journal
	observer Observer
	child    *childLink // set when this run is a sub-agent
}

// WithJournal records the run in j, so Resume can continue it after a
// crash or a cancel.
func WithJournal(j Journal) RunOption { return func(o *runOptions) { o.journal = j } }

// WithObserver sends this run's events to obs as well as to the engine's
// Observer.
func WithObserver(obs Observer) RunOption { return func(o *runOptions) { o.observer = obs } }

// Run starts a new conversation with task as the first user message.
func (e *Engine) Run(ctx context.Context, task string, opts ...RunOption) (*Result, error) {
	return e.RunMessages(ctx, []llm.Message{llm.UserText(task)}, opts...)
}

// RunMessages starts a run from an existing conversation. history must end
// with a user message: a new task, or the tool results of an earlier run.
func (e *Engine) RunMessages(ctx context.Context, history []llm.Message, opts ...RunOption) (*Result, error) {
	if len(history) == 0 || history[len(history)-1].Role != llm.RoleUser {
		return nil, errors.New("wayne: history must end with a user message")
	}
	r := e.newRun(opts)
	r.runID, r.task = newRunID(), history[0].Text()
	r.res.Transcript = append([]llm.Message(nil), history...)
	if err := r.record(Record{Type: RecordStart, RunID: r.runID, Task: r.task, Messages: history}); err != nil {
		return nil, err
	}
	return r.drive(ctx, nil)
}

// Resume continues the run recorded in j from its last durable step. A run
// that already ended is returned as it ended, without calling the model.
// Steps and tokens count across the whole run; Budget.MaxDuration applies
// to this call only.
func (e *Engine) Resume(ctx context.Context, j Journal) (*Result, error) {
	recs, err := j.Records()
	if err != nil {
		return nil, fmt.Errorf("wayne: read journal: %w", err)
	}
	s, err := replay(recs)
	if err != nil {
		return nil, err
	}
	r := e.newRun([]RunOption{WithJournal(j)})
	r.runID, r.task = s.runID, s.task
	r.res.Transcript = s.transcript
	r.res.Steps, r.res.ToolCalls, r.res.Compactions, r.res.Usage = s.steps, s.toolCalls, s.compactions, s.usage
	r.contextTokens, r.compactOff = s.contextTokens, s.compactOff
	if s.maxTokens > 0 {
		r.maxTokens = s.maxTokens
	}
	if s.end != nil {
		r.res.RunID = r.runID
		r.res.Status, r.res.Output, r.res.RefusalCategory = s.end.Status, s.end.Output, s.end.RefusalCategory
		return r.res, nil
	}
	return r.drive(ctx, s)
}

func (e *Engine) newRun(opts []RunOption) *run {
	var o runOptions
	for _, opt := range opts {
		opt(&o)
	}
	r := &run{
		Engine:    e,
		em:        &emitter{obs: Observers(e.cfg.Observer, o.observer)},
		journal:   o.journal,
		maxTokens: e.cfg.MaxTokens,
		start:     time.Now(),
		res:       &Result{},
	}
	if c := o.child; c != nil {
		r.agent, r.depth, r.inherited, r.tokenCap = c.path, c.depth, c.approver, c.tokenCap
		r.em = &emitter{obs: Observers(e.cfg.Observer, o.observer, c.forward), agent: c.path}
	}
	return r
}

var errTimeBudget = errors.New("wayne: run time budget reached")

// run is the state of one Run or Resume call.
type run struct {
	*Engine
	em        *emitter
	journal   Journal
	jmu       sync.Mutex // tool calls journal from several goroutines
	jerr      error      // first failed append; the run stops on it
	runID     string
	task      string // the first user message, restated after a compaction
	maxTokens int
	start     time.Time
	res       *Result
	// contextTokens is the size of the latest turn's context, as the
	// provider counted it.
	contextTokens int
	compactOff    bool

	// Set when this run is a sub-agent: its path in Event.Agent, how deep
	// it is, the parent's approver, and the tokens the parent has left.
	agent     string
	depth     int
	inherited Approver
	tokenCap  int
	umu       sync.Mutex // res.Usage: sub-agent calls add to it in parallel
}

func (r *run) drive(ctx context.Context, resumed *replayed) (*Result, error) {
	r.res.RunID = r.runID
	if d := r.cfg.Budget.MaxDuration; d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, d, errTimeBudget)
		defer cancel()
	}
	r.em.emit(Event{Type: EventRunStart, RunID: r.runID, Step: r.res.Steps, Text: r.task, Resumed: resumed != nil})

	err := r.recover(ctx, resumed)
	if err == nil && r.res.Status == "" {
		err = r.loop(ctx)
	}
	r.res.Duration = time.Since(r.start)

	// Canceled, failed and time-limited runs get no end record: they did
	// not finish, and Resume can pick them up later.
	if ended(r.res.Status) {
		rec := Record{Type: RecordEnd, Status: r.res.Status, Output: r.res.Output, RefusalCategory: r.res.RefusalCategory}
		if jerr := r.record(rec); jerr != nil && err == nil {
			// Not durably finished: report it as failed, and a resume will
			// find the final answer and close the run properly.
			err = r.stop(StatusFailed, jerr)
		}
	}
	end := Event{Type: EventRunEnd, RunID: r.runID, Step: r.res.Steps, Status: r.res.Status, Usage: &r.res.Usage,
		DurationMS: r.res.Duration.Milliseconds()}
	if err != nil {
		end.Error = err.Error()
	}
	r.em.emit(end)
	return r.res, err
}

func ended(s Status) bool {
	switch s {
	case StatusDone, StatusRefused, StatusTruncated, StatusContextFull, StatusStepBudget, StatusTokenBudget:
		return true
	}
	return false
}

// recover finishes whatever the journal shows in flight when the run
// stopped: a tool round without its results, or a final answer without its
// end record.
func (r *run) recover(ctx context.Context, s *replayed) error {
	if s == nil {
		return nil
	}
	if calls := s.pendingCalls(); len(calls) > 0 {
		results := r.recoverTools(ctx, calls, s)
		if err := r.appendResults(results); err != nil {
			return err
		}
		if ctx.Err() != nil {
			return r.stopForContext(ctx)
		}
		return nil
	}
	last := r.res.Transcript[len(r.res.Transcript)-1]
	if last.Role == llm.RoleAssistant && s.lastStop != llm.StopPauseTurn {
		r.res.Output = last.Text()
		return r.stop(StatusDone, nil)
	}
	return nil
}

// loop is the agent loop: model turn, tools, model turn, tools... It
// returns an error only for StatusFailed and the stops caused by ctx.
func (r *run) loop(ctx context.Context) error {
	budget := r.cfg.Budget
	for {
		if r.res.Steps >= budget.MaxSteps {
			return r.stop(StatusStepBudget, nil)
		}
		if limit := r.tokenLimit(); limit > 0 && r.usage().Total() >= limit {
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
				if err := r.recordTurn(resp, false); err != nil {
					return r.stop(StatusFailed, err)
				}
				r.em.emit(Event{Type: EventRetryTurn, Step: r.res.Steps, MaxTokens: r.maxTokens})
				continue
			}
			r.res.Output = resp.Message.Text()
			return r.stop(StatusTruncated, r.recordTurn(resp, false))

		case llm.StopRefusal:
			// A refusal can stop mid-tool_use, so its tools never run.
			r.res.Output = resp.Message.Text()
			r.res.RefusalCategory = resp.RefusalCategory
			return r.stop(StatusRefused, r.recordTurn(resp, false))

		case llm.StopContextWindow:
			return r.stop(StatusContextFull, r.recordTurn(resp, false))

		case llm.StopPauseTurn:
			// The provider paused its own server-side loop. Sending the
			// paused turn back as-is tells it to carry on.
			r.appendMessage(resp.Message)
			if err := r.recordTurn(resp, true); err != nil {
				return r.stop(StatusFailed, err)
			}
			continue
		}

		// The turn is journaled before any of its tools run. Otherwise a
		// crash mid-tool would leave a side effect the journal knows
		// nothing about, and the resumed model might ask for it again.
		r.appendMessage(resp.Message)
		if err := r.recordTurn(resp, true); err != nil {
			return r.stop(StatusFailed, err)
		}
		r.res.Output = resp.Message.Text()
		calls := resp.Message.ToolCalls()
		if len(calls) == 0 {
			return r.stop(StatusDone, nil)
		}

		// Always append the results, even after a cancel, so every
		// tool_use in the transcript has its tool_result.
		if err := r.appendResults(r.runTools(ctx, calls)); err != nil {
			return err
		}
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

func (r *run) appendResults(results []llm.Block) error {
	msg := llm.Message{Role: llm.RoleUser, Blocks: results}
	r.appendMessage(msg)
	r.res.ToolCalls += len(results)
	if err := r.firstJournalError(); err != nil {
		return r.stop(StatusFailed, err)
	}
	if err := r.record(Record{Type: RecordResults, Message: &msg}); err != nil {
		return r.stop(StatusFailed, err)
	}
	return nil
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
	r.addUsage(resp.Usage)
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

// tokenLimit is the run's token budget: its own, or what its parent had
// left when it started, whichever is smaller. Zero is no limit.
func (r *run) tokenLimit() int {
	limit := r.cfg.Budget.MaxTokens
	if r.tokenCap > 0 && (limit == 0 || r.tokenCap < limit) {
		limit = r.tokenCap
	}
	return limit
}

func (r *run) usage() llm.Usage {
	r.umu.Lock()
	defer r.umu.Unlock()
	return r.res.Usage
}

func (r *run) addUsage(u llm.Usage) {
	r.umu.Lock()
	defer r.umu.Unlock()
	r.res.Usage = r.res.Usage.Add(u)
}

func (r *run) approver() Approver {
	if r.cfg.Approver != nil {
		return r.cfg.Approver
	}
	return r.inherited
}

func (r *run) appendMessage(m llm.Message) {
	if m.Role == "" {
		m.Role = llm.RoleAssistant
	}
	r.res.Transcript = append(r.res.Transcript, m)
}

// recordTurn journals a finished model call. appended says whether its
// message joined the transcript.
func (r *run) recordTurn(resp llm.Response, appended bool) error {
	rec := Record{Type: RecordTurn, Usage: &resp.Usage, StopReason: resp.StopReason, NextMaxTokens: r.maxTokens}
	if appended {
		msg := resp.Message
		if msg.Role == "" {
			msg.Role = llm.RoleAssistant
		}
		rec.Message = &msg
	}
	return r.record(rec)
}

// record appends to the journal, if there is one. It is safe to call from
// parallel tool calls.
func (r *run) record(rec Record) error {
	if r.journal == nil {
		return nil
	}
	rec.Time = time.Now()
	r.jmu.Lock()
	defer r.jmu.Unlock()
	if r.jerr != nil {
		return r.jerr
	}
	if err := r.journal.Append(rec); err != nil {
		r.jerr = fmt.Errorf("wayne: journal: %w", err)
		return r.jerr
	}
	return nil
}

func (r *run) firstJournalError() error {
	r.jmu.Lock()
	defer r.jmu.Unlock()
	return r.jerr
}

func (r *run) stop(s Status, err error) error {
	r.res.Status = s
	if err != nil {
		r.res.Status = StatusFailed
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
