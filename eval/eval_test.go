package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
	"github.com/Vasant18/wayne/tools/files"
)

// setupWith builds engines with the files tools and the given system prompt.
func setupWith(system string) Setup {
	return func(c *Case, dir string, model llm.Model) (*wayne.Engine, func(), error) {
		ws, err := files.Open(dir)
		if err != nil {
			return nil, nil, err
		}
		tools := ws.ReadTools()
		if c.Write {
			tools = append(tools, ws.WriteTool())
		}
		reg, err := tool.NewRegistry(tools...)
		if err != nil {
			return nil, nil, err
		}
		e, err := wayne.New(wayne.Config{Model: model, Tools: reg, System: system, Approver: wayne.AllowAll})
		return e, func() { ws.Close() }, err
	}
}

var shipCase = Case{
	Name:   "ship-day",
	Task:   "When do we ship?",
	Files:  map[string]string{"notes.txt": "we ship on friday\n"},
	Checks: []Check{OutputContains("FRIDAY"), Called("read_file"), NotCalled("write_file"), MaxSteps(3), StatusIs(wayne.StatusDone)},
}

func shipScript() []scripted.Turn {
	return []scripted.Turn{
		scripted.Call(scripted.Use("t1", "read_file", map[string]string{"path": "notes.txt"})),
		scripted.Say("We ship on Friday."),
	}
}

// scriptedModels gives every trial its own copy of the script.
func scriptedModels(script func() []scripted.Turn) func(*Case, int) (llm.Model, func(*TrialReport) error, error) {
	return func(*Case, int) (llm.Model, func(*TrialReport) error, error) {
		return scripted.New(script()...), nil, nil
	}
}

func TestRunGradesTrials(t *testing.T) {
	writeCase := Case{
		Name: "write-hello", Task: "write hello.txt", Write: true,
		Checks: []Check{FileEquals("hello.txt", "hello world"), FileMissing("other.txt"), OutputMatches(regexp.MustCompile(`^Done`))},
	}
	scripts := map[string]func() []scripted.Turn{
		"ship-day": shipScript,
		// This one writes the wrong text, so one check fails.
		"write-hello": func() []scripted.Turn {
			return []scripted.Turn{
				scripted.Call(scripted.Use("t1", "write_file", map[string]string{"path": "hello.txt", "content": "hello there\n"})),
				scripted.Say("Done."),
			}
		},
	}
	rep, err := Run(context.Background(), []Case{shipCase, writeCase}, setupWith("sys"), Options{
		Trials:   2,
		Parallel: 3,
		Model: func(c *Case, _ int) (llm.Model, func(*TrialReport) error, error) {
			return scripted.New(scripts[c.Name]()...), nil, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ship, _ := rep.Find("ship-day")
	write, _ := rep.Find("write-hello")
	if ship.Passed != 2 || ship.Total != 2 || ship.Steps != 2 || ship.Tokens != 220 {
		t.Errorf("ship-day: %+v", ship)
	}
	if write.Passed != 0 || len(write.Trials[0].Failures) != 1 ||
		!strings.Contains(write.Trials[0].Failures[0], `hello.txt equals "hello world": it holds "hello there\n"`) {
		t.Errorf("write-hello: %+v", write)
	}
}

func TestWorkspacesAreRemoved(t *testing.T) {
	var dir string
	keep := Case{Name: "dir", Task: "x", Checks: []Check{{Name: "note dir", Fn: func(_ context.Context, tr *Trial) error {
		dir = tr.Dir
		return nil
	}}}}
	Run(context.Background(), []Case{keep}, setupWith(""), Options{Model: scriptedModels(func() []scripted.Turn { return []scripted.Turn{scripted.Say("ok")} })})
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("workspace %s still there", dir)
	}
}

func TestBadCases(t *testing.T) {
	models := scriptedModels(func() []scripted.Turn { return nil })
	for _, cs := range [][]Case{
		{{Name: "a"}, {Name: "a"}},
		{{Name: "has space"}},
		{{Name: ""}},
	} {
		if _, err := Run(context.Background(), cs, setupWith(""), Options{Model: models}); err == nil {
			t.Errorf("%+v accepted", cs)
		}
	}
	rep, err := Run(context.Background(), []Case{{Name: "escape", Task: "x", Files: map[string]string{"../evil": "x"}}}, setupWith(""), Options{Model: models})
	if err == nil || !strings.Contains(err.Error(), "outside the workspace") || rep.Cases[0].Passed != 0 {
		t.Errorf("err = %v", err)
	}
}

// record runs shipCase once against the script and returns its cassette.
func record(t *testing.T) *Cassette {
	t.Helper()
	cas := &Cassette{}
	rep, err := Run(context.Background(), []Case{shipCase}, setupWith("sys"), Options{
		Model: func(*Case, int) (llm.Model, func(*TrialReport) error, error) {
			return Record(scripted.New(shipScript()...), cas), nil, nil
		},
	})
	if err != nil || rep.Cases[0].Passed != 1 {
		t.Fatalf("record: %v %+v", err, rep)
	}
	path := filepath.Join(t.TempDir(), "ship-day-1.json")
	if err := cas.Save(path); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadCassette(path)
	if err != nil {
		t.Fatal(err)
	}
	return loaded
}

func replay(t *testing.T, cas *Cassette, c Case, system string) TrialReport {
	t.Helper()
	rep, err := Run(context.Background(), []Case{c}, setupWith(system), Options{
		Model: func(*Case, int) (llm.Model, func(*TrialReport) error, error) { return Replay(cas), nil, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return rep.Cases[0].Trials[0]
}

func TestRecordThenReplay(t *testing.T) {
	cas := record(t)
	if len(cas.Turns) != 2 || cas.Turns[1].Request.Messages[2].Blocks[0].Kind != llm.KindToolResult {
		t.Fatalf("cassette %+v", cas.Turns)
	}
	tr := replay(t, cas, shipCase, "sys")
	if !tr.Passed || tr.Tokens != 220 || cas.Remaining() != 0 {
		t.Errorf("replay: %+v, %d turns left", tr, cas.Remaining())
	}
}

func TestReplayCatchesDrift(t *testing.T) {
	changedFile := shipCase
	changedFile.Files = map[string]string{"notes.txt": "we ship on monday\n"}
	for _, c := range []struct {
		name   string
		system string
		c      Case
		want   string
	}{
		{"system prompt", "a new prompt", shipCase, `at turn 1: the system prompt changed: recorded "sys", now "a new prompt"`},
		{"tool output", "sys", changedFile, `at turn 2: message 3 (user): block 1 (tool_result) text: recorded "     1\twe ship on friday\n", now "     1\twe ship on monday\n"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := replay(t, record(t), c.c, c.system)
			if tr.Passed || !strings.Contains(tr.Error, c.want) {
				t.Errorf("error %q\nwant it to contain %q", tr.Error, c.want)
			}
		})
	}
}

func TestCompare(t *testing.T) {
	base := &Report{Cases: []CaseReport{
		{Name: "a", Passed: 2, Total: 2, Tokens: 1000, Steps: 4},
		{Name: "b", Passed: 1, Total: 2, Tokens: 1000, Steps: 4},
		{Name: "gone", Passed: 1, Total: 1},
	}}
	cur := &Report{Cases: []CaseReport{
		{Name: "a", Passed: 1, Total: 2, Tokens: 1300, Steps: 4},
		{Name: "b", Passed: 2, Total: 2, Tokens: 1200, Steps: 5}, // better, and within tolerance
		{Name: "new", Passed: 0, Total: 1},
	}}
	var got []string
	for _, r := range Compare(base, cur, Tolerance{}) {
		got = append(got, r.Case+": "+r.What)
	}
	want := []string{
		"a: pass rate fell from 2/2 to 1/2",
		"a: mean tokens grew from 1000 to 1300",
		"gone: the case is in the baseline but was not run",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("regressions:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if r := Compare(base, base, Tolerance{}); len(r) != 0 {
		t.Errorf("a report regressed against itself: %v", r)
	}
}

func TestJudge(t *testing.T) {
	var prompt string
	judgeSays := func(verdict string) scripted.Turn {
		return func(req llm.Request) (llm.Response, error) {
			prompt = req.Messages[0].Text()
			return scripted.Reply(llm.StopEndTurn, llm.Text(verdict)), nil
		}
	}
	for verdict, wantErr := range map[string]string{
		"PASS\nIt names the day.":     "",
		"**PASS**":                    "",
		"FAIL\nIt names no day.":      "It names no day.",
		"I think it is fine overall.": "did not start with PASS or FAIL",
	} {
		c := shipCase
		c.Checks = []Check{Judge("names the ship day")}
		rep, err := Run(context.Background(), []Case{c}, setupWith("sys"), Options{
			Model: func(*Case, int) (llm.Model, func(*TrialReport) error, error) {
				return scripted.New(append(shipScript(), judgeSays(verdict))...), nil, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		tr := rep.Cases[0].Trials[0]
		if wantErr == "" && !tr.Passed || wantErr != "" && (tr.Passed || !strings.Contains(tr.Failures[0], wantErr)) {
			t.Errorf("verdict %q: %+v", verdict, tr)
		}
	}
	for _, want := range []string{"<rubric>\nnames the ship day\n</rubric>", "<agent_answer>\nWe ship on Friday.\n</agent_answer>",
		"<file path=\"notes.txt\">\nwe ship on friday\n"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("judge prompt lacks %q:\n%s", want, prompt)
		}
	}
}
