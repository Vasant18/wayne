package wayne

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
)

var errCrash = errors.New("simulated crash")

// crashJournal keeps the first limit records and fails every append after
// that, the way a process that died after record limit would look.
type crashJournal struct {
	mu    sync.Mutex
	limit int
	recs  []Record
}

func (j *crashJournal) Append(r Record) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.recs) >= j.limit {
		return errCrash
	}
	j.recs = append(j.recs, r)
	return nil
}

func (j *crashJournal) Records() ([]Record, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]Record(nil), j.recs...), nil
}

// sideEffects counts how often each tool really ran, and with which keys.
type sideEffects struct {
	mu   sync.Mutex
	runs map[string]int
	keys map[string][]string
}

func (s *sideEffects) add(ctx context.Context, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[name]++
	s.keys[name] = append(s.keys[name], tool.CallKey(ctx))
}

func (s *sideEffects) count(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runs[name]
}

// shop has one tool of each kind: read-only, idempotent, and one with a
// side effect that must never happen twice.
func shop(t *testing.T, fx *sideEffects) *tool.Registry {
	look := tool.New("look", "", func(ctx context.Context, _ none) (string, error) {
		fx.add(ctx, "look")
		return "3 items in the cart", nil
	}, tool.ReadOnly())
	charge := tool.New("charge", "", func(ctx context.Context, _ none) (string, error) {
		fx.add(ctx, "charge")
		return "charged $42", nil
	})
	save := tool.New("save", "", func(ctx context.Context, _ none) (string, error) {
		fx.add(ctx, "save")
		return "receipt saved", nil
	}, tool.Idempotent())
	return registry(t, look, charge, save)
}

// shopper decides from the transcript alone, so it gives the same answer
// however many times a run is cut and resumed.
func shopper() llm.Model {
	return llm.ModelFunc(func(_ context.Context, req llm.Request) (llm.Response, error) {
		last := req.Messages[len(req.Messages)-1]
		if len(last.Blocks) > 0 && last.Blocks[0].Kind == llm.KindToolResult {
			return scripted.Reply(llm.StopEndTurn, llm.Text("order placed")), nil
		}
		return scripted.Reply(llm.StopToolUse,
			scripted.Use("c1", "look", none{}),
			scripted.Use("c2", "charge", none{}),
			scripted.Use("c3", "save", none{}),
		), nil
	})
}

// TestCrashAtEveryRecord stops a run after each journal record in turn,
// resumes it from what was written, and checks that it always finishes and
// never charges twice.
func TestCrashAtEveryRecord(t *testing.T) {
	ref := &MemoryJournal{}
	full := &sideEffects{runs: map[string]int{}, keys: map[string][]string{}}
	e := engine(t, Config{Model: shopper(), Tools: shop(t, full)})
	if res, err := e.Run(context.Background(), "buy the cart", WithJournal(ref)); err != nil || res.Status != StatusDone {
		t.Fatalf("reference run: %v %+v", err, res)
	}
	total := len(ref.recs)

	for n := 1; n < total; n++ {
		t.Run(fmt.Sprintf("after_%d_of_%d", n, total), func(t *testing.T) {
			fx := &sideEffects{runs: map[string]int{}, keys: map[string][]string{}}
			e := engine(t, Config{Model: shopper(), Tools: shop(t, fx)})

			cj := &crashJournal{limit: n}
			first, err := e.Run(context.Background(), "buy the cart", WithJournal(cj))
			if err == nil {
				t.Fatalf("the run should have died at record %d", n+1)
			}
			if first.Status != StatusFailed {
				t.Fatalf("status %s", first.Status)
			}
			chargedBefore := fx.count("charge")

			kept, _ := cj.Records()
			res, err := e.Resume(context.Background(), NewMemoryJournal(kept...))
			if err != nil {
				t.Fatalf("resume: %v", err)
			}
			if res.Status != StatusDone || res.Output != "order placed" {
				t.Fatalf("resumed run: %s %q", res.Status, res.Output)
			}
			if c := fx.count("charge"); c > 1 {
				t.Fatalf("charged %d times", c)
			}
			if fx.count("save") < 1 {
				t.Error("the receipt was never saved")
			}
			checkTranscript(t, res.Transcript)

			// A charge that started before the crash but never finished must
			// not run again; the model is told it was interrupted.
			if chargedBefore == 1 && fx.count("charge") == 1 && !wasCharged(res.Transcript) {
				if !strings.HasPrefix(resultFor(res.Transcript, "c2").Text, "interrupted:") {
					t.Errorf("interrupted charge got %q", resultFor(res.Transcript, "c2").Text)
				}
			}
			// Every attempt of one call uses the same idempotency key.
			for _, keys := range fx.keys {
				for _, k := range keys[1:] {
					if k != keys[0] {
						t.Errorf("keys differ between attempts: %v", keys)
					}
				}
			}
		})
	}
}

func wasCharged(transcript []llm.Message) bool {
	return resultFor(transcript, "c2").Text == "charged $42"
}

func resultFor(transcript []llm.Message, id string) llm.Block {
	for _, m := range transcript {
		for _, b := range m.Blocks {
			if b.Kind == llm.KindToolResult && b.ToolUseID == id {
				return b
			}
		}
	}
	return llm.Block{}
}

// checkTranscript asserts the transcript could be sent to the API: every
// tool_use is answered in the very next message.
func checkTranscript(t *testing.T, transcript []llm.Message) {
	t.Helper()
	for i, m := range transcript {
		calls := m.ToolCalls()
		if len(calls) == 0 {
			continue
		}
		if i+1 >= len(transcript) {
			t.Fatalf("message %d has tool calls with no results after it", i)
		}
		answered := map[string]bool{}
		for _, b := range transcript[i+1].Blocks {
			answered[b.ToolUseID] = true
		}
		for _, c := range calls {
			if !answered[c.ToolUseID] {
				t.Errorf("tool call %s was never answered", c.ToolUseID)
			}
		}
	}
}

func TestResumeOfAFinishedRunCallsNothing(t *testing.T) {
	j := &MemoryJournal{}
	fx := &sideEffects{runs: map[string]int{}, keys: map[string][]string{}}
	e := engine(t, Config{Model: shopper(), Tools: shop(t, fx)})
	first, err := e.Run(context.Background(), "buy", WithJournal(j))
	if err != nil {
		t.Fatal(err)
	}
	failing := llm.ModelFunc(func(context.Context, llm.Request) (llm.Response, error) {
		t.Error("the model was called for a finished run")
		return llm.Response{}, errors.New("no")
	})
	e2 := engine(t, Config{Model: failing, Tools: shop(t, fx)})
	res, err := e2.Resume(context.Background(), j)
	if err != nil || res.Status != StatusDone || res.Output != first.Output || res.RunID != first.RunID || res.Steps != first.Steps {
		t.Errorf("got %v %+v, want %+v", err, res, first)
	}
	if fx.count("charge") != 1 {
		t.Errorf("charged %d times", fx.count("charge"))
	}
}

func TestResumeAfterCancel(t *testing.T) {
	block := make(chan struct{})
	var once sync.Once
	slow := tool.New("slow", "", func(ctx context.Context, _ none) (string, error) {
		select {
		case <-block:
			return "finished", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}, tool.Idempotent())
	model := llm.ModelFunc(func(_ context.Context, req llm.Request) (llm.Response, error) {
		if last := req.Messages[len(req.Messages)-1]; last.Blocks[0].Kind == llm.KindToolResult {
			return scripted.Reply(llm.StopEndTurn, llm.Text(last.Blocks[0].Text)), nil
		}
		return scripted.Reply(llm.StopToolUse, scripted.Use("s1", "slow", none{})), nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	obs := func(e Event) {
		if e.Type == EventToolStart {
			once.Do(cancel)
		}
	}
	j := &MemoryJournal{}
	e := engine(t, Config{Model: model, Tools: registry(t, slow), Observer: obs})
	if res, _ := e.Run(ctx, "go", WithJournal(j)); res.Status != StatusCanceled {
		t.Fatalf("status %s", res.Status)
	}
	recs, _ := j.Records()
	if recs[len(recs)-1].Type == RecordEnd {
		t.Fatal("a canceled run must not be journaled as ended")
	}

	// The canceled call already has a result (it errored), so it is not
	// repeated; the model reads that result and carries on.
	close(block)
	e2 := engine(t, Config{Model: model, Tools: registry(t, slow)})
	res, err := e2.Resume(context.Background(), j)
	if err != nil || res.Status != StatusDone {
		t.Fatalf("got %v %+v", err, res)
	}
	checkTranscript(t, res.Transcript)
}

func TestReplayRejectsBadJournals(t *testing.T) {
	start := Record{Type: RecordStart, RunID: "r", Messages: []llm.Message{llm.UserText("x")}}
	cases := map[string][]Record{
		"empty":        nil,
		"no start":     {{Type: RecordTurn}},
		"second start": {start, start},
		"unknown type": {start, {Type: "mystery"}},
	}
	e := engine(t, Config{Model: scripted.New()})
	for name, recs := range cases {
		if _, err := e.Resume(context.Background(), NewMemoryJournal(recs...)); err == nil {
			t.Errorf("%s: journal accepted", name)
		}
	}
}

func TestReplayRestoresCountersAndCompaction(t *testing.T) {
	summary := []llm.Message{llm.UserText("task + summary")}
	recs := []Record{
		{Type: RecordStart, RunID: "run_x", Task: "task", Messages: []llm.Message{llm.UserText("task")}},
		{Type: RecordTurn, Usage: &llm.Usage{InputTokens: 100, OutputTokens: 10}, StopReason: llm.StopMaxTokens, NextMaxTokens: 32000},
		{Type: RecordTurn, Usage: &llm.Usage{InputTokens: 100, OutputTokens: 10}, StopReason: llm.StopToolUse, NextMaxTokens: 32000,
			Message: &llm.Message{Role: llm.RoleAssistant, Blocks: []llm.Block{scripted.Use("a", "add", addInput{1, 1})}}},
		{Type: RecordCallStarted, ToolUseID: "a"},
		{Type: RecordCallFinished, ToolUseID: "a", Result: &llm.Block{Kind: llm.KindToolResult, ToolUseID: "a", Text: "2"}},
		{Type: RecordResults, Message: &llm.Message{Role: llm.RoleUser, Blocks: []llm.Block{llm.ToolResult("a", "2", false)}}},
		{Type: RecordTurn, Usage: &llm.Usage{InputTokens: 500, OutputTokens: 50}, StopReason: llm.StopEndTurn},
		{Type: RecordCompact, Messages: summary},
	}
	s, err := replay(recs)
	if err != nil {
		t.Fatal(err)
	}
	if s.runID != "run_x" || s.steps != 3 || s.toolCalls != 1 || s.compactions != 1 || s.maxTokens != 32000 ||
		s.usage.Total() != 770 || len(s.transcript) != 1 || s.transcript[0].Text() != "task + summary" {
		t.Errorf("replayed %+v", s)
	}
}
