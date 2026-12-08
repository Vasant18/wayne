// Package eval runs an agent on fixed tasks and grades what it did.
//
// A Case is a task, the files the workspace starts with, and Checks on
// the outcome: the answer, the files afterwards, which tools ran, how
// many steps and tokens it took, or a model acting as judge. Run gives
// every trial a fresh workspace and returns a Report, which Compare holds
// against an earlier one to find regressions.
//
// Model calls can be recorded into a Cassette and replayed. A replayed
// trial costs nothing and is deterministic, and it fails with ErrDrift
// the moment the engine sends a request the recording did not see. That
// is what makes evals work in CI: change a prompt, a tool or the loop and
// the replay says exactly which turn changed.
package eval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm"
)

// Case is one task and how to tell whether it was done.
type Case struct {
	Name  string
	Task  string
	Files map[string]string // relative path to content, written before each trial
	// Write gives the agent write tools. Setup decides what that means.
	Write  bool
	Checks []Check
}

// Check grades one thing about a trial: nil means it passed.
type Check struct {
	Name string
	Fn   func(ctx context.Context, t *Trial) error
}

// Trial is one run of a case, as checks see it.
type Trial struct {
	Case   *Case
	Index  int
	Dir    string // the workspace after the run
	Result *wayne.Result
	Err    error
	Events []wayne.Event
	// Model is the trial's model, so a judge goes through the same
	// recording or replay.
	Model llm.Model
}

// Setup builds the engine for one trial: dir is its fresh workspace,
// model the model to give it.
type Setup func(c *Case, dir string, model llm.Model) (*wayne.Engine, func(), error)

// Options configures Run.
type Options struct {
	Trials   int // per case; default 1
	Parallel int // trials at once; default 1
	// Model gives each trial its model, and done is called after the trial
	// is graded: a recording saves its cassette there.
	Model func(c *Case, trial int) (m llm.Model, done func(*TrialReport) error, err error)
	// KeepDirs leaves the workspaces in place, for looking at afterwards.
	KeepDirs bool
}

// Run runs every trial of every case and grades it.
func Run(ctx context.Context, cases []Case, setup Setup, opts Options) (*Report, error) {
	if opts.Trials <= 0 {
		opts.Trials = 1
	}
	if opts.Parallel <= 0 {
		opts.Parallel = 1
	}
	if opts.Model == nil {
		return nil, errors.New("eval: Options.Model is required")
	}
	seen := map[string]bool{}
	for _, c := range cases {
		if c.Name == "" || seen[c.Name] || strings.ContainsAny(c.Name, `/\ `) {
			return nil, fmt.Errorf("eval: case names must be unique, non-empty and free of spaces and slashes: %q", c.Name)
		}
		seen[c.Name] = true
	}

	rep := &Report{Cases: make([]CaseReport, len(cases))}
	sem := make(chan struct{}, opts.Parallel)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for i := range cases {
		rep.Cases[i] = CaseReport{Name: cases[i].Name, Trials: make([]TrialReport, opts.Trials)}
		for n := range opts.Trials {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer func() { <-sem; wg.Done() }()
				tr, err := runTrial(ctx, &cases[i], n, setup, opts)
				mu.Lock()
				defer mu.Unlock()
				rep.Cases[i].Trials[n] = tr
				if err != nil && firstErr == nil {
					firstErr = fmt.Errorf("eval: %s trial %d: %w", cases[i].Name, n+1, err)
				}
			}()
		}
	}
	wg.Wait()
	for i := range rep.Cases {
		rep.Cases[i].tally()
	}
	return rep, firstErr
}

// runTrial runs and grades one trial. Its error is a broken setup, not a
// failed task: a task that fails is a TrialReport with Passed false.
func runTrial(ctx context.Context, c *Case, n int, setup Setup, opts Options) (TrialReport, error) {
	dir, err := os.MkdirTemp("", "wayne-eval-"+c.Name+"-")
	if err != nil {
		return TrialReport{}, err
	}
	if !opts.KeepDirs {
		defer os.RemoveAll(dir)
	}
	for path, content := range c.Files {
		full := filepath.Join(dir, filepath.FromSlash(path))
		if !strings.HasPrefix(full, dir+string(filepath.Separator)) {
			return TrialReport{}, fmt.Errorf("file %q is outside the workspace", path)
		}
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return TrialReport{}, err
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			return TrialReport{}, err
		}
	}
	model, done, err := opts.Model(c, n)
	if err != nil {
		return TrialReport{}, err
	}
	engine, cleanup, err := setup(c, dir, model)
	if err != nil {
		return TrialReport{}, err
	}
	if cleanup != nil {
		defer cleanup()
	}

	t := &Trial{Case: c, Index: n, Dir: dir, Model: model}
	var emu sync.Mutex
	observe := func(e wayne.Event) {
		emu.Lock()
		defer emu.Unlock()
		if e.Type != wayne.EventDelta {
			t.Events = append(t.Events, e)
		}
	}
	t.Result, t.Err = engine.Run(ctx, c.Task, wayne.WithObserver(observe))

	tr := TrialReport{}
	if t.Result != nil {
		tr.Status, tr.Steps, tr.ToolCalls = t.Result.Status, t.Result.Steps, t.Result.ToolCalls
		tr.Tokens, tr.DurationMS = t.Result.Usage.Total(), t.Result.Duration.Milliseconds()
	}
	if t.Err != nil {
		tr.Error = t.Err.Error()
	}
	for _, check := range c.Checks {
		if err := check.Fn(ctx, t); err != nil {
			tr.Failures = append(tr.Failures, check.Name+": "+err.Error())
		}
	}
	tr.Passed = len(tr.Failures) == 0
	if done != nil {
		if err := done(&tr); err != nil {
			return tr, err
		}
	}
	return tr, nil
}

// Checks.

// OutputContains passes when the final answer contains s, ignoring case.
func OutputContains(s string) Check {
	return Check{Name: fmt.Sprintf("output contains %q", s), Fn: func(_ context.Context, t *Trial) error {
		if !strings.Contains(strings.ToLower(output(t)), strings.ToLower(s)) {
			return fmt.Errorf("it does not; the output was %s", quote(output(t)))
		}
		return nil
	}}
}

// OutputMatches passes when the final answer matches re.
func OutputMatches(re *regexp.Regexp) Check {
	return Check{Name: fmt.Sprintf("output matches /%s/", re), Fn: func(_ context.Context, t *Trial) error {
		if !re.MatchString(output(t)) {
			return fmt.Errorf("it does not; the output was %s", quote(output(t)))
		}
		return nil
	}}
}

// FileEquals passes when the workspace file at path holds exactly want,
// give or take one final newline.
func FileEquals(path, want string) Check {
	return Check{Name: fmt.Sprintf("%s equals %s", path, quote(want)), Fn: func(_ context.Context, t *Trial) error {
		got, err := readFile(t, path)
		if err != nil {
			return err
		}
		if strings.TrimSuffix(got, "\n") != strings.TrimSuffix(want, "\n") {
			return fmt.Errorf("it holds %s", quote(got))
		}
		return nil
	}}
}

// FileContains passes when the workspace file at path contains s.
func FileContains(path, s string) Check {
	return Check{Name: fmt.Sprintf("%s contains %q", path, s), Fn: func(_ context.Context, t *Trial) error {
		got, err := readFile(t, path)
		if err != nil {
			return err
		}
		if !strings.Contains(got, s) {
			return fmt.Errorf("it holds %s", quote(got))
		}
		return nil
	}}
}

// FileMissing passes when there is nothing at path.
func FileMissing(path string) Check {
	return Check{Name: path + " does not exist", Fn: func(_ context.Context, t *Trial) error {
		if _, err := os.Lstat(filepath.Join(t.Dir, filepath.FromSlash(path))); err == nil {
			return errors.New("it does")
		}
		return nil
	}}
}

// StatusIs passes when the run ended with s.
func StatusIs(s wayne.Status) Check {
	return Check{Name: "status is " + string(s), Fn: func(_ context.Context, t *Trial) error {
		if t.Result == nil || t.Result.Status != s {
			return fmt.Errorf("it is %s", status(t))
		}
		return nil
	}}
}

// Called passes when the agent, or one of its sub-agents, ran the tool.
func Called(tool string) Check {
	return Check{Name: "called " + tool, Fn: func(_ context.Context, t *Trial) error {
		if calls(t, tool) == 0 {
			return fmt.Errorf("it did not; it called %v", toolsCalled(t))
		}
		return nil
	}}
}

// NotCalled passes when the tool never ran.
func NotCalled(tool string) Check {
	return Check{Name: "did not call " + tool, Fn: func(_ context.Context, t *Trial) error {
		if n := calls(t, tool); n > 0 {
			return fmt.Errorf("it called it %d times", n)
		}
		return nil
	}}
}

// MaxSteps passes when the run took at most n model calls.
func MaxSteps(n int) Check {
	return Check{Name: fmt.Sprintf("at most %d steps", n), Fn: func(_ context.Context, t *Trial) error {
		if t.Result == nil || t.Result.Steps > n {
			return fmt.Errorf("it took %d", steps(t))
		}
		return nil
	}}
}

// MaxTokens passes when the run used at most n tokens, sub-agents included.
func MaxTokens(n int) Check {
	return Check{Name: fmt.Sprintf("at most %d tokens", n), Fn: func(_ context.Context, t *Trial) error {
		if t.Result == nil || t.Result.Usage.Total() > n {
			return fmt.Errorf("it used %d", tokens(t))
		}
		return nil
	}}
}

func output(t *Trial) string {
	if t.Result == nil {
		return ""
	}
	return t.Result.Output
}

func status(t *Trial) string {
	if t.Result == nil {
		return "missing: " + fmt.Sprint(t.Err)
	}
	return string(t.Result.Status)
}

func steps(t *Trial) int {
	if t.Result == nil {
		return 0
	}
	return t.Result.Steps
}

func tokens(t *Trial) int {
	if t.Result == nil {
		return 0
	}
	return t.Result.Usage.Total()
}

func calls(t *Trial, tool string) int {
	n := 0
	for _, e := range t.Events {
		if e.Type == wayne.EventToolStart && e.Tool == tool {
			n++
		}
	}
	return n
}

func toolsCalled(t *Trial) []string {
	var out []string
	for _, e := range t.Events {
		if e.Type == wayne.EventToolStart {
			out = append(out, e.Tool)
		}
	}
	return out
}

func readFile(t *Trial, path string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(t.Dir, filepath.FromSlash(path)))
	if err != nil {
		return "", fmt.Errorf("cannot read it: %w", errors.Unwrap(err))
	}
	return string(raw), nil
}

func quote(s string) string {
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return fmt.Sprintf("%q", s)
}

// Report is the outcome of Run.
type Report struct {
	Cases []CaseReport `json:"cases"`
}

// CaseReport is one case over all its trials.
type CaseReport struct {
	Name   string        `json:"name"`
	Passed int           `json:"passed"`
	Total  int           `json:"total"`
	Tokens int           `json:"mean_tokens"`
	Steps  float64       `json:"mean_steps"`
	Trials []TrialReport `json:"trials"`
}

// TrialReport is one trial's outcome.
type TrialReport struct {
	Passed     bool         `json:"passed"`
	Failures   []string     `json:"failures,omitempty"`
	Status     wayne.Status `json:"status"`
	Error      string       `json:"error,omitempty"`
	Steps      int          `json:"steps"`
	ToolCalls  int          `json:"tool_calls"`
	Tokens     int          `json:"tokens"`
	DurationMS int64        `json:"duration_ms"`
}

// Rate is the share of trials that passed.
func (c CaseReport) Rate() float64 {
	if c.Total == 0 {
		return 0
	}
	return float64(c.Passed) / float64(c.Total)
}

func (c *CaseReport) tally() {
	c.Passed, c.Total, c.Tokens, c.Steps = 0, len(c.Trials), 0, 0
	tokens, steps := 0, 0
	for _, t := range c.Trials {
		if t.Passed {
			c.Passed++
		}
		tokens += t.Tokens
		steps += t.Steps
	}
	if c.Total > 0 {
		c.Tokens = tokens / c.Total
		c.Steps = float64(steps) / float64(c.Total)
	}
}

// Find returns the case named name.
func (r *Report) Find(name string) (CaseReport, bool) {
	for _, c := range r.Cases {
		if c.Name == name {
			return c, true
		}
	}
	return CaseReport{}, false
}

// Tolerance is how much worse a case may get before it counts as a
// regression. Pass rates may not drop at all.
type Tolerance struct {
	TokenGrowth float64 // mean tokens may grow by this share; default 0.25
	StepGrowth  float64 // mean steps may grow by this share; default 0.5
}

// Regression is one way a case got worse than the baseline.
type Regression struct {
	Case string `json:"case"`
	What string `json:"what"`
}

// Compare finds the cases that do worse than in baseline: a lower pass
// rate, or noticeably more tokens or steps. A baseline case that is gone
// counts too, so a regression cannot hide by deleting its case.
func Compare(baseline, current *Report, tol Tolerance) []Regression {
	if tol.TokenGrowth <= 0 {
		tol.TokenGrowth = 0.25
	}
	if tol.StepGrowth <= 0 {
		tol.StepGrowth = 0.5
	}
	var out []Regression
	for _, b := range baseline.Cases {
		c, ok := current.Find(b.Name)
		if !ok {
			out = append(out, Regression{b.Name, "the case is in the baseline but was not run"})
			continue
		}
		if c.Rate() < b.Rate() {
			out = append(out, Regression{b.Name, fmt.Sprintf("pass rate fell from %d/%d to %d/%d", b.Passed, b.Total, c.Passed, c.Total)})
		}
		if b.Tokens > 0 && float64(c.Tokens) > float64(b.Tokens)*(1+tol.TokenGrowth) {
			out = append(out, Regression{b.Name, fmt.Sprintf("mean tokens grew from %d to %d", b.Tokens, c.Tokens)})
		}
		if b.Steps > 0 && c.Steps > b.Steps*(1+tol.StepGrowth) {
			out = append(out, Regression{b.Name, fmt.Sprintf("mean steps grew from %.1f to %.1f", b.Steps, c.Steps)})
		}
	}
	return out
}
