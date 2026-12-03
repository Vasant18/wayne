package journal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm"
)

func open(t *testing.T, path string) *File {
	t.Helper()
	j, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

func sample() []wayne.Record {
	return []wayne.Record{
		{Type: wayne.RecordStart, RunID: "run_1", Task: "line one\nline two", Messages: []llm.Message{llm.UserText("line one\nline two")}},
		{Type: wayne.RecordCallStarted, ToolUseID: "t1", Tool: "write"},
		{Type: wayne.RecordCallFinished, ToolUseID: "t1", Result: &llm.Block{Kind: llm.KindToolResult, ToolUseID: "t1", Text: "ok"}},
	}
}

func TestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.wal")
	j := open(t, path)
	for _, r := range sample() {
		if err := j.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	j.Close()

	raw, _ := os.ReadFile(path)
	if lines := strings.Count(string(raw), "\n"); lines != 3 {
		t.Errorf("want one line per record, got %d lines", lines)
	}
	recs, _ := open(t, path).Records()
	if len(recs) != 3 || recs[0].Task != "line one\nline two" || recs[2].Result.Text != "ok" {
		t.Errorf("read back %+v", recs)
	}
}

// tornAfter writes the sample records, then appends junk, the way a crash
// in the middle of a write can leave the file.
func tornAfter(t *testing.T, junk string) string {
	path := filepath.Join(t.TempDir(), "run.wal")
	j := open(t, path)
	for _, r := range sample() {
		j.Append(r)
	}
	j.Close()
	f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(junk)
	f.Close()
	return path
}

func TestTornTailIsCutOff(t *testing.T) {
	for name, junk := range map[string]string{
		"no newline":         `1234abcd {"type":"call_star`,
		"bad checksum":       "deadbeef {\"type\":\"results\"}\n",
		"zeros then newline": "\x00\x00\x00\x00\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := tornAfter(t, junk)
			j := open(t, path)
			if recs, _ := j.Records(); len(recs) != 3 {
				t.Fatalf("got %d records, want the 3 intact ones", len(recs))
			}
			// The next append must start on a clean line.
			if err := j.Append(wayne.Record{Type: wayne.RecordEnd, Status: wayne.StatusDone}); err != nil {
				t.Fatal(err)
			}
			j.Close()
			recs, _ := open(t, path).Records()
			if len(recs) != 4 || recs[3].Status != wayne.StatusDone {
				t.Errorf("after reopen: %d records", len(recs))
			}
		})
	}
}

func TestDamageBeforeTheEndIsRefused(t *testing.T) {
	path := tornAfter(t, "")
	raw, _ := os.ReadFile(path)
	lines := strings.SplitAfter(string(raw), "\n")
	lines[1] = strings.Replace(lines[1], "t1", "t9", 1) // checksum no longer matches
	os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600)

	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "line 2 is damaged") {
		t.Errorf("got %v", err)
	}
}

func TestOneProcessAtATime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run.wal")
	open(t, path)
	if j, err := Open(path); err == nil {
		j.Close()
		t.Error("a second Open of the same journal succeeded")
	}
}
