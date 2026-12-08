package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// httpTransport speaks Streamable HTTP: every message is its own POST, and
// the answer is either one JSON object or an SSE stream for that request.
type httpTransport struct {
	url     string
	headers map[string]string
	client  *http.Client

	mu      sync.Mutex
	session string // Mcp-Session-Id, legacy revisions only
}

// HTTPError is a non-2xx answer. RPC is set when the body held a JSON-RPC
// error, which is how a modern server explains a 400.
type HTTPError struct {
	Status int
	RPC    *RPCError
	Body   string
}

func (e *HTTPError) Error() string {
	switch {
	case e.Status == http.StatusUnauthorized || e.Status == http.StatusForbidden:
		return fmt.Sprintf("HTTP %d: the server wants credentials; set them in the server's headers (OAuth sign-in is not supported)", e.Status)
	case e.RPC != nil:
		return fmt.Sprintf("HTTP %d: %s", e.Status, e.RPC)
	case e.Body != "":
		return fmt.Sprintf("HTTP %d: %s", e.Status, e.Body)
	}
	return fmt.Sprintf("HTTP %d", e.Status)
}

func (e *HTTPError) Unwrap() error {
	if e.RPC == nil {
		return nil
	}
	return e.RPC
}

func (t *httpTransport) call(ctx context.Context, id int64, body []byte, h headers) (json.RawMessage, error) {
	resp, err := t.post(ctx, body, h)
	if err != nil {
		if h.legacy && ctx.Err() != nil {
			// Legacy servers do not treat a disconnect as a cancel.
			t.cancelLegacy(id, h)
		}
		return nil, err
	}
	defer resp.Body.Close()
	if h.method == "initialize" {
		t.mu.Lock()
		t.session = resp.Header.Get("Mcp-Session-Id")
		t.mu.Unlock()
	}
	if resp.StatusCode == http.StatusNotFound && h.legacy && t.sessionID() != "" {
		return nil, errSessionExpired
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, statusError(resp)
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch ct {
	case "application/json":
		raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxMessage)+1))
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrUnknownOutcome, cleanErr(err))
		}
		if len(raw) > maxMessage {
			return nil, fmt.Errorf("the server sent a message over %d bytes", maxMessage)
		}
		var m message
		if err := json.Unmarshal(raw, &m); err != nil || !m.isResponse() {
			return nil, fmt.Errorf("the server answered with something that is not a JSON-RPC response: %.120q", raw)
		}
		return result(&m)
	case "text/event-stream":
		return t.readStream(ctx, resp.Body, id, h)
	}
	return nil, fmt.Errorf("the server answered with Content-Type %q", resp.Header.Get("Content-Type"))
}

// readStream reads SSE events until the response to id arrives. Earlier
// events are notifications about this request, or, from a legacy server,
// requests of its own, which are answered.
func (t *httpTransport) readStream(ctx context.Context, body io.Reader, id int64, h headers) (json.RawMessage, error) {
	// One event is capped like one message; the whole stream at a few
	// times that, so endless notifications cannot keep a call alive on
	// bandwidth alone.
	limit := int64(4 * maxMessage)
	lr := &io.LimitedReader{R: body, N: limit}
	r := bufio.NewReaderSize(lr, 64<<10)
	var data []string
	size := 0
	for {
		line, err := readLine(r, maxMessage)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if lr.N <= 0 {
				return nil, fmt.Errorf("%w: the response stream passed %d bytes", ErrUnknownOutcome, limit)
			}
			return nil, fmt.Errorf("%w: the response stream ended early (%v)", ErrUnknownOutcome, cleanErr(err))
		}
		line = bytes.TrimRight(line, "\r\n")
		switch {
		case len(line) == 0:
			if len(data) == 0 {
				continue
			}
			var m message
			err := json.Unmarshal([]byte(strings.Join(data, "\n")), &m)
			data, size = data[:0], 0
			if err != nil {
				continue
			}
			switch {
			case m.isResponse() && string(m.ID) == strconv.FormatInt(id, 10):
				return result(&m)
			case m.isRequest():
				t.answer(&m, h)
			}
		case bytes.HasPrefix(line, []byte("data:")):
			d := line[len("data:"):]
			d = bytes.TrimPrefix(d, []byte(" "))
			if size += len(d) + 1; size > maxMessage {
				return nil, fmt.Errorf("%w: the server sent an event over %d bytes", ErrUnknownOutcome, maxMessage)
			}
			data = append(data, string(d))
		}
		// "event:", "id:", "retry:" and ":" comments carry nothing WAYNE needs.
	}
}

// answer replies to a request a legacy server sent on a response stream.
func (t *httpTransport) answer(req *message, h headers) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if resp, err := t.post(ctx, reply(req), h); err == nil {
		resp.Body.Close()
	}
}

func (t *httpTransport) cancelLegacy(id int64, h headers) {
	body, err := notification("notifications/cancelled", map[string]any{"requestId": id, "reason": "the client stopped waiting"})
	if err != nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = t.notify(ctx, body, h)
	}()
}

func (t *httpTransport) notify(ctx context.Context, body []byte, h headers) error {
	resp, err := t.post(ctx, body, h)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return statusError(resp)
	}
	return nil
}

func (t *httpTransport) post(ctx context.Context, body []byte, h headers) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(body))
	if err != nil {
		return nil, cleanErr(err)
	}
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	// Protocol headers go last, so a configured header cannot replace them.
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if h.version != "" {
		req.Header.Set("MCP-Protocol-Version", h.version)
	}
	if h.legacy {
		if s := t.sessionID(); s != "" {
			req.Header.Set("Mcp-Session-Id", s)
		}
	} else if h.method != "" {
		req.Header.Set("Mcp-Method", h.method)
		if h.name != "" {
			req.Header.Set("Mcp-Name", headerValue(h.name))
		}
		for name, v := range h.params {
			req.Header.Set("Mcp-Param-"+name, headerValue(v))
		}
	}
	resp, err := t.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return nil, cleanErr(err) // never sent, so nothing happened
		}
		return nil, fmt.Errorf("%w: %w", ErrUnknownOutcome, cleanErr(err))
	}
	return resp, nil
}

func (t *httpTransport) sessionID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.session
}

// close ends a legacy session. Modern revisions have no session to end.
func (t *httpTransport) close() error {
	s := t.sessionID()
	if s == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.url, nil)
	if err != nil {
		return nil
	}
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Mcp-Session-Id", s)
	if resp, err := t.client.Do(req); err == nil {
		resp.Body.Close()
	}
	return nil
}

func statusError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := &HTTPError{Status: resp.StatusCode}
	var m message
	if json.Unmarshal(raw, &m) == nil && m.Error != nil {
		e.RPC = m.Error
	} else {
		e.Body = strings.Join(strings.Fields(string(raw)), " ")
		if len(e.Body) > 300 {
			e.Body = e.Body[:300] + "…"
		}
	}
	return e
}

func result(m *message) (json.RawMessage, error) {
	if m.Error != nil {
		return nil, m.Error
	}
	return m.Result, nil
}

// cleanErr drops the request URL that net/http puts in its errors: a
// server URL can carry a token in its query string.
func cleanErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// headerValue encodes a value for an Mcp-Name or Mcp-Param-* header. Plain
// printable ASCII goes as is; anything else, or anything that looks like
// the encoded form, is sent as =?base64?...?=.
func headerValue(v string) string {
	plain := v == strings.TrimSpace(v) && !(strings.HasPrefix(v, "=?base64?") && strings.HasSuffix(v, "?="))
	for i := 0; plain && i < len(v); i++ {
		c := v[i]
		plain = c == '\t' || (c >= 0x20 && c <= 0x7e)
	}
	if plain {
		return v
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(v)) + "?="
}
