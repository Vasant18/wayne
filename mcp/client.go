// Package mcp loads tools from Model Context Protocol servers, so any MCP
// server can give a WAYNE engine its tools.
//
// It speaks both protocol eras. Revision 2026-07-28 is stateless: every
// request carries its own version and capabilities in _meta. Earlier
// revisions open with an initialize handshake. Connect probes with
// server/discover and falls back to the handshake when the server does not
// recognize it, over stdio (a subprocess) or Streamable HTTP.
//
// What a server says about itself is not trusted by default: tool
// annotations such as readOnlyHint are ignored unless Config.Trust is set,
// so every tool goes through the engine's Approver. The tool list is read
// once at Connect, so a server cannot swap a tool's description or schema
// in the middle of a run.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Vasant18/wayne/tool"
)

// ModernVersion is the stateless revision WAYNE tries first.
const ModernVersion = "2026-07-28"

// legacyVersions are the handshake revisions WAYNE accepts, newest first.
var legacyVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

const (
	clientName    = "wayne"
	clientVersion = "0.4.0"
	callKeyMeta   = "io.github.vasant18.wayne/idempotency-key"
	maxRestarts   = 3
	maxPages      = 100
)

// Config describes one server. Set Command for a subprocess server or URL
// for a Streamable HTTP server, not both.
type Config struct {
	// Name prefixes the server's tools: tool "search" of server "docs" is
	// offered to the model as "docs__search".
	Name string

	Command string
	Args    []string
	// Env is added to a small base environment (PATH, HOME, USER, ...).
	// WAYNE's own environment is not passed on, so API keys in it do not
	// reach a third-party server unless you list them here.
	Env map[string]string
	Dir string

	URL string
	// Headers go on every HTTP request, for example Authorization.
	Headers    map[string]string
	HTTPClient *http.Client

	// Trust honours the server's tool annotations: readOnlyHint tools run
	// without approval and in parallel, idempotentHint tools may be re-run
	// after a crash. Without it every tool needs approval and nothing is
	// re-run.
	Trust bool
	// Tools, if set, is the only server tools offered, by their server name.
	Tools []string

	// ProbeTimeout is how long a stdio server gets to answer
	// server/discover before WAYNE also tries the legacy handshake. Default 5s.
	ProbeTimeout time.Duration
	// Stderr receives the stdio server's stderr. The last few KiB are kept
	// for error messages either way.
	Stderr io.Writer
	// Warn hears about things WAYNE skipped, such as a tool it could not
	// offer. Nil drops them.
	Warn func(string)
}

// ServerInfo is what the server reported. Name and version are
// self-reported: fine to show, not to decide anything on.
type ServerInfo struct {
	Name         string
	Version      string
	Protocol     string
	Instructions string
}

type era int

const (
	eraModern era = iota + 1
	eraLegacy
)

// Client is a connection to one server.
type Client struct {
	cfg    Config
	env    []string
	nextID atomic.Int64

	mu       sync.Mutex // guards the fields below and serializes restarts
	t        transport
	era      era
	version  string
	info     ServerInfo
	restarts int
	closed   bool

	tools []tool.Tool
}

var validServerName = regexp.MustCompile(`^[a-zA-Z0-9-]{1,32}$`)

// Connect starts or reaches the server, settles the protocol version and
// reads its tool list.
func Connect(ctx context.Context, cfg Config) (*Client, error) {
	if !validServerName.MatchString(cfg.Name) {
		return nil, fmt.Errorf("mcp: server name %q must match %s", cfg.Name, validServerName)
	}
	if (cfg.Command == "") == (cfg.URL == "") {
		return nil, fmt.Errorf("mcp %s: set either a command or a URL", cfg.Name)
	}
	for k := range cfg.Headers {
		switch h := http.CanonicalHeaderKey(k); {
		case h == "Accept", h == "Content-Type", strings.HasPrefix(h, "Mcp-"):
			return nil, fmt.Errorf("mcp %s: header %s is set by the protocol and cannot be configured", cfg.Name, k)
		}
	}
	if cfg.ProbeTimeout <= 0 {
		cfg.ProbeTimeout = 5 * time.Second
	}
	if cfg.Warn == nil {
		cfg.Warn = func(string) {}
	}
	c := &Client{cfg: cfg, env: baseEnv(cfg.Env)}
	if err := c.open(ctx); err != nil {
		return nil, fmt.Errorf("mcp %s: %w", cfg.Name, err)
	}
	wire, err := c.listTools(ctx)
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("mcp %s: tools/list: %w", cfg.Name, err)
	}
	c.tools = c.buildTools(wire)
	return c, nil
}

// Name is the server's name from its Config.
func (c *Client) Name() string { return c.cfg.Name }

// Tools returns the server's tools, ready for a tool.Registry.
func (c *Client) Tools() []tool.Tool { return slices.Clone(c.tools) }

// Info returns what the server reported about itself.
func (c *Client) Info() ServerInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.info
}

// Close shuts the server down (stdio) or ends its session (legacy HTTP).
func (c *Client) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.t == nil {
		return nil
	}
	c.closed = true
	return c.t.close()
}

// open starts the transport and settles the era. It holds c.mu only when
// called through ensure.
func (c *Client) open(ctx context.Context) error {
	if c.cfg.URL != "" {
		hc := c.cfg.HTTPClient
		if hc == nil {
			hc = &http.Client{CheckRedirect: sameOrigin}
		}
		c.t = &httpTransport{url: c.cfg.URL, headers: c.cfg.Headers, client: hc}
	} else {
		t, err := startStdio(c.cfg.Command, c.cfg.Args, c.cfg.Dir, c.env, c.cfg.Stderr, c.cfg.Warn)
		if err != nil {
			return err
		}
		c.t = t
	}
	if err := c.handshake(ctx); err != nil {
		_ = c.t.close()
		return err
	}
	return nil
}

type answer struct {
	raw json.RawMessage
	err error
}

// handshake works out which era the server speaks. It sends server/discover
// with the modern version; a server that answers it, or answers with an
// error only a modern server would send, is modern. Any other error means
// a legacy server, which gets the initialize handshake.
//
// A stdio server that stays silent may be legacy, or just slow to start
// (npx can take a while). So after ProbeTimeout WAYNE sends initialize as
// well and takes whichever succeeds, rather than giving up on the probe.
func (c *Client) handshake(ctx context.Context) error {
	// Whichever request loses the race is canceled, so it does not wait
	// for an answer that a legacy server never sends.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	id := c.id()
	body, err := request(id, "server/discover", modernParams(nil, nil))
	if err != nil {
		return err
	}
	disc := make(chan answer, 1)
	go func() {
		raw, err := c.t.call(ctx, id, body, headers{version: ModernVersion, method: "server/discover"})
		disc <- answer{raw, err}
	}()

	var probe <-chan time.Time
	if c.cfg.Command != "" {
		timer := time.NewTimer(c.cfg.ProbeTimeout)
		defer timer.Stop()
		probe = timer.C
	}
	select {
	case a := <-disc:
		if done, err := c.useModern(a); done {
			return err
		}
		return c.initialize(ctx, nil)
	case <-probe:
		return c.initialize(ctx, disc)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// useModern settles the era from a server/discover answer. done is false
// when the answer says "legacy server", so the caller should fall back.
func (c *Client) useModern(a answer) (done bool, err error) {
	if a.err != nil {
		var rpc *RPCError
		var he *HTTPError
		switch {
		case errors.As(a.err, &rpc) && rpc.modern():
			if rpc.Code == codeUnsupportedProtocolVersion {
				return true, fmt.Errorf("the server speaks protocol versions %v; WAYNE speaks %s and %v", rpc.supportedVersions(), ModernVersion, legacyVersions)
			}
			return true, rpc
		case errors.As(a.err, &rpc), errors.As(a.err, &he) && he.Status >= 400 && he.Status < 500:
			return false, nil
		}
		return true, a.err // the transport failed; a handshake would too
	}
	var d struct {
		SupportedVersions []string `json:"supportedVersions"`
		Instructions      string   `json:"instructions"`
		Meta              struct {
			ServerInfo struct{ Name, Version string } `json:"io.modelcontextprotocol/serverInfo"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(a.raw, &d); err != nil {
		return true, fmt.Errorf("server/discover: %w", err)
	}
	if !slices.Contains(d.SupportedVersions, ModernVersion) {
		return true, fmt.Errorf("the server speaks protocol versions %v; WAYNE speaks %s and %v", d.SupportedVersions, ModernVersion, legacyVersions)
	}
	c.era, c.version = eraModern, ModernVersion
	c.info = ServerInfo{Name: d.Meta.ServerInfo.Name, Version: d.Meta.ServerInfo.Version, Protocol: ModernVersion, Instructions: d.Instructions}
	return true, nil
}

// initialize runs the legacy handshake. disc, if set, is a probe still in
// flight: if it turns out modern first, that wins.
func (c *Client) initialize(ctx context.Context, disc chan answer) error {
	id := c.id()
	body, err := request(id, "initialize", map[string]any{
		"protocolVersion": legacyVersions[0],
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": clientName, "version": clientVersion},
	})
	if err != nil {
		return err
	}
	init := make(chan answer, 1)
	go func() {
		raw, err := c.t.call(ctx, id, body, headers{method: "initialize", legacy: true})
		init <- answer{raw, err}
	}()

	var initErr, discErr error
	for init != nil || disc != nil {
		select {
		case a := <-disc:
			disc = nil
			done, err := c.useModern(a)
			if done && err == nil {
				return nil
			}
			discErr = err
		case a := <-init:
			init = nil
			if a.err == nil {
				return c.useLegacy(ctx, a.raw)
			}
			initErr = a.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if discErr != nil {
		return discErr // a modern server's own reason says more than initialize failing
	}
	return fmt.Errorf("initialize: %w", initErr)
}

func (c *Client) useLegacy(ctx context.Context, raw json.RawMessage) error {
	var r struct {
		ProtocolVersion string `json:"protocolVersion"`
		Instructions    string `json:"instructions"`
		ServerInfo      struct{ Name, Version string }
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	if !slices.Contains(legacyVersions, r.ProtocolVersion) {
		return fmt.Errorf("the server chose protocol version %q; WAYNE speaks %s and %v", r.ProtocolVersion, ModernVersion, legacyVersions)
	}
	c.era, c.version = eraLegacy, r.ProtocolVersion
	c.info = ServerInfo{Name: r.ServerInfo.Name, Version: r.ServerInfo.Version, Protocol: r.ProtocolVersion, Instructions: r.Instructions}
	body, err := notification("notifications/initialized", map[string]any{})
	if err != nil {
		return err
	}
	return c.t.notify(ctx, body, headers{version: c.version, method: "notifications/initialized", legacy: true})
}

// call sends one request in the server's era. meta goes into _meta next
// to the protocol fields; ph are the x-mcp-header values.
func (c *Client) call(ctx context.Context, method string, params map[string]any, meta map[string]any, name string, ph map[string]string) (json.RawMessage, error) {
	for attempt := 0; ; attempt++ {
		t, era, version, err := c.ensure(ctx)
		if err != nil {
			return nil, err
		}
		p := params
		h := headers{version: version, method: method, legacy: era == eraLegacy}
		if era == eraModern {
			p = modernParams(params, meta)
			h.name, h.params = name, ph
		} else if len(meta) > 0 {
			p = withMeta(params, meta)
		}
		id := c.id()
		body, err := request(id, method, p)
		if err != nil {
			return nil, err
		}
		raw, err := t.call(ctx, id, body, h)
		if errors.Is(err, errSessionExpired) && attempt == 0 {
			// A 404 means the server never saw the request, so it is safe
			// to send again on a new session.
			if err := c.rehandshake(ctx, t); err != nil {
				return nil, err
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		return raw, checkResultType(raw)
	}
}

// ensure returns a working transport, restarting a stdio server that died.
// The protocol is stateless, so a fresh process can take the next call;
// the call that was in flight when it died is not sent again.
func (c *Client) ensure(ctx context.Context) (transport, era, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, 0, "", errors.New("the client is closed")
	}
	if s, ok := c.t.(*stdio); ok && !s.alive() {
		if c.restarts >= maxRestarts {
			return nil, 0, "", fmt.Errorf("the server died and was restarted %d times already: %w", maxRestarts, s.dead)
		}
		c.restarts++
		c.cfg.Warn(fmt.Sprintf("restarting the server (%d of %d): %v", c.restarts, maxRestarts, s.dead))
		if err := c.open(ctx); err != nil {
			return nil, 0, "", fmt.Errorf("restart: %w", err)
		}
	}
	return c.t, c.era, c.version, nil
}

func (c *Client) rehandshake(ctx context.Context, stale transport) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.t != stale {
		return nil // another call already did it
	}
	if ht, ok := c.t.(*httpTransport); ok {
		ht.mu.Lock()
		ht.session = ""
		ht.mu.Unlock()
	}
	return c.handshake(ctx)
}

func (c *Client) id() int64 { return c.nextID.Add(1) }

// modernParams adds the per-request fields every modern request carries.
func modernParams(params, meta map[string]any) map[string]any {
	m := map[string]any{
		"io.modelcontextprotocol/protocolVersion":    ModernVersion,
		"io.modelcontextprotocol/clientInfo":         map[string]string{"name": clientName, "version": clientVersion},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
	for k, v := range meta {
		m[k] = v
	}
	return withMeta(params, m)
}

func withMeta(params, meta map[string]any) map[string]any {
	out := make(map[string]any, len(params)+1)
	for k, v := range params {
		out[k] = v
	}
	out["_meta"] = meta
	return out
}

// ErrInputRequired means the server wanted the user to supply something
// mid-call (elicitation). WAYNE declares no such capability, so a
// compliant server should not ask.
var ErrInputRequired = errors.New("the server asked for user input during the call, which WAYNE does not support")

func checkResultType(raw json.RawMessage) error {
	var r struct {
		ResultType string `json:"resultType"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("the result is not a JSON object: %w", err)
	}
	switch r.ResultType {
	case "", "complete": // absent means complete, for legacy servers
		return nil
	case "input_required":
		return ErrInputRequired
	}
	return fmt.Errorf("the result has unknown resultType %q", r.ResultType)
}

// baseEnv is what a subprocess server gets: the variables a program needs
// to run, plus the configured ones. Everything else in WAYNE's environment
// stays out, model API keys included.
func baseEnv(extra map[string]string) []string {
	var env []string
	for _, k := range []string{"HOME", "LOGNAME", "PATH", "SHELL", "TERM", "USER", "TMPDIR", "LANG", "SYSTEMROOT"} {
		if v, ok := os.LookupEnv(k); ok {
			if _, override := extra[k]; !override {
				env = append(env, k+"="+v)
			}
		}
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+extra[k])
	}
	return env
}

// sameOrigin refuses redirects to another scheme or host, which would carry
// the configured headers, API keys included, to a server you did not name.
func sameOrigin(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	if req.URL.Scheme != via[0].URL.Scheme || req.URL.Host != via[0].URL.Host {
		return fmt.Errorf("refusing a redirect to another origin (%s)", req.URL.Host)
	}
	return nil
}
