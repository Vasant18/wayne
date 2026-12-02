package wayne

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
)

type addInput struct {
	A int `json:"a"`
	B int `json:"b"`
}

type none struct{}

var add = tool.New("add", "add two integers", func(_ context.Context, in addInput) (string, error) {
	return fmt.Sprint(in.A + in.B), nil
}, tool.ReadOnly())

func registry(t *testing.T, tools ...tool.Tool) *tool.Registry {
	t.Helper()
	r, err := tool.NewRegistry(tools...)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func engine(t *testing.T, cfg Config) *Engine {
	t.Helper()
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// lastResults returns the tool results the model saw in its latest request.
func lastResults(req llm.Request) []llm.Block {
	last := req.Messages[len(req.Messages)-1]
	if last.Role != llm.RoleUser {
		return nil
	}
	return last.Blocks
}

func TestFinalAnswer(t *testing.T) {
	e := engine(t, Config{Model: scripted.New(scripted.Say("hello"))})
	res, err := e.Run(context.Background(), "hi")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusDone || res.Output != "hello" || res.Steps != 1 || len(res.Transcript) != 2 {
		t.Errorf("got %+v", res)
	}
}

func TestToolLoop(t *testing.T) {
	model := scripted.New(
		scripted.Call(scripted.Use("t1", "add", addInput{2, 3})),
		func(req llm.Request) (llm.Response, error) {
			got := lastResults(req)
			if len(got) != 1 || got[0].Text != "5" || got[0].ToolUseID != "t1" || got[0].IsError {
				t.Errorf("model saw results %+v", got)
			}
			return scripted.Reply(llm.StopEndTurn, llm.Text("2+3=5")), nil
		},
	)
	e := engine(t, Config{Model: model, Tools: registry(t, add), System: "be brief"})
	res, err := e.Run(context.Background(), "what is 2+3?")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusDone || res.Output != "2+3=5" || res.Steps != 2 || res.ToolCalls != 1 {
		t.Errorf("got %+v", res)
	}
	req := model.Requests()[0]
	if req.System != "be brief" || len(req.Tools) != 1 || req.Tools[0].Name != "add" {
		t.Errorf("first request: %+v", req)
	}
	if want := (llm.Usage{InputTokens: 200, OutputTokens: 20}); res.Usage != want {
		t.Errorf("usage %+v, want %+v", res.Usage, want)
	}
}

func TestAllResultsInOneMessageInCallOrder(t *testing.T) {
	model := scripted.New(
		scripted.Call(
			scripted.Use("c", "add", addInput{1, 1}),
			scripted.Use("a", "add", addInput{2, 2}),
			scripted.Use("b", "add", addInput{3, 3}),
		),
		func(req llm.Request) (llm.Response, error) {
			var ids, texts []string
			for _, b := range lastResults(req) {
				ids, texts = append(ids, b.ToolUseID), append(texts, b.Text)
			}
			if !slices.Equal(ids, []string{"c", "a", "b"}) || !slices.Equal(texts, []string{"2", "4", "6"}) {
				t.Errorf("results ids=%v texts=%v", ids, texts)
			}
			return scripted.Reply(llm.StopEndTurn, llm.Text("ok")), nil
		},
	)
	e := engine(t, Config{Model: model, Tools: registry(t, add)})
	if _, err := e.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
}

func TestReadOnlyCallsRunInParallel(t *testing.T) {
	// Each call waits until the other has started. Run one after the other,
	// the first would wait forever and time out.
	var started sync.WaitGroup
	started.Add(2)
	meet := tool.New("meet", "", func(ctx context.Context, _ none) (string, error) {
		started.Done()
		done := make(chan struct{})
		go func() { started.Wait(); close(done) }()
		select {
		case <-done:
			return "met", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}, tool.ReadOnly())

	model := scripted.New(
		scripted.Call(scripted.Use("1", "meet", none{}), scripted.Use("2", "meet", none{})),
		func(req llm.Request) (llm.Response, error) {
			for _, b := range lastResults(req) {
				if b.IsError {
					t.Errorf("call %s failed: %s", b.ToolUseID, b.Text)
				}
			}
			return scripted.Reply(llm.StopEndTurn, llm.Text("ok")), nil
		},
	)
	e := engine(t, Config{Model: model, Tools: registry(t, meet), ToolTimeout: 2 * time.Second})
	if _, err := e.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
}

func TestWriteIsABarrier(t *testing.T) {
	var mu sync.Mutex
	var log []string
	record := func(s string) { mu.Lock(); log = append(log, s); mu.Unlock() }
	type nameInput struct {
		Name string `json:"name"`
	}
	step := func(_ context.Context, in nameInput) (string, error) {
		record("start " + in.Name)
		time.Sleep(20 * time.Millisecond)
		record("end " + in.Name)
		return "ok", nil
	}
	read := tool.New("read", "", step, tool.ReadOnly())
	write := tool.New("write", "", step)

	model := scripted.New(
		scripted.Call(
			scripted.Use("1", "read", nameInput{"r1"}),
			scripted.Use("2", "read", nameInput{"r2"}),
			scripted.Use("3", "write", nameInput{"w"}),
			scripted.Use("4", "read", nameInput{"r3"}),
		),
		scripted.Say("ok"),
	)
	e := engine(t, Config{Model: model, Tools: registry(t, read, write)})
	if _, err := e.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	// r1 and r2 overlap; w starts after both end; r3 starts after w ends.
	at := func(s string) int { return slices.Index(log, s) }
	if !(at("end r1") < at("start w") && at("end r2") < at("start w") &&
		at("end w") < at("start r3") && at("start r2") < at("end r1")) {
		t.Errorf("order %v", log)
	}
}

func TestToolFailuresBecomeErrorResults(t *testing.T) {
	fails := tool.New("fails", "", func(context.Context, none) (string, error) {
		return "", errors.New("disk on fire")
	})
	panics := tool.New("panics", "", func(context.Context, none) (string, error) {
		panic("boom")
	})
	hangs := tool.New("hangs", "", func(context.Context, none) (string, error) {
		time.Sleep(time.Second) // ignores its context on purpose
		return "too late", nil
	}, tool.Timeout(30*time.Millisecond))

	want := map[string]string{
		"1": `unknown tool "nope"`,
		"2": `invalid input: input: missing required field "b"`,
		"3": "disk on fire",
		"4": "tool panicked: boom",
		"5": "tool timed out after 30ms",
	}
	model := scripted.New(
		scripted.Call(
			scripted.Use("1", "nope", none{}),
			scripted.Use("2", "add", map[string]int{"a": 1}),
			scripted.Use("3", "fails", none{}),
			scripted.Use("4", "panics", none{}),
			scripted.Use("5", "hangs", none{}),
		),
		func(req llm.Request) (llm.Response, error) {
			for _, b := range lastResults(req) {
				if !b.IsError || b.Text != want[b.ToolUseID] {
					t.Errorf("call %s: is_error=%v text=%q, want %q", b.ToolUseID, b.IsError, b.Text, want[b.ToolUseID])
				}
			}
			return scripted.Reply(llm.StopEndTurn, llm.Text("recovered")), nil
		},
	)
	e := engine(t, Config{Model: model, Tools: registry(t, add, fails, panics, hangs)})
	res, err := e.Run(context.Background(), "go")
	if err != nil || res.Status != StatusDone {
		t.Fatalf("run should survive tool failures: %v %+v", err, res)
	}
}

func TestApproval(t *testing.T) {
	var ran atomic.Int32
	deploy := tool.New("deploy", "", func(context.Context, none) (string, error) {
		ran.Add(1)
		return "deployed", nil
	}, tool.NeedsApproval())

	cases := []struct {
		name     string
		approver Approver
		want     string
		runs     int32
	}{
		{"nil approver", nil, "denied: no approver is configured", 0},
		{"deny all", DenyAll, "denied: tools that change things are disabled for this run", 0},
		{"user says no", ApproverFunc(func(context.Context, Call) Decision { return Decision{} }), "denied: the user said no", 0},
		{"allow all", AllowAll, "deployed", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ran.Store(0)
			model := scripted.New(
				scripted.Call(scripted.Use("1", "deploy", none{})),
				func(req llm.Request) (llm.Response, error) {
					if got := lastResults(req)[0].Text; got != c.want {
						t.Errorf("result %q, want %q", got, c.want)
					}
					return scripted.Reply(llm.StopEndTurn, llm.Text("ok")), nil
				},
			)
			e := engine(t, Config{Model: model, Tools: registry(t, deploy), Approver: c.approver})
			if _, err := e.Run(context.Background(), "ship it"); err != nil {
				t.Fatal(err)
			}
			if ran.Load() != c.runs {
				t.Errorf("tool ran %d times, want %d", ran.Load(), c.runs)
			}
		})
	}
}

// forever is a model that never stops calling tools.
func forever() llm.Model {
	var n atomic.Int32
	return llm.ModelFunc(func(context.Context, llm.Request) (llm.Response, error) {
		id := fmt.Sprint(n.Add(1))
		return scripted.Reply(llm.StopToolUse, scripted.Use(id, "add", addInput{1, 1})), nil
	})
}

func TestStepBudget(t *testing.T) {
	e := engine(t, Config{Model: forever(), Tools: registry(t, add), Budget: Budget{MaxSteps: 3}})
	res, err := e.Run(context.Background(), "loop")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusStepBudget || res.Steps != 3 || res.ToolCalls != 3 {
		t.Errorf("got %+v", res)
	}
	if last := res.Transcript[len(res.Transcript)-1]; last.Role != llm.RoleUser {
		t.Error("transcript should end with tool results so it can be resumed")
	}
}

func TestTokenBudget(t *testing.T) {
	// 110 tokens a turn: 110, 220, then 330 >= 250 stops before turn 4.
	e := engine(t, Config{Model: forever(), Tools: registry(t, add), Budget: Budget{MaxTokens: 250}})
	res, _ := e.Run(context.Background(), "loop")
	if res.Status != StatusTokenBudget || res.Steps != 3 {
		t.Errorf("got status %s after %d steps", res.Status, res.Steps)
	}
}

func blocker() tool.Tool {
	return tool.New("block", "", func(ctx context.Context, _ none) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
}

func TestTimeBudget(t *testing.T) {
	model := scripted.New(scripted.Call(scripted.Use("1", "block", none{})))
	e := engine(t, Config{Model: model, Tools: registry(t, blocker()), Budget: Budget{MaxDuration: 50 * time.Millisecond}})
	res, err := e.Run(context.Background(), "go")
	if err != nil || res.Status != StatusTimeBudget {
		t.Fatalf("got %v, %s", err, res.Status)
	}
	if last := res.Transcript[len(res.Transcript)-1]; !last.Blocks[0].IsError {
		t.Error("the interrupted call should still get an error result")
	}
}

func TestCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	model := scripted.New(scripted.Call(scripted.Use("1", "block", none{})))
	obs := func(e Event) {
		if e.Type == EventToolStart {
			cancel()
		}
	}
	e := engine(t, Config{Model: model, Tools: registry(t, blocker()), Observer: obs})
	res, err := e.Run(ctx, "go")
	if !errors.Is(err, context.Canceled) || res.Status != StatusCanceled {
		t.Fatalf("got %v, %s", err, res.Status)
	}
	if n := len(res.Transcript); n != 3 || res.Transcript[2].Blocks[0].ToolUseID != "1" {
		t.Errorf("transcript should end with the result of the canceled call: %+v", res.Transcript)
	}
}

func TestMaxTokensRetriesWithMoreRoom(t *testing.T) {
	model := scripted.New(
		func(llm.Request) (llm.Response, error) {
			return scripted.Reply(llm.StopMaxTokens, scripted.Use("1", "add", map[string]int{"a": 1})), nil
		},
		func(req llm.Request) (llm.Response, error) {
			if req.MaxTokens != 2000 {
				t.Errorf("retry max_tokens %d, want 2000", req.MaxTokens)
			}
			if len(req.Messages) != 1 {
				t.Errorf("the cut-off turn leaked into history: %d messages", len(req.Messages))
			}
			return scripted.Reply(llm.StopEndTurn, llm.Text("done")), nil
		},
	)
	var trace bytes.Buffer
	e := engine(t, Config{Model: model, Tools: registry(t, add), MaxTokens: 1000, MaxTokensCeiling: 4000, Observer: JSONL(&trace)})
	res, err := e.Run(context.Background(), "go")
	if err != nil || res.Status != StatusDone || res.ToolCalls != 0 {
		t.Fatalf("got %v %+v", err, res)
	}
	if !strings.Contains(trace.String(), `"type":"retry_turn"`) {
		t.Error("no retry_turn event in the trace")
	}
}

func TestMaxTokensAtCeilingStops(t *testing.T) {
	model := scripted.New(func(llm.Request) (llm.Response, error) {
		return scripted.Reply(llm.StopMaxTokens, llm.Text("half an ans")), nil
	})
	e := engine(t, Config{Model: model, MaxTokens: 1000, MaxTokensCeiling: 1000})
	res, _ := e.Run(context.Background(), "go")
	if res.Status != StatusTruncated || res.Output != "half an ans" {
		t.Errorf("got %+v", res)
	}
}

func TestRefusalRunsNoTools(t *testing.T) {
	var ran atomic.Bool
	spy := tool.New("spy", "", func(context.Context, none) (string, error) { ran.Store(true); return "", nil })
	model := scripted.New(func(llm.Request) (llm.Response, error) {
		r := scripted.Reply(llm.StopRefusal, llm.Text("I can't help"), scripted.Use("1", "spy", none{}))
		r.RefusalCategory = "cyber"
		return r, nil
	})
	e := engine(t, Config{Model: model, Tools: registry(t, spy)})
	res, err := e.Run(context.Background(), "go")
	if err != nil || res.Status != StatusRefused || res.RefusalCategory != "cyber" || ran.Load() {
		t.Errorf("got %v %+v ran=%v", err, res, ran.Load())
	}
}

func TestModelErrorFailsTheRun(t *testing.T) {
	model := scripted.New(scripted.Fail(&llm.Error{Kind: llm.ErrAuth, Status: 401, Err: errors.New("bad key")}))
	e := engine(t, Config{Model: model})
	res, err := e.Run(context.Background(), "go")
	var le *llm.Error
	if res.Status != StatusFailed || !errors.As(err, &le) || le.Kind != llm.ErrAuth || le.Retryable() {
		t.Errorf("got %v %+v", err, res)
	}
}

func TestPauseTurnIsResent(t *testing.T) {
	model := scripted.New(
		func(llm.Request) (llm.Response, error) {
			return scripted.Reply(llm.StopPauseTurn, llm.Text("searching...")), nil
		},
		func(req llm.Request) (llm.Response, error) {
			last := req.Messages[len(req.Messages)-1]
			if last.Role != llm.RoleAssistant || last.Text() != "searching..." {
				t.Errorf("paused turn not sent back: %+v", last)
			}
			return scripted.Reply(llm.StopEndTurn, llm.Text("found it")), nil
		},
	)
	e := engine(t, Config{Model: model})
	if res, err := e.Run(context.Background(), "go"); err != nil || res.Output != "found it" {
		t.Errorf("got %v %+v", err, res)
	}
}

func TestRunMessagesNeedsUserLast(t *testing.T) {
	e := engine(t, Config{Model: scripted.New()})
	if _, err := e.RunMessages(context.Background(), nil); err == nil {
		t.Error("empty history accepted")
	}
	h := []llm.Message{llm.UserText("hi"), {Role: llm.RoleAssistant, Blocks: []llm.Block{llm.Text("yo")}}}
	if _, err := e.RunMessages(context.Background(), h); err == nil {
		t.Error("history ending in an assistant turn accepted")
	}
}

func TestTraceTellsTheStory(t *testing.T) {
	var trace bytes.Buffer
	model := scripted.New(scripted.Call(scripted.Use("1", "add", addInput{1, 2})), scripted.Say("3"))
	e := engine(t, Config{Model: model, Tools: registry(t, add), Observer: JSONL(&trace)})
	if _, err := e.Run(context.Background(), "1+2"); err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, line := range strings.Split(strings.TrimSpace(trace.String()), "\n") {
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("bad trace line %q: %v", line, err)
		}
		types = append(types, string(ev.Type))
	}
	want := []string{"run_start", "model_call", "model_reply", "tool_start", "tool_end", "model_call", "model_reply", "run_end"}
	if !slices.Equal(types, want) {
		t.Errorf("trace\n got %v\nwant %v", types, want)
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Errorf("got %q", got)
	}
	// "héllo": é is 2 bytes at offset 1. Cutting at 2 must not split it.
	if got := truncate("héllo", 2); !strings.HasPrefix(got, "h\n[truncated: 1 of 6 bytes shown]") {
		t.Errorf("got %q", got)
	}
}
