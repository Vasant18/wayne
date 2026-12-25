package main

import (
	"bytes"
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vasant18/wayne/eval"
	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/scripted"
)

var update = flag.Bool("update", false, "record evals/cassettes and evals/baseline.json again from the scripts below")

// scripts stand in for a model when the example cassettes are recorded.
// Recordings from a real model replace them with -record.
var scripts = map[string]func() []scripted.Turn{
	"ship-day": func() []scripted.Turn {
		return []scripted.Turn{
			scripted.Call(scripted.Use("toolu_01", "read_file", map[string]string{"path": "notes.txt"})),
			scripted.Say("Friday, after the review (notes.txt, line 2)."),
		}
	},
	"find-todo": func() []scripted.Turn {
		return []scripted.Turn{
			scripted.Call(scripted.Use("toolu_01", "search", map[string]string{"pattern": "TODO"})),
			scripted.Say("retry.go, line 3: \"TODO: back off between retries\"."),
		}
	},
	"write-config": func() []scripted.Turn {
		return []scripted.Turn{
			scripted.Call(scripted.Use("toolu_01", "write_file", map[string]string{"path": "config.yaml", "content": "port: 8080\n"})),
			scripted.Say("Created config.yaml with `port: 8080`."),
			scripted.Say("PASS\nconfig.yaml holds exactly that line and the answer says so."), // the judge
		}
	},
}

func scriptedModel(c *eval.Case, _ int) llm.Model { return scripted.New(scripts[c.Name]()...) }

const casesPath = "../../evals/cases.json"

func TestExampleEvalsReplay(t *testing.T) {
	dir, baseline := "../../evals/cassettes", "../../evals/baseline.json"
	if *update {
		testModel = scriptedModel
		defer func() { testModel = nil }()
		var out, errOut bytes.Buffer
		if code := run(context.Background(), []string{"-cases", casesPath, "-record", dir, "-out", baseline}, &out, &errOut); code != 0 {
			t.Fatalf("record exit %d\n%s%s", code, out.String(), errOut.String())
		}
	}
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"-cases", casesPath, "-replay", dir, "-baseline", baseline}, &out, &errOut); code != 0 {
		t.Fatalf("replay exit %d\n%s%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "no regressions") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestReplayFailsOnDrift(t *testing.T) {
	// The same cases with a different system prompt: every recorded first
	// turn no longer matches.
	raw, _ := os.ReadFile(casesPath)
	changed := filepath.Join(t.TempDir(), "cases.json")
	os.WriteFile(changed, bytes.Replace(raw, []byte(`"cases": [`), []byte(`"system": "a different prompt", "cases": [`), 1), 0o644)
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"-cases", changed, "-replay", "../../evals/cassettes", "-baseline", "../../evals/baseline.json"}, &out, &errOut)
	if code != 1 || !strings.Contains(out.String(), "the system prompt changed") || !strings.Contains(out.String(), "REGRESSION ship-day: pass rate fell from 1/1 to 0/1") {
		t.Errorf("exit %d\n%s", code, out.String())
	}
}

func TestReplayFailsWhenTheRunStopsEarly(t *testing.T) {
	cas, err := eval.LoadCassette("../../evals/cassettes/ship-day-1.json")
	if err != nil {
		t.Fatal(err)
	}
	cas.Turns = append(cas.Turns, cas.Turns[len(cas.Turns)-1]) // a turn the run never asks for
	dir := t.TempDir()
	cas.Save(filepath.Join(dir, "ship-day-1.json"))

	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"-cases", casesPath, "-replay", dir}, &out, &errOut)
	if code != 1 || !strings.Contains(out.String(), "ship-day                 0/1") ||
		!strings.Contains(out.String(), "the run ended with 1 recorded model calls not made") {
		t.Errorf("exit %d\n%s", code, out.String())
	}
}

func TestRecordMissingWhenReplaying(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"-cases", casesPath, "-replay", t.TempDir()}, &out, &errOut); code != 1 ||
		!strings.Contains(errOut.String(), "no recording to replay") {
		t.Errorf("exit %d\n%s", code, errOut.String())
	}
}

func TestBadCasesFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cases.json")
	for body, want := range map[string]string{
		`{"cases": [{"name": "a", "task": "x", "checks": [{"called": "x", "status": "done"}]}]}`: "exactly one",
		`{"cases": [{"name": "a", "task": "x", "checks": []}]}`:                                  "no checks",
		`{"cases": [{"name": "a", "task": "x", "checks": [{"output_matches": "("}]}]}`:           "missing closing",
		`{"cases": [], "extra": 1}`: "unknown field",
	} {
		os.WriteFile(path, []byte(body), 0o644)
		var out, errOut bytes.Buffer
		if code := run(context.Background(), []string{"-cases", path, "-replay", "x"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), want) {
			t.Errorf("%s: exit %d %s", body, code, errOut.String())
		}
	}
}

func TestVersionFlagPrintsTheBuild(t *testing.T) {
	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"-version"}, &out, &errb)
	if code != 0 || !strings.HasPrefix(out.String(), "wayne-eval v") || errb.Len() != 0 {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
}
