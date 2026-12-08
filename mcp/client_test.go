package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Vasant18/wayne/tool"
)

// stdioServer returns a config that runs the fake as a subprocess, and the
// path of the log of every message it receives.
func stdioServer(t *testing.T, kind string) (Config, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "received.jsonl")
	var mu sync.Mutex
	var warnings []string
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, w := range warnings {
			t.Log("warn:", w)
		}
	})
	return Config{
		Name:         "fake",
		Command:      os.Args[0],
		Env:          map[string]string{"WAYNE_FAKE_MCP": kind, "WAYNE_FAKE_LOG": log},
		ProbeTimeout: 150 * time.Millisecond,
		Warn: func(s string) {
			mu.Lock()
			warnings = append(warnings, s)
			mu.Unlock()
		},
	}, log
}

func connect(t *testing.T, cfg Config) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := Connect(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func find(t *testing.T, c *Client, name string) tool.Tool {
	t.Helper()
	for _, tl := range c.Tools() {
		if tl.Info().Name == name {
			return tl
		}
	}
	t.Fatalf("no tool %s", name)
	return nil
}

func run(t *testing.T, tl tool.Tool, input string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return tl.Run(tool.WithCallKey(ctx, "run_1/t1"), json.RawMessage(input))
}

// received reads the fake's log of messages.
func received(t *testing.T, path string) []message {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []message
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var m message
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad line %q", line)
		}
		out = append(out, m)
	}
	return out
}

func methods(msgs []message) []string {
	var out []string
	for _, m := range msgs {
		if m.Method != "" {
			out = append(out, m.Method)
		}
	}
	return out
}

func TestModernServer(t *testing.T) {
	cfg, log := stdioServer(t, "modern")
	c := connect(t, cfg)
	if info := c.Info(); info.Protocol != ModernVersion || info.Name != "fake-modern" || info.Instructions != "use echo" {
		t.Errorf("info %+v", info)
	}
	// Both pages of tools/list, minus the tool with a non-object schema.
	// x-mcp-header problems only matter on HTTP, so bad_header is kept.
	if got := len(c.Tools()); got != len(fakeTools)-1 {
		t.Errorf("%d tools, want %d", got, len(fakeTools)-1)
	}
	out, err := run(t, find(t, c, "fake__echo"), `{"msg":"hi"}`)
	if err != nil || out != `{"msg":"hi"} key=run_1/t1` {
		t.Errorf("echo = %q, %v", out, err)
	}
	msgs := received(t, log)
	if got := strings.Join(methods(msgs), " "); got != "server/discover tools/list tools/list tools/call" {
		t.Errorf("methods %s", got)
	}
	// Every modern request carries the protocol fields; the fake rejects
	// any that does not, so reaching tools/call already proves it.
	for _, m := range msgs {
		if !strings.Contains(string(m.Params), `"io.modelcontextprotocol/protocolVersion":"2026-07-28"`) {
			t.Errorf("%s without the protocol version: %s", m.Method, m.Params)
		}
	}
}

func TestLegacyServerGetsTheHandshake(t *testing.T) {
	cfg, log := stdioServer(t, "legacy")
	c := connect(t, cfg)
	if info := c.Info(); info.Protocol != "2025-06-18" || info.Name != "fake-legacy" {
		t.Errorf("info %+v", info)
	}
	out, err := run(t, find(t, c, "fake__echo"), `{}`)
	if err != nil || !strings.HasPrefix(out, "{}") {
		t.Errorf("echo = %q, %v", out, err)
	}
	got := strings.Join(methods(received(t, log)), " ")
	if got != "server/discover initialize notifications/initialized tools/list tools/list tools/call" {
		t.Errorf("methods %s", got)
	}
}

func TestSilentLegacyServerAfterTheProbeTimeout(t *testing.T) {
	cfg, log := stdioServer(t, "legacy-silent")
	c := connect(t, cfg)
	if c.Info().Protocol != "2025-06-18" {
		t.Errorf("info %+v", c.Info())
	}
	// The unanswered probe is canceled once the handshake settles.
	msgs := received(t, log)
	if !strings.Contains(strings.Join(methods(msgs), " "), "notifications/cancelled") {
		t.Errorf("the probe was not canceled: %v", methods(msgs))
	}
}

func TestSlowModernServerIsNotMistakenForLegacy(t *testing.T) {
	cfg, _ := stdioServer(t, "slow-modern") // answers after 300ms, probe gives up at 150ms
	c := connect(t, cfg)
	if c.Info().Protocol != ModernVersion {
		t.Errorf("protocol %q", c.Info().Protocol)
	}
	if _, err := run(t, find(t, c, "fake__echo"), `{}`); err != nil {
		t.Error(err)
	}
}

func TestNoCommonVersion(t *testing.T) {
	cfg, log := stdioServer(t, "future")
	cfg.ProbeTimeout = 5 * time.Second // the answer comes in time; no race with initialize
	_, err := Connect(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "2099-01-01") {
		t.Fatalf("err = %v", err)
	}
	// A modern error means a modern server: no fallback to initialize.
	if got := methods(received(t, log)); strings.Contains(strings.Join(got, " "), "initialize") {
		t.Errorf("fell back to initialize: %v", got)
	}
}

func TestSubprocessGetsOnlyTheBaseEnvironment(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret")
	cfg, _ := stdioServer(t, "modern")
	cfg.Env["TOKEN"] = "configured"
	c := connect(t, cfg)
	envTool := find(t, c, "fake__env")
	for name, want := range map[string]string{"ANTHROPIC_API_KEY": `""`, "TOKEN": `"configured"`, "PATH": `"` + os.Getenv("PATH") + `"`} {
		out, err := run(t, envTool, `{"name":"`+name+`"}`)
		if err != nil || out != name+"="+want {
			t.Errorf("%s: got %s, %v", name, out, err)
		}
	}
}

func TestToolResults(t *testing.T) {
	cfg, _ := stdioServer(t, "modern")
	c := connect(t, cfg)
	if _, err := run(t, find(t, c, "fake__fail"), `{}`); err == nil || err.Error() != "the date must be in the future" {
		t.Errorf("isError: %v", err)
	}
	out, _ := run(t, find(t, c, "fake__rich"), `{}`)
	for _, want := range []string{"summary", "[image content, image/png, 8 bytes base64, not shown]",
		`[resource link "a.rs": file:///a.rs text/x-rust]`, "[resource file:///b.txt]\ninner text",
		"[resource file:///c.bin, application/octet-stream, 4 bytes base64, not shown]"} {
		if !strings.Contains(out, want) {
			t.Errorf("rich result lacks %q:\n%s", want, out)
		}
	}
	if out, _ := run(t, find(t, c, "fake__structured"), `{}`); out != `{"temp":22.5}` {
		t.Errorf("structured = %q", out)
	}
	if _, err := run(t, find(t, c, "fake__ask"), `{}`); !errors.Is(err, ErrInputRequired) {
		t.Errorf("input_required: %v", err)
	}
	var ie *tool.InputError
	if _, err := run(t, find(t, c, "fake__echo"), `[1,2]`); !errors.As(err, &ie) {
		t.Errorf("array input: %v", err)
	}
}

func TestAnnotationsNeedTrust(t *testing.T) {
	cfg, _ := stdioServer(t, "modern")
	echo := find(t, connect(t, cfg), "fake__echo").Info()
	if echo.ReadOnly || echo.Idempotent || !echo.NeedsApproval {
		t.Errorf("untrusted server: %+v", echo)
	}
	cfg, _ = stdioServer(t, "modern")
	cfg.Trust = true
	c := connect(t, cfg)
	echo = find(t, c, "fake__echo").Info()
	if !echo.ReadOnly || !echo.Idempotent || echo.NeedsApproval {
		t.Errorf("trusted, read-only: %+v", echo)
	}
	if env := find(t, c, "fake__env").Info(); env.ReadOnly || !env.NeedsApproval {
		t.Errorf("trusted, no hints: %+v", env)
	}
}

func TestToolNamesAndAllowlist(t *testing.T) {
	cfg, _ := stdioServer(t, "modern")
	c := connect(t, cfg)
	find(t, c, "fake__admin_users_list")

	cfg, _ = stdioServer(t, "modern")
	cfg.Tools = []string{"echo", "missing"}
	c = connect(t, cfg)
	if len(c.Tools()) != 1 {
		t.Errorf("allowlist gave %d tools", len(c.Tools()))
	}

	used := map[string]bool{}
	long := strings.Repeat("a", 80)
	a, _ := localName("srv", long, used)
	b, _ := localName("srv", "x.y", used)
	d, _ := localName("srv", "x_y", used) // collides with x.y once sanitized
	if len(a) != maxToolName || !strings.HasPrefix(a, "srv__aaa") {
		t.Errorf("long name %q", a)
	}
	if b != "srv__x_y" || d == b || !strings.HasPrefix(d, "srv__x_y_") {
		t.Errorf("collision: %q %q", b, d)
	}

	var warned []string
	dup := &Client{cfg: Config{Name: "srv", Warn: func(s string) { warned = append(warned, s) }}}
	schema := json.RawMessage(`{"type":"object"}`)
	tools := dup.buildTools([]wireTool{{Name: "x", InputSchema: schema}, {Name: "x", InputSchema: schema}})
	if len(tools) != 1 || len(warned) != 1 || !strings.Contains(warned[0], "twice") {
		t.Errorf("duplicate: %d tools, warnings %q", len(tools), warned)
	}
}

func TestServerCrashMidCall(t *testing.T) {
	cfg, _ := stdioServer(t, "modern")
	c := connect(t, cfg)
	_, err := run(t, find(t, c, "fake__crash"), `{}`)
	if !errors.Is(err, ErrUnknownOutcome) || !strings.Contains(err.Error(), "out of cheese") || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("err = %v", err)
	}
	// The next call starts a fresh process.
	if out, err := run(t, find(t, c, "fake__echo"), `{}`); err != nil || !strings.HasPrefix(out, "{}") {
		t.Errorf("after restart: %q, %v", out, err)
	}
}

func TestRestartsAreLimited(t *testing.T) {
	cfg, _ := stdioServer(t, "modern")
	c := connect(t, cfg)
	crash := find(t, c, "fake__crash")
	for range maxRestarts + 1 {
		run(t, crash, `{}`)
	}
	if _, err := run(t, crash, `{}`); err == nil || !strings.Contains(err.Error(), "restarted 3 times") {
		t.Errorf("err = %v", err)
	}
}

func TestTimeoutCancelsTheCall(t *testing.T) {
	cfg, log := stdioServer(t, "modern")
	c := connect(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := find(t, c, "fake__slow").Run(ctx, json.RawMessage(`{}`))
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("err = %v after %s", err, time.Since(start))
	}
	time.Sleep(100 * time.Millisecond) // let the notification land in the log
	var cancelled bool
	for _, m := range received(t, log) {
		if m.Method == "notifications/cancelled" && strings.Contains(string(m.Params), `"requestId":`) {
			cancelled = true
		}
	}
	if !cancelled {
		t.Error("no notifications/cancelled sent")
	}
	// The connection is still usable.
	if _, err := run(t, find(t, c, "fake__echo"), `{}`); err != nil {
		t.Error(err)
	}
}

func TestOversizedMessageKillsTheServer(t *testing.T) {
	defer func(n int) { maxMessage = n }(maxMessage)
	maxMessage = 4096
	cfg, _ := stdioServer(t, "modern")
	c := connect(t, cfg)
	_, err := run(t, find(t, c, "fake__big"), `{}`)
	if err == nil || !strings.Contains(err.Error(), "over 4096 bytes") {
		t.Errorf("err = %v", err)
	}
}

func TestLegacyServerRequestsAreAnswered(t *testing.T) {
	cfg, _ := stdioServer(t, "legacy")
	c := connect(t, cfg)
	out, err := run(t, find(t, c, "fake__pingme"), `{}`)
	if err != nil || out != "ping:{} roots/list:error -32601" {
		t.Errorf("pingme = %q, %v", out, err)
	}
}

func TestCloseStopsTheServer(t *testing.T) {
	cfg, _ := stdioServer(t, "modern")
	c, err := Connect(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := c.t.(*stdio)
	c.Close()
	if s.alive() {
		t.Error("server still running after Close")
	}
	if _, err := run(t, c.tools[0], `{}`); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Errorf("call after close: %v", err)
	}
}

func TestBadConfig(t *testing.T) {
	for _, cfg := range []Config{
		{Name: "a_b", Command: "x"},
		{Name: "x"},
		{Name: "x", Command: "c", URL: "http://h"},
		{Name: "x", URL: "http://h", Headers: map[string]string{"mcp-method": "tools/list"}},
		{Name: "x", URL: "http://h", Headers: map[string]string{"MCP-Protocol-Version": "2020-01-01"}},
	} {
		if _, err := Connect(context.Background(), cfg); err == nil {
			t.Errorf("%+v accepted", cfg)
		}
	}
	if _, err := Connect(context.Background(), Config{Name: "x", Command: "/nonexistent/server"}); err == nil {
		t.Error("missing binary accepted")
	}
}
