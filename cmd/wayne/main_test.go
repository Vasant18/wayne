package main

import (
	"bufio"
	"bytes"
	"context"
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

// withFakeAPI points the CLI at a server that plays replies in order.
func withFakeAPI(t *testing.T, replies ...string) {
	t.Helper()
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if n >= len(replies) {
			http.Error(w, `{"type":"error","error":{"type":"api_error","message":"script ended"}}`, 500)
			return
		}
		n++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, replies[n-1])
	}))
	t.Cleanup(srv.Close)
	sdkOptions = []option.RequestOption{option.WithBaseURL(srv.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)}
	t.Cleanup(func() { sdkOptions = nil })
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

func TestWriteAsksFirst(t *testing.T) {
	writeCall := reply("tool_use", `{"type":"tool_use","id":"t1","name":"write_file","input":{"path":"out.txt","content":"new"}}`)
	done := reply("end_turn", `{"type":"text","text":"ok"}`)

	for _, c := range []struct {
		answer  string
		written bool
	}{{"n\n", false}, {"y\n", true}} {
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
		if !strings.Contains(errOut.String(), "allow? [y/N]") {
			t.Error("no approval prompt")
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
	approver.Approve(context.Background(), wayne.Call{Tool: "write_file", Input: input})

	got := out.String()
	if strings.ContainsRune(got, 0x1b) {
		t.Error("a raw escape character reached the terminal")
	}
	for _, want := range []string{
		`| line1\u001b[2K\u001b[1Aevil`,
		"content: (" + fmt.Sprint(len(content)) + " bytes, 62 lines)",
		"[22 more lines not shown]",
		"path: a.txt",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt has no %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "content:") > strings.Index(got, "path:") {
		t.Error("fields should be in a fixed, sorted order")
	}
}

func TestNoTaskIsUsageError(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), nil, strings.NewReader(""), &out, &errOut); code != 2 {
		t.Errorf("exit %d", code)
	}
}
