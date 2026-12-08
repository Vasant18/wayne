package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Vasant18/wayne/tool"
)

// wireTool is a tool as tools/list describes it.
type wireTool struct {
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations struct {
		ReadOnlyHint   bool `json:"readOnlyHint"`
		IdempotentHint bool `json:"idempotentHint"`
	} `json:"annotations"`
}

const (
	maxTools       = 1000
	maxSchema      = 64 << 10
	maxDescription = 4 << 10
	maxToolName    = 64 // what the Claude API accepts
)

func (c *Client) listTools(ctx context.Context) ([]wireTool, error) {
	var all []wireTool
	cursor := ""
	for range maxPages {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.call(ctx, "tools/list", params, nil, "", nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Tools      []wireTool `json:"tools"`
			NextCursor string     `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Tools...)
		if len(all) > maxTools {
			return nil, fmt.Errorf("the server lists more than %d tools", maxTools)
		}
		if page.NextCursor == "" {
			return all, nil
		}
		cursor = page.NextCursor
	}
	return nil, fmt.Errorf("tools/list did not end after %d pages", maxPages)
}

// buildTools turns the listed tools into WAYNE tools. One bad tool is
// skipped with a warning; it does not cost the server its other tools.
func (c *Client) buildTools(wire []wireTool) []tool.Tool {
	var out []tool.Tool
	used, seen := map[string]bool{}, map[string]bool{}
	for _, w := range wire {
		if len(c.cfg.Tools) > 0 && !slices.Contains(c.cfg.Tools, w.Name) {
			continue
		}
		if seen[w.Name] {
			c.cfg.Warn(fmt.Sprintf("skipped tool %q: the server lists it twice", w.Name))
			continue
		}
		seen[w.Name] = true
		rt, err := c.newTool(w, used)
		if err != nil {
			c.cfg.Warn(fmt.Sprintf("skipped tool %q: %v", w.Name, err))
			continue
		}
		out = append(out, rt)
	}
	for _, name := range c.cfg.Tools {
		if !slices.ContainsFunc(wire, func(w wireTool) bool { return w.Name == name }) {
			c.cfg.Warn(fmt.Sprintf("tool %q is in the allowlist but the server does not have it", name))
		}
	}
	return out
}

func (c *Client) newTool(w wireTool, used map[string]bool) (*remoteTool, error) {
	if w.Name == "" {
		return nil, errors.New("it has no name")
	}
	if len(w.InputSchema) > maxSchema {
		return nil, fmt.Errorf("its input schema is over %d bytes", maxSchema)
	}
	var schema map[string]any
	dec := json.NewDecoder(bytes.NewReader(w.InputSchema))
	dec.UseNumber()
	if err := dec.Decode(&schema); err != nil || schema == nil {
		return nil, errors.New("its input schema is not a JSON object")
	}
	// Model APIs want an object schema at the top. A missing type is
	// common and means the same thing.
	switch schema["type"] {
	case nil:
		schema["type"] = "object"
	case "object":
	default:
		return nil, fmt.Errorf("its input schema has type %v; tool input must be an object", schema["type"])
	}
	var ph []paramHeader
	if c.cfg.URL != "" {
		var err error
		if ph, err = paramHeaders(schema); err != nil {
			return nil, err
		}
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}

	desc := w.Description
	if desc == "" {
		desc = w.Title
	}
	if len(desc) > maxDescription {
		cut := maxDescription
		for cut > 0 && !utf8.RuneStart(desc[cut]) {
			cut--
		}
		desc = desc[:cut] + "…"
	}
	name, ok := localName(c.cfg.Name, w.Name, used)
	if !ok {
		return nil, errors.New("the server lists this name twice")
	}
	info := tool.Info{
		Name:        name,
		Description: desc,
		Schema:      raw,
		// Untrusted, every call asks; trusted, only what is not read-only.
		NeedsApproval: !(c.cfg.Trust && w.Annotations.ReadOnlyHint),
		ReadOnly:      c.cfg.Trust && w.Annotations.ReadOnlyHint,
		Idempotent:    c.cfg.Trust && w.Annotations.IdempotentHint,
	}
	return &remoteTool{c: c, info: info, remote: w.Name, headers: ph}, nil
}

// localName is server + "__" + the tool name, cut down to the characters
// and length model APIs accept. A name that had to be shortened, or that
// collides with an earlier one, gets a hash of the original as a suffix.
func localName(server, remote string, used map[string]bool) (string, bool) {
	var b strings.Builder
	b.WriteString(server + "__")
	for _, r := range remote {
		if r < 128 && (r == '_' || r == '-' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	name := b.String()
	if len(name) > maxToolName || used[name] {
		sum := sha256.Sum256([]byte(remote))
		suffix := "_" + hex.EncodeToString(sum[:4])
		name = name[:min(len(name), maxToolName-len(suffix))] + suffix
	}
	if used[name] {
		return "", false // the server lists the same name twice
	}
	used[name] = true
	return name, true
}

// remoteTool runs a tool on the server.
type remoteTool struct {
	c       *Client
	info    tool.Info
	remote  string
	headers []paramHeader
}

func (t *remoteTool) Info() tool.Info { return t.info }

func (t *remoteTool) Run(ctx context.Context, input json.RawMessage) (string, error) {
	if len(bytes.TrimSpace(input)) == 0 {
		input = json.RawMessage("{}")
	}
	var args map[string]any
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.UseNumber()
	if err := dec.Decode(&args); err != nil || args == nil {
		return "", &tool.InputError{Err: errors.New("input must be a JSON object")}
	}
	ph := map[string]string{}
	for _, h := range t.headers {
		if v, ok := h.value(args); ok {
			ph[h.name] = v
		}
	}
	var meta map[string]any
	if key := tool.CallKey(ctx); key != "" {
		meta = map[string]any{callKeyMeta: key}
	}
	params := map[string]any{"name": t.remote, "arguments": input}
	raw, err := t.c.call(ctx, "tools/call", params, meta, t.remote, ph)
	if err != nil {
		return "", fmt.Errorf("mcp %s: %w", t.c.cfg.Name, err)
	}
	var res callResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("mcp %s: the result does not parse: %w", t.c.cfg.Name, err)
	}
	text := res.text()
	if res.IsError {
		if text == "" {
			text = "the tool reported an error"
		}
		return "", errors.New(text)
	}
	return text, nil
}

type callResult struct {
	Content           []content       `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent"`
	IsError           bool            `json:"isError"`
}

type content struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Data        string `json:"data"`
	MimeType    string `json:"mimeType"`
	URI         string `json:"uri"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Resource    struct {
		URI      string  `json:"uri"`
		MimeType string  `json:"mimeType"`
		Text     *string `json:"text"`
		Blob     string  `json:"blob"`
	} `json:"resource"`
}

// text renders the result for the model. Tool results in WAYNE are text,
// so images, audio and binary resources are described rather than sent.
func (r callResult) text() string {
	var parts []string
	for _, c := range r.Content {
		switch c.Type {
		case "text":
			parts = append(parts, c.Text)
		case "image", "audio":
			parts = append(parts, fmt.Sprintf("[%s content, %s, %d bytes base64, not shown]", c.Type, c.MimeType, len(c.Data)))
		case "resource_link":
			parts = append(parts, fmt.Sprintf("[resource link %q: %s %s]", c.Name, c.URI, c.MimeType))
		case "resource":
			if c.Resource.Text != nil {
				parts = append(parts, fmt.Sprintf("[resource %s]\n%s", c.Resource.URI, *c.Resource.Text))
			} else {
				parts = append(parts, fmt.Sprintf("[resource %s, %s, %d bytes base64, not shown]", c.Resource.URI, c.Resource.MimeType, len(c.Resource.Blob)))
			}
		default:
			parts = append(parts, fmt.Sprintf("[content of type %q, not shown]", c.Type))
		}
	}
	if len(parts) == 0 && len(r.StructuredContent) > 0 && string(r.StructuredContent) != "null" {
		return string(r.StructuredContent)
	}
	return strings.Join(parts, "\n")
}
