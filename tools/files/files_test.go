package files

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vasant18/wayne/tool"
)

func workspace(t *testing.T) (*Workspace, string) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("main.go", "package main\n\nfunc main() {\n\tprintln(\"hi\")\n}\n")
	write("docs/notes.md", "# Notes\nTODO: write more\n")
	write(".git/config", "TODO: never searched\n")
	write("blob.bin", "abc\x00def TODO")
	w, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	return w, dir
}

func call(t *testing.T, tl tool.Tool, input any) (string, error) {
	t.Helper()
	raw, _ := json.Marshal(input)
	return tl.Run(context.Background(), raw)
}

func byName(tools []tool.Tool, name string) tool.Tool {
	for _, t := range tools {
		if t.Info().Name == name {
			return t
		}
	}
	return nil
}

func TestEscapesAreRefused(t *testing.T) {
	w, dir := workspace(t)
	outside := filepath.Join(filepath.Dir(dir), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(outside) })
	if err := os.Symlink(outside, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(dir), filepath.Join(dir, "up")); err != nil {
		t.Fatal(err)
	}

	read := byName(w.ReadTools(), "read_file")
	for _, p := range []string{"../secret.txt", outside, "link.txt", "up/secret.txt", "docs/../../secret.txt"} {
		out, err := call(t, read, map[string]string{"path": p})
		if err == nil || strings.Contains(out, "secret") {
			t.Errorf("read %q escaped the workspace: %q %v", p, out, err)
		}
	}
	for _, p := range []string{"../evil.txt", "up/evil.txt"} {
		if _, err := call(t, w.WriteTool(), map[string]string{"path": p, "content": "x"}); err == nil {
			t.Errorf("write %q escaped the workspace", p)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "evil.txt")); err == nil {
		t.Error("a file was written outside the workspace")
	}
}

func TestReadFile(t *testing.T) {
	w, _ := workspace(t)
	read := byName(w.ReadTools(), "read_file")

	out, err := call(t, read, map[string]any{"path": "main.go", "offset": 3, "limit": 2})
	if err != nil {
		t.Fatal(err)
	}
	want := "     3\tfunc main() {\n     4\t\tprintln(\"hi\")\n[more lines after 4: read again with offset 5]\n"
	if out != want {
		t.Errorf("got %q\nwant %q", out, want)
	}
	if _, err := call(t, read, map[string]any{"path": "blob.bin"}); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Errorf("binary file: %v", err)
	}
	if _, err := call(t, read, map[string]any{"path": "nope.go"}); err == nil || strings.Contains(err.Error(), w.Dir()) {
		t.Errorf("missing file error should be relative: %v", err)
	}
}

func TestListDir(t *testing.T) {
	w, _ := workspace(t)
	out, err := call(t, byName(w.ReadTools(), "list_dir"), map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{".git/", "docs/", "main.go  (", "blob.bin  ("} {
		if !strings.Contains(out, want) {
			t.Errorf("listing has no %q:\n%s", want, out)
		}
	}
}

func TestSearch(t *testing.T) {
	w, _ := workspace(t)
	search := byName(w.ReadTools(), "search")
	out, err := call(t, search, map[string]any{"pattern": "TODO"})
	if err != nil {
		t.Fatal(err)
	}
	if out != "docs/notes.md:2: TODO: write more" {
		t.Errorf("got %q (.git and binary files must be skipped)", out)
	}
	if _, err := call(t, search, map[string]any{"pattern": "("}); err == nil {
		t.Error("bad regex accepted")
	}
}

func TestWriteFile(t *testing.T) {
	w, dir := workspace(t)
	write := w.WriteTool()
	if info := write.Info(); !info.NeedsApproval || info.ReadOnly {
		t.Errorf("write_file must need approval and not be read-only: %+v", info)
	}
	out, err := call(t, write, map[string]string{"path": "new/deep/file.txt", "content": "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if out != "wrote 5 bytes to new/deep/file.txt" {
		t.Errorf("got %q", out)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "new/deep/file.txt"))
	if string(got) != "hello" {
		t.Errorf("file holds %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "new/deep/*.tmp")); len(left) > 0 {
		t.Errorf("temp files left behind: %v", left)
	}
}

func TestWriteOverSymlinkReplacesTheLink(t *testing.T) {
	w, dir := workspace(t)
	if err := os.Symlink("main.go", filepath.Join(dir, "alias.go")); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, w.WriteTool(), map[string]string{"path": "alias.go", "content": "new"}); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Lstat(filepath.Join(dir, "alias.go"))
	if info.Mode()&os.ModeSymlink != 0 {
		t.Error("alias.go is still a symlink")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "main.go")); !strings.HasPrefix(string(got), "package main") {
		t.Errorf("the symlink target was overwritten: %q", got)
	}
}
