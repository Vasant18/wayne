// Command wayne-eval runs eval cases against the WAYNE engine and grades them.
//
//	wayne-eval -cases evals/cases.json                          # live, against the model
//	wayne-eval -cases evals/cases.json -record evals/cassettes  # live, and record every model call
//	wayne-eval -cases evals/cases.json -replay evals/cassettes -baseline evals/baseline.json
//
// Replay needs no API key and gives the same result every time, so it is
// the mode for CI: it fails when a case stops passing, when cost grows past
// the baseline, or when the engine sends a request the recording did not
// see, which means a prompt, a tool or the loop changed.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/eval"
	"github.com/Vasant18/wayne/internal/providers"
	"github.com/Vasant18/wayne/internal/version"
	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/tool"
	"github.com/Vasant18/wayne/tools/files"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// testModel, when set, replaces the provider in live and record mode.
var testModel func(c *eval.Case, trial int) llm.Model

const defaultSystem = `You are WAYNE, an agent working inside one directory, the workspace.
All paths are relative to the workspace. Look at the files before you answer
questions about them, and say which files your answer is based on.
Be direct and concise.`

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("wayne-eval", flag.ContinueOnError)
	fl.SetOutput(stderr)
	casesPath := fl.String("cases", "", "JSON file of eval cases (required)")
	recordDir := fl.String("record", "", "run live and save each trial's model calls in this directory")
	replayDir := fl.String("replay", "", "replay the model calls saved in this directory instead of calling a model")
	trials := fl.Int("trials", 1, "trials per case")
	parallel := fl.Int("parallel", 1, "trials run at once")
	minPass := fl.Float64("min-pass", 1, "a case passes when this share of its trials pass")
	baselinePath := fl.String("baseline", "", "report to compare with; a case that does worse fails the run")
	outPath := fl.String("out", "", "write the report here as JSON (use it as the next baseline)")
	providerName := fl.String("provider", envOr("WAYNE_PROVIDER", "anthropic"), providers.Names)
	model := fl.String("model", os.Getenv("WAYNE_MODEL"), "model id")
	baseURL := fl.String("base-url", "", "API root")
	effort := fl.String("effort", "", "reasoning effort")
	maxSteps := fl.Int("max-steps", 20, "model calls per trial")
	timeout := fl.Duration("timeout", 5*time.Minute, "time per trial")
	keep := fl.Bool("keep", false, "keep each trial's workspace")
	showVersion := fl.Bool("version", false, "print the version and exit")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, version.String("wayne-eval"))
		return 0
	}
	if *casesPath == "" || fl.NArg() > 0 || (*recordDir != "" && *replayDir != "") {
		fmt.Fprintln(stderr, "usage: wayne-eval -cases file.json [-record dir | -replay dir] [flags]")
		fl.PrintDefaults()
		return 2
	}

	file, err := loadCases(*casesPath)
	if err != nil {
		fmt.Fprintln(stderr, "wayne-eval:", err)
		return 2
	}
	var live llm.Model
	if *replayDir == "" && testModel == nil {
		prov, err := providers.New(*providerName, *model, *effort, *baseURL, nil)
		if err != nil {
			fmt.Fprintln(stderr, "wayne-eval:", err)
			return 2
		}
		live = prov.Model
	}
	if *recordDir != "" {
		if err := os.MkdirAll(*recordDir, 0o755); err != nil {
			fmt.Fprintln(stderr, "wayne-eval:", err)
			return 1
		}
	}

	opts := eval.Options{Trials: *trials, Parallel: *parallel, KeepDirs: *keep}
	opts.Model = func(c *eval.Case, n int) (llm.Model, func(*eval.TrialReport) error, error) {
		path := filepath.Join(*recordDir+*replayDir, fmt.Sprintf("%s-%d.json", c.Name, n+1))
		switch {
		case *replayDir != "":
			cas, err := eval.LoadCassette(path)
			if err != nil {
				return nil, nil, fmt.Errorf("no recording to replay (record one with -record): %w", err)
			}
			return eval.Replay(cas), func(tr *eval.TrialReport) error {
				// A run that now stops early has changed as much as one that sends something new.
				if left := cas.Remaining(); left > 0 {
					tr.Failures = append(tr.Failures, fmt.Sprintf("replay: the run ended with %d recorded model calls not made", left))
					tr.Passed = false
				}
				return nil
			}, nil
		case *recordDir != "":
			cas := &eval.Cassette{}
			return eval.Record(modelFor(live, c, n), cas), func(*eval.TrialReport) error { return cas.Save(path) }, nil
		}
		return modelFor(live, c, n), nil, nil
	}
	setup := func(c *eval.Case, dir string, m llm.Model) (*wayne.Engine, func(), error) {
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
			ws.Close()
			return nil, nil, err
		}
		// Every write is allowed: the workspace is a throwaway directory and
		// the only tools are the file tools inside it.
		e, err := wayne.New(wayne.Config{Model: m, Tools: reg, System: file.System, Approver: wayne.AllowAll,
			Budget: wayne.Budget{MaxSteps: *maxSteps, MaxDuration: *timeout}})
		return e, func() { ws.Close() }, err
	}

	rep, runErr := eval.Run(ctx, file.Cases, setup, opts)
	printReport(stdout, rep, *minPass)
	failed := runErr != nil
	if runErr != nil {
		fmt.Fprintln(stderr, "wayne-eval:", runErr)
	}
	for _, c := range rep.Cases {
		if c.Rate() < *minPass {
			failed = true
		}
	}
	if *outPath != "" {
		if err := writeJSON(*outPath, rep); err != nil {
			fmt.Fprintln(stderr, "wayne-eval:", err)
			failed = true
		}
	}
	if *baselinePath != "" {
		base, err := readReport(*baselinePath)
		if err != nil {
			fmt.Fprintln(stderr, "wayne-eval:", err)
			return 1
		}
		regs := eval.Compare(base, rep, eval.Tolerance{})
		for _, r := range regs {
			fmt.Fprintf(stdout, "REGRESSION %s: %s\n", r.Case, r.What)
		}
		if len(regs) > 0 {
			failed = true
		} else {
			fmt.Fprintln(stdout, "no regressions against", *baselinePath)
		}
	}
	if failed {
		return 1
	}
	return 0
}

func modelFor(live llm.Model, c *eval.Case, n int) llm.Model {
	if testModel != nil {
		return testModel(c, n)
	}
	return live
}

func printReport(w io.Writer, rep *eval.Report, minPass float64) {
	fmt.Fprintf(w, "%-24s %-6s %6s %8s\n", "case", "pass", "steps", "tokens")
	for _, c := range rep.Cases {
		mark := "ok"
		if c.Rate() < minPass {
			mark = "FAIL"
		}
		fmt.Fprintf(w, "%-24s %-6s %6.1f %8d  %s\n", c.Name, fmt.Sprintf("%d/%d", c.Passed, c.Total), c.Steps, c.Tokens, mark)
		for i, t := range c.Trials {
			for _, f := range t.Failures {
				fmt.Fprintf(w, "  trial %d: %s\n", i+1, f)
			}
			if t.Error != "" {
				fmt.Fprintf(w, "  trial %d: run error: %s\n", i+1, t.Error)
			}
		}
	}
}

// casesFile is the JSON form of a list of cases.
type casesFile struct {
	System string     `json:"system"`
	Cases  []fileCase `json:"cases"`
}

type fileCase struct {
	Name   string            `json:"name"`
	Task   string            `json:"task"`
	Files  map[string]string `json:"files"`
	Write  bool              `json:"write"`
	Checks []fileCheck       `json:"checks"`
}

// fileCheck has exactly one field set.
type fileCheck struct {
	OutputContains *string `json:"output_contains"`
	OutputMatches  *string `json:"output_matches"`
	FileEquals     *struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	} `json:"file_equals"`
	FileContains *struct {
		Path string `json:"path"`
		Text string `json:"text"`
	} `json:"file_contains"`
	FileMissing *string `json:"file_missing"`
	Status      *string `json:"status"`
	Called      *string `json:"called"`
	NotCalled   *string `json:"not_called"`
	MaxSteps    *int    `json:"max_steps"`
	MaxTokens   *int    `json:"max_tokens"`
	Judge       *string `json:"judge"`
}

type loaded struct {
	System string
	Cases  []eval.Case
}

func loadCases(path string) (*loaded, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f casesFile
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	out := &loaded{System: f.System}
	if out.System == "" {
		out.System = defaultSystem
	}
	for _, fc := range f.Cases {
		c := eval.Case{Name: fc.Name, Task: fc.Task, Files: fc.Files, Write: fc.Write}
		for i, ch := range fc.Checks {
			check, err := ch.toCheck()
			if err != nil {
				return nil, fmt.Errorf("%s: case %q, check %d: %w", path, fc.Name, i+1, err)
			}
			c.Checks = append(c.Checks, check)
		}
		if len(c.Checks) == 0 {
			return nil, fmt.Errorf("%s: case %q has no checks", path, fc.Name)
		}
		out.Cases = append(out.Cases, c)
	}
	return out, nil
}

func (ch fileCheck) toCheck() (eval.Check, error) {
	var checks []eval.Check
	if ch.OutputContains != nil {
		checks = append(checks, eval.OutputContains(*ch.OutputContains))
	}
	if ch.OutputMatches != nil {
		re, err := regexp.Compile(*ch.OutputMatches)
		if err != nil {
			return eval.Check{}, err
		}
		checks = append(checks, eval.OutputMatches(re))
	}
	if ch.FileEquals != nil {
		checks = append(checks, eval.FileEquals(ch.FileEquals.Path, ch.FileEquals.Content))
	}
	if ch.FileContains != nil {
		checks = append(checks, eval.FileContains(ch.FileContains.Path, ch.FileContains.Text))
	}
	if ch.FileMissing != nil {
		checks = append(checks, eval.FileMissing(*ch.FileMissing))
	}
	if ch.Status != nil {
		checks = append(checks, eval.StatusIs(wayne.Status(*ch.Status)))
	}
	if ch.Called != nil {
		checks = append(checks, eval.Called(*ch.Called))
	}
	if ch.NotCalled != nil {
		checks = append(checks, eval.NotCalled(*ch.NotCalled))
	}
	if ch.MaxSteps != nil {
		checks = append(checks, eval.MaxSteps(*ch.MaxSteps))
	}
	if ch.MaxTokens != nil {
		checks = append(checks, eval.MaxTokens(*ch.MaxTokens))
	}
	if ch.Judge != nil {
		checks = append(checks, eval.Judge(*ch.Judge))
	}
	if len(checks) != 1 {
		return eval.Check{}, errors.New("a check needs exactly one of output_contains, output_matches, file_equals, file_contains, file_missing, status, called, not_called, max_steps, max_tokens, judge")
	}
	return checks[0], nil
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

func readReport(path string) (*eval.Report, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r eval.Report
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &r, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
