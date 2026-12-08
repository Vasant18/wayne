package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// httpFake wraps the fake in Streamable HTTP, the modern or the legacy shape.
type httpFake struct {
	t      *testing.T
	f      *fake
	legacy bool

	mu       sync.Mutex
	requests []*http.Request // headers only; bodies are in bodies
	bodies   []message
	session  string
	sessions int
	deleted  []string
}

func newHTTPFake(t *testing.T, kind string) (*httpFake, *httptest.Server) {
	h := &httpFake{t: t, f: &fake{kind: kind, log: io.Discard, waiting: map[string]chan *message{}}, legacy: strings.HasPrefix(kind, "legacy")}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return h, srv
}

func (h *httpFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.requests = append(h.requests, r.Clone(context.Background()))
	h.mu.Unlock()
	if r.Method == http.MethodDelete {
		h.mu.Lock()
		h.deleted = append(h.deleted, r.Header.Get("Mcp-Session-Id"))
		h.mu.Unlock()
		return
	}
	var m message
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		http.Error(w, "bad json", 400)
		return
	}
	h.mu.Lock()
	h.bodies = append(h.bodies, m)
	h.mu.Unlock()

	if h.legacy {
		h.serveLegacy(w, r, &m)
	} else {
		h.serveModern(w, r, &m)
	}
}

func (h *httpFake) serveModern(w http.ResponseWriter, r *http.Request, m *message) {
	var p struct {
		Meta map[string]json.RawMessage `json:"_meta"`
		Name string                     `json:"name"`
	}
	_ = json.Unmarshal(m.Params, &p)
	var version string
	_ = json.Unmarshal(p.Meta["io.modelcontextprotocol/protocolVersion"], &version)
	name := r.Header.Get("Mcp-Name")
	if enc, ok := strings.CutPrefix(name, "=?base64?"); ok {
		raw, _ := base64.StdEncoding.DecodeString(strings.TrimSuffix(enc, "?="))
		name = string(raw)
	}
	if r.Header.Get("MCP-Protocol-Version") != version || r.Header.Get("Mcp-Method") != m.Method || name != p.Name {
		w.WriteHeader(400)
		raw, _ := json.Marshal(message{JSONRPC: "2.0", ID: m.ID, Error: &RPCError{Code: codeHeaderMismatch, Message: "header mismatch"}})
		w.Write(raw)
		return
	}
	resp := h.f.handle(m)
	if resp == nil {
		w.WriteHeader(202)
		return
	}
	var parsed message
	_ = json.Unmarshal(resp, &parsed)
	if parsed.Error != nil && parsed.Error.Code == codeUnsupportedProtocolVersion {
		w.WriteHeader(400)
	}
	if p.Name == "rich" {
		writeSSE(w, []byte(`{"jsonrpc":"2.0","method":"notifications/progress","params":{"progress":1}}`), resp)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(resp)
}

func (h *httpFake) serveLegacy(w http.ResponseWriter, r *http.Request, m *message) {
	if m.Method == "initialize" {
		h.mu.Lock()
		h.sessions++
		h.session = fmt.Sprintf("sess-%d", h.sessions)
		h.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", h.session)
		w.Header().Set("Content-Type", "application/json")
		w.Write(h.f.handle(m))
		return
	}
	h.mu.Lock()
	session := h.session
	h.mu.Unlock()
	switch got := r.Header.Get("Mcp-Session-Id"); {
	case got == "":
		http.Error(w, "Bad Request: No valid session ID provided", 400)
		return
	case got != session:
		http.Error(w, "session not found", 404)
		return
	}
	if r.Header.Get("MCP-Protocol-Version") != "2025-06-18" {
		http.Error(w, "missing protocol version", 400)
		return
	}
	if m.isResponse() {
		h.f.mu.Lock()
		ch := h.f.waiting[string(m.ID)]
		h.f.mu.Unlock()
		if ch != nil {
			ch <- m
		}
		w.WriteHeader(202)
		return
	}
	if m.isNotification() {
		h.f.handle(m)
		w.WriteHeader(202)
		return
	}
	var p struct{ Name string }
	_ = json.Unmarshal(m.Params, &p)
	if p.Name == "pingme" {
		// A legacy server may send its own request on the response stream.
		ch := make(chan *message, 1)
		h.f.mu.Lock()
		h.f.waiting[`"srv-ping"`] = ch
		h.f.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: %s\n\n", `{"jsonrpc":"2.0","id":"srv-ping","method":"ping"}`)
		w.(http.Flusher).Flush()
		got := "no answer"
		select {
		case a := <-ch:
			got = string(a.Result)
		case <-time.After(2 * time.Second):
		}
		raw, _ := json.Marshal(map[string]any{"content": []any{map[string]any{"type": "text", "text": "ping:" + got}}})
		resp, _ := json.Marshal(message{JSONRPC: "2.0", ID: m.ID, Result: raw})
		fmt.Fprintf(w, "data: %s\n\n", resp)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(h.f.handle(m))
}

func writeSSE(w http.ResponseWriter, events ...[]byte) {
	w.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(w, ": keep-alive\n\n")
	for _, e := range events {
		// Split one JSON message over two data lines, which SSE allows.
		half := bytes.IndexByte(e, ',')
		fmt.Fprintf(w, "event: message\ndata: %s\ndata: %s\n\n", e[:half+1], e[half+1:])
	}
}

func (h *httpFake) headersOf(method string) []http.Header {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []http.Header
	for i, m := range h.bodies {
		if m.Method == method {
			out = append(out, h.requests[i].Header)
		}
	}
	return out
}

func httpConfig(url string) Config {
	return Config{Name: "web", URL: url, Headers: map[string]string{"Authorization": "Bearer tok"}}
}

func TestHTTPModern(t *testing.T) {
	h, srv := newHTTPFake(t, "modern")
	var warned []string
	cfg := httpConfig(srv.URL)
	cfg.Warn = func(s string) { warned = append(warned, s) }
	c := connect(t, cfg)
	if c.Info().Protocol != ModernVersion {
		t.Errorf("info %+v", c.Info())
	}
	// On HTTP the misplaced x-mcp-header costs bad_header its place.
	if !strings.Contains(strings.Join(warned, "\n"), `skipped tool "bad_header": x-mcp-header "Id" at /ids is not reachable`) {
		t.Errorf("warnings: %q", warned)
	}
	if out, err := run(t, find(t, c, "web__echo"), `{"a":1}`); err != nil || !strings.HasPrefix(out, `{"a":1}`) {
		t.Errorf("echo (JSON) = %q, %v", out, err)
	}
	if out, err := run(t, find(t, c, "web__rich"), `{}`); err != nil || !strings.HasPrefix(out, "summary") {
		t.Errorf("rich (SSE) = %q, %v", out, err)
	}
	if out, err := run(t, find(t, c, "web__region"), `{"region":"eu west ☃","opts":{"dry":true},"q":"x"}`); err != nil || out != "routed" {
		t.Errorf("region = %q, %v", out, err)
	}
	if _, err := run(t, find(t, c, "web__region"), `{"q":"no region"}`); err != nil {
		t.Error(err)
	}

	calls := h.headersOf("tools/call")
	for _, hd := range calls {
		if hd.Get("Accept") != "application/json, text/event-stream" || hd.Get("Authorization") != "Bearer tok" ||
			hd.Get("Mcp-Method") != "tools/call" || hd.Get("MCP-Protocol-Version") != ModernVersion {
			t.Errorf("headers %v", hd)
		}
	}
	region := calls[2]
	if got, want := region.Get("Mcp-Param-Region"), "=?base64?"+base64.StdEncoding.EncodeToString([]byte("eu west ☃"))+"?="; got != want {
		t.Errorf("Mcp-Param-Region %q, want %q", got, want)
	}
	if region.Get("Mcp-Param-Dry") != "true" {
		t.Errorf("Mcp-Param-Dry %q", region.Get("Mcp-Param-Dry"))
	}
	if _, set := calls[3]["Mcp-Param-Region"]; set {
		t.Error("header sent for an argument that was not given")
	}
}

func TestHTTPLegacy(t *testing.T) {
	h, srv := newHTTPFake(t, "legacy")
	c := connect(t, httpConfig(srv.URL))
	if c.Info().Protocol != "2025-06-18" {
		t.Fatalf("info %+v", c.Info())
	}
	if _, err := run(t, find(t, c, "web__echo"), `{}`); err != nil {
		t.Fatal(err)
	}
	for _, hd := range h.headersOf("tools/call") {
		if hd.Get("Mcp-Session-Id") != "sess-1" || hd.Get("Mcp-Method") != "" {
			t.Errorf("legacy call headers %v", hd)
		}
	}
	if out, err := run(t, find(t, c, "web__pingme"), `{}`); err != nil || out != "ping:{}" {
		t.Errorf("pingme = %q, %v", out, err)
	}

	// The server forgets the session: the call is sent again on a new one.
	h.mu.Lock()
	h.session = "gone"
	h.mu.Unlock()
	if _, err := run(t, find(t, c, "web__echo"), `{}`); err != nil {
		t.Fatalf("after expiry: %v", err)
	}
	c.Close()
	if len(h.deleted) != 1 || h.deleted[0] != "sess-2" {
		t.Errorf("DELETE for %v", h.deleted)
	}
}

func TestHTTPErrorsKeepTheURLOut(t *testing.T) {
	_, err := Connect(context.Background(), Config{Name: "x", URL: "http://127.0.0.1:1/mcp?token=SECRET"})
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v", err)
	}
}

func TestHTTPUnauthorized(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
	}))
	defer srv.Close()
	_, err := Connect(context.Background(), Config{Name: "x", URL: srv.URL})
	if err == nil || !strings.Contains(err.Error(), "wants credentials") {
		t.Errorf("err = %v", err)
	}
}

func TestRedirectToAnotherOriginIsRefused(t *testing.T) {
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("X-Api-Key") != ""
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	_, err := Connect(context.Background(), Config{Name: "x", URL: srv.URL, Headers: map[string]string{"X-Api-Key": "k"}})
	if err == nil || leaked {
		t.Errorf("err = %v, key sent to the other origin: %v", err, leaked)
	}
}

func TestHTTPEventOfManySmallLinesIsCapped(t *testing.T) {
	defer func(n int) { maxMessage = n }(maxMessage)
	maxMessage = 4096
	_, srv := newHTTPFake(t, "modern")
	c := connect(t, httpConfig(srv.URL))
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for range 2000 {
			io.WriteString(w, "data: xxxxxxxx\n") // each line is short; the event is not
		}
	}))
	defer big.Close()
	c.t.(*httpTransport).url = big.URL
	_, err := run(t, find(t, c, "web__echo"), `{}`)
	if err == nil || !strings.Contains(err.Error(), "event over 4096 bytes") {
		t.Errorf("err = %v", err)
	}
}

func TestHeaderValueEncoding(t *testing.T) {
	b64 := func(s string) string { return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?=" }
	for in, want := range map[string]string{
		"us-west1":           "us-west1",
		"Hello, 世界":          b64("Hello, 世界"),
		" padded ":           b64(" padded "),
		"line1\nline2":       b64("line1\nline2"),
		"=?base64?literal?=": b64("=?base64?literal?="),
		"admin.tools.list":   "admin.tools.list",
	} {
		if got := headerValue(in); got != want {
			t.Errorf("headerValue(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParamHeaderRules(t *testing.T) {
	ok := []string{
		`{"type":"object","properties":{"a":{"type":"object","properties":{"b":{"type":"integer","x-mcp-header":"B"}}}}}`,
		`{"type":"object","properties":{"x-mcp-header":{"type":"string"}}}`,
		`{"type":"object","properties":{"a":{"type":"object","default":{"x-mcp-header":"not a schema"}}}}`,
		`{"type":"object","properties":{"a":{"type":["string","null"],"x-mcp-header":"A"}}}`,
	}
	bad := []string{
		`{"type":"object","properties":{"a":{"type":"number","x-mcp-header":"A"}}}`,
		`{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"A"},"b":{"type":"string","x-mcp-header":"a"}}}`,
		`{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"A B"}}}`,
		`{"type":"object","properties":{"a":{"type":"string","x-mcp-header":""}}}`,
		`{"type":"object","properties":{"a":{"anyOf":[{"type":"string","x-mcp-header":"A"}]}}}`,
		`{"type":"object","$defs":{"d":{"type":"string","x-mcp-header":"A"}}}`,
	}
	parse := func(s string) map[string]any {
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	for _, s := range ok {
		if _, err := paramHeaders(parse(s)); err != nil {
			t.Errorf("%s: %v", s, err)
		}
	}
	for _, s := range bad {
		if _, err := paramHeaders(parse(s)); err == nil {
			t.Errorf("%s accepted", s)
		}
	}
	hs, _ := paramHeaders(parse(ok[0]))
	dec := json.NewDecoder(strings.NewReader(`{"a":{"b":42}}`))
	dec.UseNumber()
	var args map[string]any
	dec.Decode(&args)
	if v, ok := hs[0].value(args); !ok || v != "42" {
		t.Errorf("nested value %q %v", v, ok)
	}
}
