package wayne

import (
	"crypto/rand"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Vasant18/wayne/llm"
)

// Journal is a write-ahead log of one run. The engine appends a Record
// before each change takes effect, so replaying the records rebuilds the run
// exactly as far as it got, and Engine.Resume can carry on from there.
//
// Append must be durable when it returns: a record that was acknowledged
// and then lost would let the engine repeat a side effect after a crash.
type Journal interface {
	Append(Record) error
	Records() ([]Record, error)
}

// RecordType names one entry of a journal.
type RecordType string

const (
	// RecordStart opens a run: its ID, task and starting history.
	RecordStart RecordType = "start"
	// RecordTurn is one finished model call. Message is set when the turn
	// joined the transcript, which a cut-off or refused turn does not.
	RecordTurn RecordType = "turn"
	// RecordCallStarted is written just before a tool runs. Without a
	// matching RecordCallFinished, nobody knows whether it took effect.
	RecordCallStarted RecordType = "call_started"
	// RecordCallFinished holds a tool call's result.
	RecordCallFinished RecordType = "call_finished"
	// RecordResults is a round of tool results joining the transcript.
	RecordResults RecordType = "results"
	// RecordCompact replaces the transcript with its summary.
	RecordCompact RecordType = "compact"
	// RecordEnd closes the run.
	RecordEnd RecordType = "end"
)

// Record is one journal entry. Only the fields for its Type are set.
type Record struct {
	Type RecordType `json:"type"`
	Time time.Time  `json:"time"`

	RunID    string        `json:"run_id,omitempty"`
	Task     string        `json:"task,omitempty"`
	Messages []llm.Message `json:"messages,omitempty"` // start: history, compact: new transcript

	Message       *llm.Message   `json:"message,omitempty"`
	Usage         *llm.Usage     `json:"usage,omitempty"`
	StopReason    llm.StopReason `json:"stop_reason,omitempty"`
	NextMaxTokens int            `json:"next_max_tokens,omitempty"`

	ToolUseID string     `json:"tool_use_id,omitempty"`
	Tool      string     `json:"tool,omitempty"`
	Result    *llm.Block `json:"result,omitempty"`

	CompactOff      bool   `json:"compact_off,omitempty"`
	Status          Status `json:"status,omitempty"`
	Output          string `json:"output,omitempty"`
	RefusalCategory string `json:"refusal_category,omitempty"`
}

// MemoryJournal keeps records in memory. It survives nothing; it is for
// tests and for runs that only need Resume within one process.
type MemoryJournal struct {
	mu   sync.Mutex
	recs []Record
}

// NewMemoryJournal returns a journal holding recs.
func NewMemoryJournal(recs ...Record) *MemoryJournal {
	return &MemoryJournal{recs: append([]Record(nil), recs...)}
}

func (j *MemoryJournal) Append(r Record) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.recs = append(j.recs, r)
	return nil
}

func (j *MemoryJournal) Records() ([]Record, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]Record(nil), j.recs...), nil
}

// ErrNotStarted means Resume was given a journal with no start record.
var ErrNotStarted = errors.New("wayne: journal has no start record")

// replayed is a run rebuilt from its journal.
type replayed struct {
	runID, task   string
	transcript    []llm.Message
	steps         int
	toolCalls     int
	compactions   int
	usage         llm.Usage
	maxTokens     int
	contextTokens int
	compactOff    bool
	lastStop      llm.StopReason
	// For the tool round in flight: results already finished, and calls
	// that started. Both reset when the round's results are appended.
	finished map[string]llm.Block
	started  map[string]bool
	end      *Record
}

func replay(recs []Record) (*replayed, error) {
	if len(recs) == 0 || recs[0].Type != RecordStart {
		return nil, ErrNotStarted
	}
	s := &replayed{finished: map[string]llm.Block{}, started: map[string]bool{}}
	for i, rec := range recs {
		switch rec.Type {
		case RecordStart:
			if i != 0 {
				return nil, fmt.Errorf("wayne: journal record %d: second start record", i)
			}
			s.runID, s.task = rec.RunID, rec.Task
			s.transcript = append(s.transcript, rec.Messages...)
		case RecordTurn:
			s.steps++
			s.lastStop = rec.StopReason
			if rec.Usage != nil {
				s.usage = s.usage.Add(*rec.Usage)
				u := *rec.Usage
				s.contextTokens = u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens + u.OutputTokens
			}
			if rec.NextMaxTokens > 0 {
				s.maxTokens = rec.NextMaxTokens
			}
			if rec.Message != nil {
				s.transcript = append(s.transcript, *rec.Message)
			}
		case RecordCallStarted:
			s.started[rec.ToolUseID] = true
		case RecordCallFinished:
			if rec.Result != nil {
				s.finished[rec.ToolUseID] = *rec.Result
			}
			if rec.Usage != nil {
				s.usage = s.usage.Add(*rec.Usage) // a sub-agent's tokens
			}
		case RecordResults:
			if rec.Message != nil {
				s.transcript = append(s.transcript, *rec.Message)
				s.toolCalls += len(rec.Message.Blocks)
			}
			s.finished, s.started = map[string]llm.Block{}, map[string]bool{}
		case RecordCompact:
			if rec.CompactOff {
				s.compactOff = true
				continue
			}
			s.transcript = append([]llm.Message(nil), rec.Messages...)
			s.compactions++
			s.contextTokens = 0
		case RecordEnd:
			end := rec
			s.end = &end
		default:
			return nil, fmt.Errorf("wayne: journal record %d: unknown type %q", i, rec.Type)
		}
	}
	return s, nil
}

// pendingCalls returns the tool calls of the last assistant turn when their
// results never made it into the transcript: the run stopped mid-round.
func (s *replayed) pendingCalls() []llm.Block {
	if len(s.transcript) == 0 {
		return nil
	}
	last := s.transcript[len(s.transcript)-1]
	if last.Role != llm.RoleAssistant {
		return nil
	}
	return last.ToolCalls()
}

func newRunID() string { return "run_" + rand.Text()[:16] }
