package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
)

// LoadConfig reads servers from a JSON file in the "mcpServers" shape other
// MCP clients use, plus two WAYNE fields, trust and tools:
//
//	{"mcpServers": {
//	  "github": {"command": "github-mcp-server", "args": ["stdio"],
//	             "env": {"GITHUB_TOKEN": "${GITHUB_TOKEN}"}},
//	  "docs":   {"type": "http", "url": "https://docs.example.com/mcp",
//	             "headers": {"Authorization": "Bearer ${DOCS_TOKEN}"},
//	             "trust": true, "tools": ["search"]}
//	}}
//
// ${VAR} and ${VAR:-default} are filled in from the environment. A missing
// variable without a default is an error, not an empty string, so a token
// that is not set fails loudly instead of sending "Bearer ".
func LoadConfig(path string) ([]Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfig(data, os.LookupEnv)
}

type fileServer struct {
	Type    string            `json:"type"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
	Cwd     string            `json:"cwd"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Trust   bool              `json:"trust"`
	Tools   []string          `json:"tools"`
}

// ParseConfig is LoadConfig on bytes, with lookup in place of os.LookupEnv.
// Servers come back sorted by name, so the tool list has the same order on
// every run.
func ParseConfig(data []byte, lookup func(string) (string, bool)) ([]Config, error) {
	var file struct {
		Servers map[string]fileServer `json:"mcpServers"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("mcp config: %w", err)
	}
	names := make([]string, 0, len(file.Servers))
	for name := range file.Servers {
		names = append(names, name)
	}
	sort.Strings(names)

	var out []Config
	for _, name := range names {
		s := file.Servers[name]
		x := expander{lookup: lookup}
		cfg := Config{
			Name:    name,
			Command: x.expand(s.Command),
			Dir:     x.expand(s.Cwd),
			URL:     x.expand(s.URL),
			Trust:   s.Trust,
			Tools:   s.Tools,
		}
		for _, a := range s.Args {
			cfg.Args = append(cfg.Args, x.expand(a))
		}
		cfg.Env = x.expandMap(s.Env)
		cfg.Headers = x.expandMap(s.Headers)
		if x.err != nil {
			return nil, fmt.Errorf("mcp config: server %q: %w", name, x.err)
		}
		switch s.Type {
		case "", "stdio", "http", "streamable-http":
		case "sse":
			return nil, fmt.Errorf("mcp config: server %q: the HTTP+SSE transport is deprecated and not supported; use its Streamable HTTP endpoint", name)
		default:
			return nil, fmt.Errorf("mcp config: server %q: unknown type %q", name, s.Type)
		}
		if (cfg.Command == "") == (cfg.URL == "") {
			return nil, fmt.Errorf("mcp config: server %q: set either command or url", name)
		}
		if s.Type == "stdio" && cfg.Command == "" || (s.Type == "http" || s.Type == "streamable-http") && cfg.URL == "" {
			return nil, fmt.Errorf("mcp config: server %q: type %s does not match the fields set", name, s.Type)
		}
		out = append(out, cfg)
	}
	return out, nil
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

type expander struct {
	lookup func(string) (string, bool)
	err    error
}

func (x *expander) expand(s string) string {
	return envRef.ReplaceAllStringFunc(s, func(ref string) string {
		m := envRef.FindStringSubmatch(ref)
		if v, ok := x.lookup(m[1]); ok && v != "" {
			return v
		}
		if m[2] != "" {
			return m[3]
		}
		if x.err == nil {
			x.err = fmt.Errorf("environment variable %s is not set", m[1])
		}
		return ""
	})
}

func (x *expander) expandMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = x.expand(v)
	}
	return out
}
