package mcp

import (
	"strings"
	"testing"
)

func TestParseConfig(t *testing.T) {
	env := map[string]string{"GITHUB_TOKEN": "ghp_1", "EMPTY": ""}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	cfgs, err := ParseConfig([]byte(`{"mcpServers": {
		"z-docs": {"type": "http", "url": "https://docs.example/mcp", "headers": {"Authorization": "Bearer ${GITHUB_TOKEN}"}, "trust": true, "tools": ["search"]},
		"github": {"command": "gh-mcp", "args": ["stdio", "--host=${GH_HOST:-github.com}"], "env": {"GITHUB_TOKEN": "${GITHUB_TOKEN}", "X": "${EMPTY:-fallback}"}}
	}}`), lookup)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfgs) != 2 || cfgs[0].Name != "github" || cfgs[1].Name != "z-docs" {
		t.Fatalf("not sorted by name: %+v", cfgs)
	}
	gh, docs := cfgs[0], cfgs[1]
	if gh.Args[1] != "--host=github.com" || gh.Env["GITHUB_TOKEN"] != "ghp_1" || gh.Env["X"] != "fallback" {
		t.Errorf("github: %+v", gh)
	}
	if docs.Headers["Authorization"] != "Bearer ghp_1" || !docs.Trust || docs.Tools[0] != "search" {
		t.Errorf("docs: %+v", docs)
	}
}

func TestParseConfigErrors(t *testing.T) {
	none := func(string) (string, bool) { return "", false }
	for _, tc := range []struct{ json, want string }{
		{`{"mcpServers": {"a": {"url": "https://x", "headers": {"Authorization": "Bearer ${TOKEN}"}}}}`, "TOKEN is not set"},
		{`{"mcpServers": {"a": {"type": "sse", "url": "https://x/sse"}}}`, "deprecated"},
		{`{"mcpServers": {"a": {"command": "x", "url": "https://x"}}}`, "either command or url"},
		{`{"mcpServers": {"a": {"type": "stdio", "url": "https://x"}}}`, "does not match"},
		{`{"mcpServers": {"a": {"command": "x", "autoApprove": true}}}`, "unknown field"},
	} {
		_, err := ParseConfig([]byte(tc.json), none)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.json, err, tc.want)
		}
	}
}
