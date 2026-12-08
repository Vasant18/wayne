package mcp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The tests run this package's test binary again as a fake MCP server:
// WAYNE_FAKE_MCP picks its behaviour, WAYNE_FAKE_LOG is where it writes
// every message it receives, so tests can check what was sent.
func TestMain(m *testing.M) {
	if kind := os.Getenv("WAYNE_FAKE_MCP"); kind != "" {
		serveStdio(kind, os.Stdin, os.Stdout)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fake kinds:
//
//	modern         speaks 2026-07-28
//	future         modern, but only supports 2099-01-01
//	legacy         initialize handshake; errors on anything before it
//	legacy-silent  legacy, and never answers a request before initialize
//	slow-modern    modern, answers server/discover after 300ms
type fake struct {
	kind string
	log  io.Writer

	mu          sync.Mutex
	initialized bool
	out         func([]byte)
	waiting     map[string]chan *message // answers to requests the fake sent
}

var fakeTools = []map[string]any{
	{"name": "echo", "description": "echo the arguments", "inputSchema": map[string]any{"type": "object"},
		"annotations": map[string]any{"readOnlyHint": true, "idempotentHint": true}},
	{"name": "env", "description": "read an environment variable", "inputSchema": map[string]any{
		"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}}},
	{"name": "slow", "description": "takes 5 seconds", "inputSchema": map[string]any{"type": "object"}},
	{"name": "crash", "description": "exits mid-call", "inputSchema": map[string]any{"type": "object"}},
	{"name": "fail", "description": "reports an error", "inputSchema": map[string]any{"type": "object"}},
	{"name": "rich", "description": "mixed content", "inputSchema": map[string]any{"type": "object"}},
	{"name": "structured", "description": "structured content only", "inputSchema": map[string]any{"type": "object"}},
	{"name": "ask", "description": "wants user input", "inputSchema": map[string]any{"type": "object"}},
	{"name": "big", "description": "a large result", "inputSchema": map[string]any{"type": "object"}},
	{"name": "pingme", "description": "pings the client first", "inputSchema": map[string]any{"type": "object"}},
	{"name": "admin.users.list", "description": "dotted name", "inputSchema": map[string]any{"type": "object"}},
	{"name": "bad_schema", "description": "not an object schema", "inputSchema": map[string]any{"type": "string"}},
	{"name": "region", "description": "routes on region", "inputSchema": map[string]any{"type": "object",
		"properties": map[string]any{
			"region": map[string]any{"type": "string", "x-mcp-header": "Region"},
			"opts":   map[string]any{"type": "object", "properties": map[string]any{"dry": map[string]any{"type": "boolean", "x-mcp-header": "Dry"}}},
			"q":      map[string]any{"type": "string"}}}},
	{"name": "bad_header", "description": "x-mcp-header inside items", "inputSchema": map[string]any{"type": "object",
		"properties": map[string]any{"ids": map[string]any{"type": "array",
			"items": map[string]any{"type": "string", "x-mcp-header": "Id"}}}}},
}

func serveStdio(kind string, in io.Reader, out io.Writer) {
	f := &fake{kind: kind, log: io.Discard, waiting: map[string]chan *message{}}
	if p := os.Getenv("WAYNE_FAKE_LOG"); p != "" {
		if lf, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			f.log = lf
		}
	}
	var wmu sync.Mutex
	f.out = func(b []byte) {
		wmu.Lock()
		defer wmu.Unlock()
		out.Write(append(b, '\n'))
	}
	fmt.Fprintln(os.Stderr, "fake server starting")
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		fmt.Fprintf(f.log, "%s\n", line)
		var m message
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		if m.isResponse() {
			f.mu.Lock()
			ch := f.waiting[string(m.ID)]
			f.mu.Unlock()
			if ch != nil {
				ch <- &m
			}
			continue
		}
		if m.isNotification() {
			f.handle(&m) // in order: initialized must land before the next request
			continue
		}
		go func() {
			if resp := f.handle(&m); resp != nil {
				f.out(resp)
			}
		}()
	}
}

func (f *fake) handle(m *message) []byte {
	if m.isNotification() {
		if m.Method == "notifications/initialized" {
			f.mu.Lock()
			f.initialized = true
			f.mu.Unlock()
		}
		return nil
	}
	legacy := strings.HasPrefix(f.kind, "legacy")
	var params struct {
		Meta      map[string]json.RawMessage `json:"_meta"`
		Name      string                     `json:"name"`
		Arguments map[string]any             `json:"arguments"`
		Cursor    string                     `json:"cursor"`
	}
	_ = json.Unmarshal(m.Params, &params)

	if legacy {
		f.mu.Lock()
		ready := f.initialized
		f.mu.Unlock()
		switch {
		case m.Method == "initialize":
			return f.ok(m, map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "fake-legacy", "version": "1"}})
		case !ready && f.kind == "legacy-silent":
			return nil
		case !ready:
			return f.fail(m, codeMethodNotFound, "Method not found")
		}
	} else {
		if m.Method == "initialize" {
			return f.fail(m, codeMethodNotFound, "initialize is not part of 2026-07-28; supported: 2026-07-28")
		}
		var version string
		_ = json.Unmarshal(params.Meta["io.modelcontextprotocol/protocolVersion"], &version)
		if version == "" || params.Meta["io.modelcontextprotocol/clientCapabilities"] == nil {
			return f.fail(m, codeInvalidParams, "missing _meta protocol fields")
		}
		if f.kind == "future" {
			raw, _ := json.Marshal(message{JSONRPC: "2.0", ID: m.ID, Error: &RPCError{Code: codeUnsupportedProtocolVersion,
				Message: "Unsupported protocol version", Data: json.RawMessage(`{"supported":["2099-01-01"],"requested":"` + version + `"}`)}})
			return raw
		}
		if m.Method == "server/discover" && f.kind == "slow-modern" {
			time.Sleep(300 * time.Millisecond)
		}
	}

	switch m.Method {
	case "server/discover":
		return f.ok(m, map[string]any{"supportedVersions": []string{ModernVersion}, "capabilities": map[string]any{"tools": map[string]any{}},
			"_meta":        map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "fake-modern", "version": "2"}},
			"instructions": "use echo", "ttlMs": 0, "cacheScope": "private"})
	case "tools/list":
		if params.Cursor == "" {
			return f.ok(m, map[string]any{"tools": fakeTools[:3], "nextCursor": "page2"})
		}
		return f.ok(m, map[string]any{"tools": fakeTools[3:]})
	case "tools/call":
		return f.call(m, params.Name, params.Arguments, params.Meta)
	}
	return f.fail(m, codeMethodNotFound, "Method not found: "+m.Method)
}

func (f *fake) call(m *message, name string, args map[string]any, meta map[string]json.RawMessage) []byte {
	text := func(s string) map[string]any {
		return map[string]any{"content": []any{map[string]any{"type": "text", "text": s}}}
	}
	switch name {
	case "echo":
		raw, _ := json.Marshal(args)
		key := ""
		_ = json.Unmarshal(meta[callKeyMeta], &key)
		return f.ok(m, text(string(raw)+" key="+key))
	case "env":
		return f.ok(m, text(fmt.Sprintf("%s=%q", args["name"], os.Getenv(fmt.Sprint(args["name"])))))
	case "slow":
		time.Sleep(5 * time.Second)
		return f.ok(m, text("slow done"))
	case "crash":
		fmt.Fprintln(os.Stderr, "boom: out of cheese")
		os.Exit(3)
	case "fail":
		r := text("the date must be in the future")
		r["isError"] = true
		return f.ok(m, r)
	case "rich":
		return f.ok(m, map[string]any{"content": []any{
			map[string]any{"type": "text", "text": "summary"},
			map[string]any{"type": "image", "data": "aGVsbG8=", "mimeType": "image/png"},
			map[string]any{"type": "resource_link", "uri": "file:///a.rs", "name": "a.rs", "mimeType": "text/x-rust"},
			map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///b.txt", "text": "inner text"}},
			map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///c.bin", "mimeType": "application/octet-stream", "blob": "AAAA"}},
		}})
	case "structured":
		return f.ok(m, map[string]any{"content": []any{}, "structuredContent": map[string]any{"temp": 22.5}})
	case "ask":
		raw, _ := json.Marshal(message{JSONRPC: "2.0", ID: m.ID, Result: json.RawMessage(
			`{"resultType":"input_required","inputRequests":{"login":{"method":"elicitation/create","params":{}}}}`)})
		return raw
	case "big":
		return f.ok(m, text(strings.Repeat("x", 10_000)))
	case "pingme":
		got := []string{}
		for i, method := range []string{"ping", "roots/list"} {
			id := fmt.Sprintf("\"srv-%d\"", i)
			ch := make(chan *message, 1)
			f.mu.Lock()
			f.waiting[id] = ch
			f.mu.Unlock()
			raw, _ := json.Marshal(message{JSONRPC: "2.0", ID: json.RawMessage(id), Method: method})
			f.out(raw)
			select {
			case r := <-ch:
				if r.Error != nil {
					got = append(got, fmt.Sprintf("%s:error %d", method, r.Error.Code))
				} else {
					got = append(got, fmt.Sprintf("%s:%s", method, r.Result))
				}
			case <-time.After(2 * time.Second):
				got = append(got, method+":no answer")
			}
		}
		return f.ok(m, text(strings.Join(got, " ")))
	case "region":
		return f.ok(m, text("routed"))
	}
	return f.fail(m, codeInvalidParams, "Unknown tool: "+name)
}

func (f *fake) ok(m *message, result map[string]any) []byte {
	if !strings.HasPrefix(f.kind, "legacy") {
		result["resultType"] = "complete"
	}
	raw, _ := json.Marshal(result)
	out, _ := json.Marshal(message{JSONRPC: "2.0", ID: m.ID, Result: raw})
	return out
}

func (f *fake) fail(m *message, code int, msg string) []byte {
	out, _ := json.Marshal(message{JSONRPC: "2.0", ID: m.ID, Error: &RPCError{Code: code, Message: msg}})
	return out
}
