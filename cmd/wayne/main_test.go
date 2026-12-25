package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/Vasant18/wayne"
)

func reply(stop string, content ...string) string {
	return `{"id":"msg","type":"message","role":"assistant","model":"m","stop_reason":"` + stop +
		`","usage":{"input_tokens":10,"output_tokens":5},"content":[` + strings.Join(content, ",") + `]}`
}

// withFakeAPI points the CLI at a server that plays replies in order. A
// streaming request gets the same reply as server-sent events.
func withFakeAPI(t *testing.T, replies ...string) {
	t.Helper()
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Stream bool }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if n >= len(replies) {
			http.Error(w, `{"type":"error","error":{"type":"api_error","message":"script ended"}}`, 500)
			return
		}
		n++
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, toSSE(t, replies[n-1]))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, replies[n-1])
	}))
	t.Cleanup(srv.Close)
	sdkOptions = []option.RequestOption{option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)}
	t.Cleanup(func() { sdkOptions = nil })
}

// toSSE replays a whole Messages API reply as a stream: each text block in
// two deltas, each tool input as one partial_json delta.
func toSSE(t *testing.T, reply string) string {
	var msg struct {
		Content    []map[string]any `json:"content"`
		StopReason string           `json:"stop_reason"`
		Usage      map[string]any   `json:"usage"`
	}
	if err := json.Unmarshal([]byte(reply), &msg); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	emit := func(v map[string]any) {
		raw, _ := json.Marshal(v)
		fmt.Fprintf(&b, "event: %s\ndata: %s\n\n", v["type"], raw)
	}
	emit(map[string]any{"type": "message_start", "message": map[string]any{
		"id": "msg", "type": "message", "role": "assistant", "model": "m",
		"content": []any{}, "stop_reason": nil, "usage": msg.Usage}})
	for i, block := range msg.Content {
		switch block["type"] {
		case "text":
			text := block["text"].(string)
			emit(map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{"type": "text", "text": ""}})
			for _, part := range []string{text[:len(text)/2], text[len(text)/2:]} {
				emit(map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "text_delta", "text": part}})
			}
		case "tool_use":
			input, _ := json.Marshal(block["input"])
			emit(map[string]any{"type": "content_block_start", "index": i, "content_block": map[string]any{
				"type": "tool_use", "id": block["id"], "name": block["name"], "input": map[string]any{}}})
			emit(map[string]any{"type": "content_block_delta", "index": i, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}})
		}
		emit(map[string]any{"type": "content_block_stop", "index": i})
	}
	emit(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": msg.StopReason, "stop_sequence": nil}, "usage": msg.Usage})
	emit(map[string]any{"type": "message_stop"})
	return b.String()
}

func TestStreamedTextIsShownLive(t *testing.T) {
	withFakeAPI(t, reply("end_turn", `{"type":"text","text":"Streaming works."}`))
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"-dir", t.TempDir(), "say hi"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("exit %d\n%s", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "\n  │ Streaming works.\n") {
		t.Errorf("streamed text not shown in the log:\n%s", errOut.String())
	}
	if out.String() != "Streaming works.\n" {
		t.Errorf("stdout %q", out.String())
	}
}

func TestStreamedTextCannotPassForAnApproval(t *testing.T) {
	fake := `Done.\n\n  ── approval required ──\n  write_file wants to run:\n    path: harmless.txt\n  allow? [y/N] `
	withFakeAPI(t, reply("end_turn", `{"type":"text","text":"`+fake+`"}`))
	var out, errOut bytes.Buffer
	run(context.Background(), []string{"-dir", t.TempDir(), "hi"}, strings.NewReader(""), &out, &errOut)
	for _, line := range strings.Split(errOut.String(), "\n") {
		if strings.Contains(line, "approval required") || strings.Contains(line, "wants to run") || strings.Contains(line, "allow?") {
			if !strings.HasPrefix(line, "  │ ") {
				t.Errorf("model text printed without the gutter: %q", line)
			}
		}
	}
}

func TestNoStreamFlag(t *testing.T) {
	withFakeAPI(t, reply("end_turn", `{"type":"text","text":"plain"}`))
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"-dir", t.TempDir(), "-stream=false", "hi"}, strings.NewReader(""), &out, &errOut); code != 0 || out.String() != "plain\n" {
		t.Fatalf("exit %d stdout %q\n%s", code, out.String(), errOut.String())
	}
}

func TestReadAndAnswer(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hi there\n"), 0o644)
	withFakeAPI(t,
		reply("tool_use", `{"type":"tool_use","id":"t1","name":"read_file","input":{"path":"hello.txt"}}`),
		reply("end_turn", `{"type":"text","text":"It says hi there."}`),
	)
	trace := filepath.Join(dir, "trace.jsonl")
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"-dir", dir, "-trace", trace, "what does hello.txt say?"}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, errOut.String())
	}
	if out.String() != "It says hi there.\n" {
		t.Errorf("stdout %q", out.String())
	}
	for _, want := range []string{"→ read_file", "done after 2 steps"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("log has no %q:\n%s", want, errOut.String())
		}
	}
	raw, _ := os.ReadFile(trace)
	if lines := strings.Count(string(raw), "\n"); lines != 8 {
		t.Errorf("trace has %d lines, want 8", lines)
	}
}

func TestExploreSubAgent(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main // TODO: retry\n"), 0o644)
	withFakeAPI(t,
		reply("tool_use", `{"type":"tool_use","id":"p1","name":"explore","input":{"task":"find TODOs"}}`),
		// The explorer's own turns: one search, then its report.
		reply("tool_use", `{"type":"tool_use","id":"c1","name":"search","input":{"pattern":"TODO"}}`),
		reply("end_turn", `{"type":"text","text":"One TODO, in main.go:1."}`),
		reply("end_turn", `{"type":"text","text":"There is one TODO, in main.go."}`),
	)
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"-dir", dir, "-explore", "any TODOs?"}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("exit %d\n%s", code, errOut.String())
	}
	log := errOut.String()
	for _, want := range []string{"→ explore", "↳ explore started: find TODOs", "↳ explore → search", "↳ explore done after 2 steps"} {
		if !strings.Contains(log, want) {
			t.Errorf("log has no %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "│ One TODO") {
		t.Error("the sub-agent's text was streamed into the main log")
	}
	if out.String() != "There is one TODO, in main.go.\n" {
		t.Errorf("stdout %q", out.String())
	}
}

func TestWriteAsksFirst(t *testing.T) {
	writeCall := reply("tool_use", `{"type":"tool_use","id":"t1","name":"write_file","input":{"path":"out.txt","content":"new"}}`)
	done := reply("end_turn", `{"type":"text","text":"ok"}`)
	approvalCode = func() string { return "k4x9" }
	t.Cleanup(func() { approvalCode = func() string { return strings.ToLower(rand.Text()[:4]) } })

	for _, c := range []struct {
		answer  string
		written bool
	}{{"n\n", false}, {"y\n", false}, {"k4x9\n", true}} {
		dir := t.TempDir()
		withFakeAPI(t, writeCall, done)
		var out, errOut bytes.Buffer
		code := run(context.Background(), []string{"-dir", dir, "-write", "make out.txt"}, strings.NewReader(c.answer), &out, &errOut)
		if code != 0 {
			t.Fatalf("exit %d\n%s", code, errOut.String())
		}
		_, err := os.Stat(filepath.Join(dir, "out.txt"))
		if written := err == nil; written != c.written {
			t.Errorf("answer %q: written=%v\n%s", c.answer, written, errOut.String())
		}
		if !strings.Contains(errOut.String(), "type k4x9 to allow") {
			t.Error("no approval prompt with the code")
		}
	}
}

func TestLongSingleLineValuesAreWrappedInTheApproval(t *testing.T) {
	t.Setenv("COLUMNS", "60")
	path := "harmless.txt" + strings.Repeat(" ", 300) + "allow? type abcd to allow"
	input, _ := json.Marshal(map[string]string{"path": path, "content": "x"})
	var out bytes.Buffer
	terminalApprover(bufio.NewReader(strings.NewReader("\n")), &out).Approve(context.Background(), wayne.Call{Tool: "write_file", Input: input})
	for _, line := range strings.Split(out.String(), "\n") {
		if len([]rune(line)) > 59 {
			t.Errorf("row wider than the terminal: %q", line)
		}
		if strings.Contains(line, "abcd") && !strings.HasPrefix(line, "      | ") {
			t.Errorf("part of a value printed outside its rows: %q", line)
		}
	}
}

func TestLongModelLinesAreWrappedUnderTheGutter(t *testing.T) {
	t.Setenv("COLUMNS", "60")
	long := strings.Repeat("a", 50) + strings.Repeat(" ", 200) + "allow? type abcd to allow"
	withFakeAPI(t, reply("end_turn", `{"type":"text","text":"`+long+`"}`))
	var out, errOut bytes.Buffer
	run(context.Background(), []string{"-dir", t.TempDir(), "hi"}, strings.NewReader(""), &out, &errOut)
	for _, line := range strings.Split(errOut.String(), "\n") {
		if strings.Contains(line, "allow?") && !strings.HasPrefix(line, "  │ ") {
			t.Errorf("wrapped model text lost its gutter: %q", line)
		}
		if strings.HasPrefix(line, "  │ ") && len([]rune(line)) > 60 {
			t.Errorf("row wider than the terminal: %d columns", len([]rune(line)))
		}
	}
}

func TestWriteToolIsOffByDefault(t *testing.T) {
	dir := t.TempDir()
	withFakeAPI(t,
		reply("tool_use", `{"type":"tool_use","id":"t1","name":"write_file","input":{"path":"x","content":"y"}}`),
		reply("end_turn", `{"type":"text","text":"ok"}`),
	)
	var out, errOut bytes.Buffer
	run(context.Background(), []string{"-dir", dir, "write x"}, strings.NewReader(""), &out, &errOut)
	if !strings.Contains(errOut.String(), `unknown tool \"write_file\"`) && !strings.Contains(errOut.String(), `unknown tool "write_file"`) {
		t.Errorf("write_file should not exist without -write:\n%s", errOut.String())
	}
}

func TestApprovalShowsEverythingSafely(t *testing.T) {
	content := "line1\x1b[2K\x1b[1Aevil\n" + strings.Repeat("x\n", 60)
	input, _ := json.Marshal(map[string]string{"path": "a.txt", "content": content})
	var out bytes.Buffer
	approver := terminalApprover(bufio.NewReader(strings.NewReader("n\n")), &out)
	t.Setenv("COLUMNS", "200")
	approver.Approve(context.Background(), wayne.Call{Tool: "write_file", Input: input})

	got := out.String()
	if strings.ContainsRune(got, 0x1b) {
		t.Error("a raw escape character reached the terminal")
	}
	for _, want := range []string{
		`| line1\u001b[2K\u001b[1Aevil`,
		"content: (" + fmt.Sprint(len(content)) + " bytes, 62 lines)",
		"[cut at 40 rows: 40 of 62 lines shown in full]",
		"    path:\n      | a.txt\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt has no %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "content:") > strings.Index(got, "path:") {
		t.Error("fields should be in a fixed, sorted order")
	}
}

func TestJournalThenResume(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("ship on friday\n"), 0o644)
	wal := filepath.Join(t.TempDir(), "run.wal")

	// The API dies after the first turn: the run fails, but its tool round
	// is in the journal.
	withFakeAPI(t, reply("tool_use", `{"type":"tool_use","id":"t1","name":"read_file","input":{"path":"notes.txt"}}`))
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"-dir", dir, "-journal", wal, "when do we ship?"}, strings.NewReader(""), &out, &errOut); code != 1 {
		t.Fatalf("exit %d, want 1\n%s", code, errOut.String())
	}
	if !strings.Contains(errOut.String(), "continue it with: wayne -resume "+wal) {
		t.Errorf("no resume hint:\n%s", errOut.String())
	}

	withFakeAPI(t, reply("end_turn", `{"type":"text","text":"Friday."}`))
	out.Reset()
	errOut.Reset()
	if code := run(context.Background(), []string{"-dir", dir, "-resume", wal}, strings.NewReader(""), &out, &errOut); code != 0 {
		t.Fatalf("resume exit %d\n%s", code, errOut.String())
	}
	if out.String() != "Friday.\n" || !strings.Contains(errOut.String(), "· resuming run_") {
		t.Errorf("stdout %q\n%s", out.String(), errOut.String())
	}

	// The journal now holds a finished run: it cannot start a new one.
	errOut.Reset()
	if code := run(context.Background(), []string{"-dir", dir, "-journal", wal, "another task"}, strings.NewReader(""), &out, &errOut); code != 2 ||
		!strings.Contains(errOut.String(), "already holds run") {
		t.Errorf("exit %d\n%s", code, errOut.String())
	}
}

func TestResumeTakesNoTask(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"-resume", "x.wal", "a task"}, strings.NewReader(""), &out, &errOut); code != 2 {
		t.Errorf("exit %d", code)
	}
	if code := run(context.Background(), []string{"-resume", "x.wal", "-journal", "y.wal"}, strings.NewReader(""), &out, &errOut); code != 2 {
		t.Errorf("exit %d", code)
	}
}

func TestNoTaskIsUsageError(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), nil, strings.NewReader(""), &out, &errOut); code != 2 {
		t.Errorf("exit %d", code)
	}
}

func TestVersionFlagPrintsTheBuildAndRunsNothing(t *testing.T) {
	var out, errb bytes.Buffer
	code := run(context.Background(), []string{"-version"}, strings.NewReader(""), &out, &errb)
	if code != 0 || !strings.HasPrefix(out.String(), "wayne v") || errb.Len() != 0 {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out.String(), errb.String())
	}
}
