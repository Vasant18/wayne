package main

import (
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
)

// fakeOllama plays Chat Completions stream chunks, one list per request.
func fakeOllama(t *testing.T, turns ...[]string) (url string, auth *[]string) {
	t.Helper()
	n := 0
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if req["model"] != "qwen3" || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("model %v, path %s", req["model"], r.URL.Path)
		}
		if n >= len(turns) {
			w.WriteHeader(500)
			io.WriteString(w, `{"error":"script ended"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range turns[n] {
			fmt.Fprintf(w, "data: %s\n\n", c)
		}
		io.WriteString(w, "data: [DONE]\n\n")
		n++
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/v1", &seen
}

func TestOllamaProvider(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-meant-for-openai")
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "todo.txt"), []byte("buy milk\n"), 0o644)
	url, auth := fakeOllama(t,
		[]string{`{"choices":[{"delta":{"tool_calls":[{"id":"c1","function":{"name":"read_file","arguments":"{\"path\":\"todo.txt\"}"}}]},"finish_reason":"stop"}]}`},
		[]string{`{"choices":[{"delta":{"content":"Buy milk."}}]}`, `{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":50,"completion_tokens":3}}`},
	)
	var out, errOut bytes.Buffer
	code := run(context.Background(), []string{"-provider", "ollama", "-base-url", url, "-model", "qwen3", "-dir", dir, "what's on my list?"}, strings.NewReader(""), &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, errOut.String())
	}
	if out.String() != "Buy milk.\n" || !strings.Contains(errOut.String(), "WAYNE · ollama/qwen3") || !strings.Contains(errOut.String(), "→ read_file") {
		t.Errorf("stdout %q\n%s", out.String(), errOut.String())
	}
	for _, a := range *auth {
		if a != "" {
			t.Errorf("an API key was sent to the local server: %q", a)
		}
	}
}

func TestProviderNeedsAModel(t *testing.T) {
	t.Setenv("WAYNE_MODEL", "")
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"-provider", "ollama", "hi"}, strings.NewReader(""), &out, &errOut); code != 2 ||
		!strings.Contains(errOut.String(), "needs -model") {
		t.Errorf("exit %d\n%s", code, errOut.String())
	}
	errOut.Reset()
	if code := run(context.Background(), []string{"-provider", "gemini", "-model", "x", "hi"}, strings.NewReader(""), &out, &errOut); code != 2 ||
		!strings.Contains(errOut.String(), "unknown provider") {
		t.Errorf("exit %d\n%s", code, errOut.String())
	}
}
