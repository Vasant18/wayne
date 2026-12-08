package wayne

import (
	"encoding/json"
	"io"
	"sync"
	"time"

	"github.com/Vasant18/wayne/llm"
)

// EventType names one moment of a run.
type EventType string

const (
	EventRunStart EventType = "run_start"
	// EventRecovered reports what Resume did with a tool call that was in
	// flight when the run stopped: reused, re-run or reported interrupted.
	EventRecovered  EventType = "recovered"
	EventModelCall  EventType = "model_call"
	EventModelReply EventType = "model_reply"
	// EventRetryTurn means a turn was cut off at max_tokens and is being
	// asked again with a bigger cap. The cut-off turn is not kept.
	EventRetryTurn EventType = "retry_turn"
	// EventDelta is a fragment of the turn being generated (Config.Stream).
	EventDelta EventType = "delta"
	// EventCompact means the transcript was replaced by a summary.
	EventCompact   EventType = "compact"
	EventApproval  EventType = "approval"
	EventToolStart EventType = "tool_start"
	EventToolEnd   EventType = "tool_end"
	EventRunEnd    EventType = "run_end"
)

// Event is one line of a run's trace. Only the fields for its Type are set.
type Event struct {
	Type EventType `json:"type"`
	Time time.Time `json:"time"`
	Step int       `json:"step"`

	// Agent is set on the events of a sub-agent run: the SubAgent tool
	// name, or a path like "researcher/fetcher" when they nest.
	Agent   string `json:"agent,omitempty"`
	RunID   string `json:"run_id,omitempty"`
	Resumed bool   `json:"resumed,omitempty"`

	MaxTokens     int            `json:"max_tokens,omitempty"`
	DeltaKind     llm.DeltaKind  `json:"delta_kind,omitempty"`
	ContextTokens int            `json:"context_tokens,omitempty"`
	StopReason    llm.StopReason `json:"stop_reason,omitempty"`
	Usage         *llm.Usage     `json:"usage,omitempty"`
	Text          string         `json:"text,omitempty"`

	ToolUseID string          `json:"tool_use_id,omitempty"`
	Tool      string          `json:"tool,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	Output    string          `json:"output,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
	Allowed   *bool           `json:"allowed,omitempty"`

	DurationMS int64  `json:"duration_ms,omitempty"`
	Status     Status `json:"status,omitempty"`
	Error      string `json:"error,omitempty"`
}

// Observer receives events as they happen.
type Observer func(Event)

// Observers fans one event out to several observers, in order.
func Observers(obs ...Observer) Observer {
	return func(e Event) {
		for _, o := range obs {
			if o != nil {
				o(e)
			}
		}
	}
}

// JSONL writes each event as one JSON line: a trace you can grep, diff or
// load into anything. Deltas are left out, since model_reply carries the
// full text. Write errors are dropped so tracing can never break a run.
func JSONL(w io.Writer) Observer {
	enc := json.NewEncoder(w)
	return func(e Event) {
		if e.Type != EventDelta {
			_ = enc.Encode(e)
		}
	}
}

// emitter serializes events, because parallel tool calls produce them from
// several goroutines at once.
type emitter struct {
	mu    sync.Mutex
	obs   Observer
	agent string
}

func (em *emitter) emit(e Event) {
	if em.obs == nil {
		return
	}
	if e.Agent == "" {
		e.Agent = em.agent
	}
	e.Time = time.Now()
	em.mu.Lock()
	defer em.mu.Unlock()
	em.obs(e)
}
