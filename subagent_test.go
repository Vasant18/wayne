package wayne

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
)

var shout = tool.New("shout", "upper-case a word", func(_ context.Context, in struct {
	Word string `json:"word"`
}) (string, error) {
	return strings.ToUpper(in.Word), nil
}, tool.ReadOnly())

var launch = tool.New("launch", "has a side effect", func(context.Context, none) (string, error) {
	return "launched", nil
}, tool.NeedsApproval())

func delegate(id, agent, task string) scripted.Turn {
	return scripted.Call(scripted.Use(id, agent, map[string]string{"task": task}))
}

// answerWithResult ends the parent's run, saving the tool result it saw.
func answerWithResult(seen *llm.Block) scripted.Turn {
	return func(req llm.Request) (llm.Response, error) {
		*seen = lastResults(req)[0]
		return scripted.Reply(llm.StopEndTurn, llm.Text("done")), nil
	}
}

func TestSubAgentAnswers(t *testing.T) {
	var childTask string
	child := engine(t, Config{Tools: registry(t, shout), Model: scripted.New(
		func(req llm.Request) (llm.Response, error) {
			childTask = req.Messages[0].Text()
			if len(req.Messages) != 1 {
				t.Errorf("the child saw %d messages; it should start from the task alone", len(req.Messages))
			}
			return scripted.Reply(llm.StopToolUse, scripted.Use("c1", "shout", map[string]string{"word": "hi"})), nil
		},
		scripted.Say("HI"),
	)})
	var seen llm.Block
	parent := engine(t, Config{
		Tools: registry(t, SubAgent("helper", "shouts words", child)),
		Model: scripted.New(delegate("p1", "helper", "shout hi"), answerWithResult(&seen)),
	})
	res, err := parent.Run(context.Background(), "please shout hi")
	if err != nil {
		t.Fatal(err)
	}
	if seen.Text != "HI" || seen.IsError || childTask != "shout hi" {
		t.Errorf("parent saw %+v, child got task %q", seen, childTask)
	}
	// Two parent turns and two child turns, 110 tokens each.
	if res.Usage.Total() != 440 || res.Steps != 2 {
		t.Errorf("usage %d, steps %d", res.Usage.Total(), res.Steps)
	}
}

func TestSubAgentTokensCountAgainstTheParent(t *testing.T) {
	// The child would loop on tool calls forever; the parent's budget is
	// 400 tokens and its own first turn used 110, so the child gets 290:
	// three turns of 110 cross it.
	loop := func(req llm.Request) (llm.Response, error) {
		return scripted.Reply(llm.StopToolUse, scripted.Use("c", "shout", map[string]string{"word": "x"})), nil
	}
	child := engine(t, Config{Tools: registry(t, shout), Model: scripted.New(loop, loop, loop, loop, loop, loop)})
	parent := engine(t, Config{
		Tools:  registry(t, SubAgent("helper", "loops", child)),
		Model:  scripted.New(delegate("p1", "helper", "loop")),
		Budget: Budget{MaxTokens: 400},
	})
	res, _ := parent.Run(context.Background(), "go")
	// The parent stops on its own budget before another model call; the
	// child's failure is the last tool result in its transcript.
	got := res.Transcript[len(res.Transcript)-1].Blocks[0]
	if !got.IsError || !strings.Contains(got.Text, "token_budget after 3 steps") {
		t.Errorf("tool result %+v", got)
	}
	if res.Status != StatusTokenBudget || res.Usage.Total() != 110+330 {
		t.Errorf("status %s, usage %d", res.Status, res.Usage.Total())
	}
}

func TestSubAgentUsesTheParentsApprover(t *testing.T) {
	child := engine(t, Config{Tools: registry(t, launch), Model: scripted.New(
		scripted.Call(scripted.Use("c1", "launch", none{})),
		scripted.Say("launched it"),
	)})
	var asked []Call
	approver := ApproverFunc(func(_ context.Context, c Call) Decision {
		asked = append(asked, c)
		return Decision{Allow: true}
	})
	var seen llm.Block
	parent := engine(t, Config{
		Tools:    registry(t, SubAgent("ops", "does things", child)),
		Model:    scripted.New(delegate("p1", "ops", "launch"), answerWithResult(&seen)),
		Approver: approver,
	})
	if _, err := parent.Run(context.Background(), "launch it"); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || asked[0].Agent != "ops" || asked[0].Tool != "launch" || seen.Text != "launched it" {
		t.Errorf("asked %+v, parent saw %+v", asked, seen)
	}
}

func TestSubAgentEventsReachTheParent(t *testing.T) {
	inner := engine(t, Config{Model: scripted.New(scripted.Say("deep answer"))})
	middle := engine(t, Config{
		Tools: registry(t, SubAgent("fetcher", "fetches", inner)),
		Model: scripted.New(delegate("m1", "fetcher", "fetch"), scripted.Say("middle answer")),
	})
	var mu sync.Mutex
	agents := map[string]int{}
	var seen llm.Block
	parent := engine(t, Config{
		Tools: registry(t, SubAgent("researcher", "researches", middle)),
		Model: scripted.New(delegate("p1", "researcher", "research"), answerWithResult(&seen)),
		Observer: func(e Event) {
			mu.Lock()
			defer mu.Unlock()
			if e.Type == EventRunEnd {
				agents[e.Agent]++
			}
		},
	})
	if _, err := parent.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if agents[""] != 1 || agents["researcher"] != 1 || agents["researcher/fetcher"] != 1 || seen.Text != "middle answer" {
		t.Errorf("run_end per agent %v, parent saw %q", agents, seen.Text)
	}
}

func TestSubAgentsCannotNestForever(t *testing.T) {
	// An agent that can call itself.
	var self *Engine
	reg := registry(t)
	// Each level delegates to itself, then passes back what it was told.
	turn := func(req llm.Request) (llm.Response, error) {
		if res := lastResults(req); res[0].Kind == llm.KindToolResult {
			return scripted.Reply(llm.StopEndTurn, llm.Text(res[0].Text)), nil
		}
		return scripted.Reply(llm.StopToolUse, scripted.Use("x", "self", map[string]string{"task": "again"})), nil
	}
	turns := make([]scripted.Turn, 20)
	for i := range turns {
		turns[i] = turn
	}
	self = engine(t, Config{Tools: reg, Model: scripted.New(turns...)})
	if err := reg.Register(SubAgent("self", "recurses", self)); err != nil {
		t.Fatal(err)
	}
	if reg.Len() == 1 {
		if t2, _ := reg.Get("self"); t2.Info().ReadOnly {
			t.Error("an agent that reaches itself must not be read-only")
		}
	}
	res, err := self.Run(context.Background(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Output, "would nest 4 deep; the limit is 3") {
		t.Errorf("output %q", res.Output)
	}
}

func TestReadOnlyChildrenRunInParallel(t *testing.T) {
	slow := tool.New("slow", "waits", func(ctx context.Context, _ none) (string, error) {
		time.Sleep(200 * time.Millisecond)
		return "ok", nil
	}, tool.ReadOnly())
	mk := func() *Engine {
		return engine(t, Config{Tools: registry(t, slow), Model: scripted.New(
			scripted.Call(scripted.Use("c", "slow", none{})), scripted.Say("ok"))})
	}
	a, b := SubAgent("a", "reads", mk()), SubAgent("b", "reads", mk())
	if !a.Info().ReadOnly {
		t.Fatal("a child with only read-only tools should be read-only")
	}
	if SubAgent("w", "writes", engine(t, Config{Tools: registry(t, launch), Model: scripted.New()})).Info().ReadOnly {
		t.Error("a child with a side-effect tool must not be read-only")
	}
	// Decided when asked, not when built: a tool added later counts.
	reg := registry(t, shout)
	late := SubAgent("late", "reads, then writes", engine(t, Config{Tools: reg, Model: scripted.New()}))
	if !late.Info().ReadOnly {
		t.Error("read-only tools only: should be read-only")
	}
	reg.Register(launch)
	if late.Info().ReadOnly {
		t.Error("still read-only after a side-effect tool was added")
	}
	asks := tool.New("asks", "read-only but asks", func(context.Context, none) (string, error) { return "", nil }, tool.ReadOnly(), tool.NeedsApproval())
	if SubAgent("q", "asks", engine(t, Config{Tools: registry(t, asks), Model: scripted.New()})).Info().ReadOnly {
		t.Error("a child whose tool needs approval must not run in parallel")
	}
	parent := engine(t, Config{Tools: registry(t, a, b), Model: scripted.New(
		scripted.Call(scripted.Use("p1", "a", map[string]string{"task": "x"}), scripted.Use("p2", "b", map[string]string{"task": "y"})),
		scripted.Say("both done"),
	)})
	start := time.Now()
	if _, err := parent.Run(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 350*time.Millisecond {
		t.Errorf("took %s; the two children should overlap", d)
	}
}

func TestSubAgentTokensAreJournaled(t *testing.T) {
	child := engine(t, Config{Model: scripted.New(scripted.Say("child answer"))})
	j := NewMemoryJournal()
	parent := engine(t, Config{
		Tools: registry(t, SubAgent("helper", "answers", child)),
		Model: scripted.New(delegate("p1", "helper", "answer"), scripted.Fail(llmDown)),
	})
	res, _ := parent.Run(context.Background(), "go", WithJournal(j))
	if res.Usage.Total() != 220 {
		t.Fatalf("usage %d", res.Usage.Total())
	}
	resumed := engine(t, Config{Tools: registry(t, SubAgent("helper", "answers", child)), Model: scripted.New(scripted.Say("done"))})
	res, err := resumed.Resume(context.Background(), j)
	if err != nil {
		t.Fatal(err)
	}
	// 110 + 110 before the failure, plus the resumed turn's 110.
	if res.Usage.Total() != 330 {
		t.Errorf("usage after resume %d, want 330", res.Usage.Total())
	}
}

var llmDown = &llm.Error{Kind: llm.ErrBadRequest, Message: "down"}

func TestEmptyTaskIsRefused(t *testing.T) {
	child := engine(t, Config{Model: scripted.New()})
	if _, err := SubAgent("h", "x", child).Run(context.Background(), []byte(`{"task":"  "}`)); err == nil {
		t.Error("an empty task was accepted")
	}
}
