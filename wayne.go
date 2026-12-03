// Package wayne is the WAYNE Engine: it runs an agent loop.
//
// A run alternates two things until the model is done or a limit is hit:
// ask the model for its next turn, then execute the tools it asked for and
// hand the results back. Everything else in this package is about doing
// that safely: budgets so a run cannot spin forever, timeouts and panic
// recovery so one bad tool cannot take the run down, approvals for tools
// with side effects, and events so you can see what happened.
package wayne

import (
	"errors"
	"time"

	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/tool"
)

// Config sets up an Engine. Only Model is required.
type Config struct {
	Model  llm.Model
	Tools  *tool.Registry
	System string

	// MaxTokens caps one model turn. When a turn is cut off, the engine
	// retries it with double the cap, up to MaxTokensCeiling.
	MaxTokens        int
	MaxTokensCeiling int

	Budget Budget

	// Stream asks the model for each turn as it is generated and passes the
	// fragments to the Observer as EventDelta. It needs a Model that
	// implements llm.Streamer; others are called normally.
	Stream bool

	// CompactAt starts a fresh context window once a turn's context passes
	// this many tokens: the model summarizes the run so far and the next
	// turn starts from that summary alone. Zero never compacts.
	CompactAt int
	// CompactPrompt replaces DefaultCompactPrompt.
	CompactPrompt string

	// ToolTimeout applies to tools that do not set their own.
	ToolTimeout time.Duration
	// MaxParallel bounds how many read-only tool calls run at once.
	MaxParallel int
	// MaxToolOutput truncates a tool result to this many bytes, so one huge
	// file read cannot fill the context window.
	MaxToolOutput int

	// Approver decides on tools marked NeedsApproval. Nil denies them all.
	Approver Approver
	// Observer receives every event. The engine calls it from one goroutine
	// at a time, so it does not need its own locking.
	Observer Observer
}

// Budget is the hard limits of one run. Zero means no limit, except
// MaxSteps, which defaults to 25: an agent with no step limit is a bug
// waiting to happen.
type Budget struct {
	MaxSteps    int           // model calls
	MaxTokens   int           // tokens across all model calls, cached included
	MaxDuration time.Duration // wall clock for the whole run
}

const (
	defaultMaxTokens     = 16000
	defaultCeiling       = 64000
	defaultMaxSteps      = 25
	defaultToolTimeout   = 2 * time.Minute
	defaultMaxParallel   = 8
	defaultMaxToolOutput = 32 << 10
)

// Engine runs agent loops. It holds no per-run state, so one Engine can
// serve many runs at the same time.
type Engine struct {
	cfg Config
}

// New checks cfg and fills in defaults.
func New(cfg Config) (*Engine, error) {
	if cfg.Model == nil {
		return nil, errors.New("wayne: Config.Model is required")
	}
	if cfg.Tools == nil {
		cfg.Tools, _ = tool.NewRegistry()
	}
	setDefault(&cfg.MaxTokens, defaultMaxTokens)
	setDefault(&cfg.MaxTokensCeiling, max(defaultCeiling, cfg.MaxTokens))
	setDefault(&cfg.Budget.MaxSteps, defaultMaxSteps)
	setDefault(&cfg.ToolTimeout, defaultToolTimeout)
	setDefault(&cfg.MaxParallel, defaultMaxParallel)
	setDefault(&cfg.MaxToolOutput, defaultMaxToolOutput)
	if cfg.MaxTokensCeiling < cfg.MaxTokens {
		return nil, errors.New("wayne: MaxTokensCeiling is below MaxTokens")
	}
	return &Engine{cfg: cfg}, nil
}

func setDefault[T int | time.Duration](v *T, def T) {
	if *v <= 0 {
		*v = def
	}
}

// Status is how a run ended.
type Status string

const (
	StatusDone        Status = "done"         // the model gave a final answer
	StatusStepBudget  Status = "step_budget"  // Budget.MaxSteps reached
	StatusTokenBudget Status = "token_budget" // Budget.MaxTokens reached
	StatusTimeBudget  Status = "time_budget"  // Budget.MaxDuration reached
	StatusRefused     Status = "refused"      // the model declined the request
	StatusTruncated   Status = "truncated"    // a turn hit MaxTokensCeiling
	StatusContextFull Status = "context_full" // the transcript outgrew the context window
	StatusCanceled    Status = "canceled"     // the caller's context ended
	StatusFailed      Status = "failed"       // the model call failed for good
)

// Result is what a run produced. Run always returns one, even on error, so
// the caller can inspect or resume the transcript.
type Result struct {
	// RunID names the run in its journal and in tool idempotency keys.
	RunID  string
	Status Status
	// Output is the text of the model's last turn.
	Output string
	// Transcript is every message of the run, valid to send to a model
	// again: each tool_use has its tool_result.
	Transcript []llm.Message
	Steps      int
	ToolCalls  int
	// Compactions counts how many times the context was summarized.
	Compactions int
	Usage       llm.Usage
	Duration    time.Duration
	// RefusalCategory is set when Status is StatusRefused.
	RefusalCategory string
}
