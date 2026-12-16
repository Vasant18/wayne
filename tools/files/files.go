// Package files gives an agent read and write access to one directory and
// nothing outside it.
//
// Every path goes through os.Root, which refuses "..", absolute paths and
// symlinks that point out of the directory. The check happens inside the
// open call itself, so there is no gap between "is this path safe?" and
// "open it" for a symlink swap to slip into.
package files

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Vasant18/wayne/tool"
)

// Workspace is one directory the agent may use.
type Workspace struct {
	root *os.Root
	dir  string
}

// Open returns a Workspace rooted at dir.
func Open(dir string) (*Workspace, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	return &Workspace{root: root, dir: abs}, nil
}

// Close releases the directory handle.
func (w *Workspace) Close() error { return w.root.Close() }

// Dir is the absolute path of the workspace.
func (w *Workspace) Dir() string { return w.dir }

// ReadTools are list_dir, read_file and search. They change nothing.
func (w *Workspace) ReadTools() []tool.Tool {
	return []tool.Tool{w.listDir(), w.readFile(), w.search()}
}

// WriteTool is write_file. It needs approval on every call.
func (w *Workspace) WriteTool() tool.Tool { return w.writeFile() }

// ChangeTools are write_file, delete_file and move_file. Each needs
// approval on every call.
func (w *Workspace) ChangeTools() []tool.Tool {
	return []tool.Tool{w.writeFile(), w.deleteFile(), w.moveFile()}
}

// clean turns a model-supplied path into a slash-separated path relative to
// the root. os.Root would refuse an escape anyway; this just gives the
// model an error message it can act on.
func clean(p string) (string, error) {
	if p == "" {
		return ".", nil
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("%q is absolute: use a path relative to the workspace", p)
	}
	c := path.Clean(filepath.ToSlash(p))
	if !fs.ValidPath(c) {
		return "", fmt.Errorf("%q leaves the workspace", p)
	}
	return c, nil
}

// skipDirs are never walked by search: they are big and rarely what the
// model is looking for.
var skipDirs = []string{".git", "node_modules", "vendor", ".venv"}

const maxListEntries = 500

type listInput struct {
	Path string `json:"path,omitempty" desc:"Directory relative to the workspace. Default: the workspace itself."`
}

func (w *Workspace) listDir() tool.Tool {
	return tool.New("list_dir", "List a directory. Directories end in /.", func(_ context.Context, in listInput) (string, error) {
		p, err := clean(in.Path)
		if err != nil {
			return "", err
		}
		entries, err := fs.ReadDir(w.root.FS(), p)
		if err != nil {
			return "", relErr(err)
		}
		var b strings.Builder
		for i, e := range entries {
			if i == maxListEntries {
				fmt.Fprintf(&b, "... and %d more\n", len(entries)-i)
				break
			}
			if e.IsDir() {
				fmt.Fprintf(&b, "%s/\n", e.Name())
				continue
			}
			size := int64(-1)
			if info, err := e.Info(); err == nil {
				size = info.Size()
			}
			fmt.Fprintf(&b, "%s  (%d bytes)\n", e.Name(), size)
		}
		if b.Len() == 0 {
			return "(empty directory)", nil
		}
		return b.String(), nil
	}, tool.ReadOnly())
}

type readInput struct {
	Path   string `json:"path" desc:"File relative to the workspace."`
	Offset int    `json:"offset,omitempty" desc:"First line to return, starting at 1."`
	Limit  int    `json:"limit,omitempty" desc:"How many lines to return. Default 400."`
}

const defaultReadLines = 400

func (w *Workspace) readFile() tool.Tool {
	return tool.New("read_file", "Read a text file. Lines are numbered so you can ask for a range.", func(_ context.Context, in readInput) (string, error) {
		p, err := clean(in.Path)
		if err != nil {
			return "", err
		}
		f, err := w.root.Open(p)
		if err != nil {
			return "", relErr(err)
		}
		defer f.Close()
		br := bufio.NewReader(f)
		if head, _ := br.Peek(8000); bytes.IndexByte(head, 0) >= 0 {
			return "", fmt.Errorf("%s looks like a binary file", p)
		}
		offset, limit := max(in.Offset, 1), in.Limit
		if limit <= 0 {
			limit = defaultReadLines
		}
		var b strings.Builder
		n, more := 0, false
		sc := bufio.NewScanner(br)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			n++
			if n < offset {
				continue
			}
			if n >= offset+limit {
				more = true
				break
			}
			fmt.Fprintf(&b, "%6d\t%s\n", n, sc.Text())
		}
		if err := sc.Err(); err != nil {
			return "", err
		}
		if more {
			fmt.Fprintf(&b, "[more lines after %d: read again with offset %d]\n", offset+limit-1, offset+limit)
		}
		if b.Len() == 0 {
			return fmt.Sprintf("(no lines at offset %d; the file has %d)", offset, n), nil
		}
		return b.String(), nil
	}, tool.ReadOnly())
}

type searchInput struct {
	Pattern    string `json:"pattern" desc:"Go regular expression (RE2), matched against each line."`
	Path       string `json:"path,omitempty" desc:"Directory to search. Default: the whole workspace."`
	MaxResults int    `json:"max_results,omitempty" desc:"Stop after this many matches. Default 50."`
}

func (w *Workspace) search() tool.Tool {
	return tool.New("search", "Search text files for a regular expression. Returns path:line: text.", func(ctx context.Context, in searchInput) (string, error) {
		// RE2 runs in linear time, so a model-written pattern cannot hang
		// the tool the way a backtracking regex engine can.
		re, err := regexp.Compile(in.Pattern)
		if err != nil {
			return "", err
		}
		p, err := clean(in.Path)
		if err != nil {
			return "", err
		}
		limit := in.MaxResults
		if limit <= 0 {
			limit = 50
		}
		fsys := w.root.FS()
		var hits []string
		errDone := errors.New("done")
		err = fs.WalkDir(fsys, p, func(name string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil // unreadable entries are skipped, not fatal
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if d.IsDir() {
				if name != p && slices.Contains(skipDirs, d.Name()) {
					return fs.SkipDir
				}
				return nil
			}
			if !d.Type().IsRegular() {
				return nil
			}
			found, err := grep(fsys, name, re, limit-len(hits))
			if err == nil {
				hits = append(hits, found...)
			}
			if len(hits) >= limit {
				return errDone
			}
			return nil
		})
		if err != nil && !errors.Is(err, errDone) {
			return "", relErr(err)
		}
		if len(hits) == 0 {
			return "no matches", nil
		}
		out := strings.Join(hits, "\n")
		if len(hits) >= limit {
			out += fmt.Sprintf("\n[stopped at %d matches]", limit)
		}
		return out, nil
	}, tool.ReadOnly())
}

func grep(fsys fs.FS, name string, re *regexp.Regexp, limit int) ([]string, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	if head, _ := br.Peek(8000); bytes.IndexByte(head, 0) >= 0 {
		return nil, nil
	}
	var hits []string
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for n := 1; sc.Scan() && len(hits) < limit; n++ {
		if line := sc.Text(); re.MatchString(line) {
			hits = append(hits, fmt.Sprintf("%s:%d: %s", name, n, strings.TrimSpace(line)))
		}
	}
	return hits, nil
}

type writeInput struct {
	Path    string `json:"path" desc:"File relative to the workspace. Parent directories are created."`
	Content string `json:"content" desc:"The full new content of the file."`
}

func (w *Workspace) writeFile() tool.Tool {
	return tool.New("write_file", "Create or replace a file with new content.", func(_ context.Context, in writeInput) (string, error) {
		p, err := clean(in.Path)
		if err != nil {
			return "", err
		}
		if p == "." {
			return "", errors.New("path must name a file")
		}
		if dir := path.Dir(p); dir != "." {
			if err := w.root.MkdirAll(dir, 0o755); err != nil {
				return "", relErr(err)
			}
		}
		if err := w.atomicWrite(p, []byte(in.Content)); err != nil {
			return "", relErr(err)
		}
		return fmt.Sprintf("wrote %d bytes to %s", len(in.Content), p), nil
	}, tool.NeedsApproval(), tool.Idempotent()) // the whole file is replaced, so writing twice ends the same
}

type deleteInput struct {
	Path string `json:"path" desc:"File or directory relative to the workspace. A directory is deleted with everything in it."`
}

func (w *Workspace) deleteFile() tool.Tool {
	return tool.New("delete_file", "Delete a file, or a directory and everything in it.", func(_ context.Context, in deleteInput) (string, error) {
		p, err := clean(in.Path)
		if err != nil {
			return "", err
		}
		if p == "." {
			return "", errors.New("will not delete the whole workspace")
		}
		// A symlink is removed itself; what it points to is left alone.
		info, err := w.root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Sprintf("%s does not exist", p), nil
		}
		if err != nil {
			return "", relErr(err)
		}
		if err := w.root.RemoveAll(p); err != nil {
			return "", relErr(err)
		}
		if info.IsDir() {
			return fmt.Sprintf("deleted the directory %s", p), nil
		}
		return fmt.Sprintf("deleted %s", p), nil
	}, tool.NeedsApproval(), tool.Idempotent()) // deleting twice ends the same
}

type moveInput struct {
	From string `json:"from" desc:"File or directory relative to the workspace."`
	To   string `json:"to" desc:"New path relative to the workspace. It must not exist; parent directories are created."`
}

func (w *Workspace) moveFile() tool.Tool {
	return tool.New("move_file", "Move or rename a file or directory.", func(_ context.Context, in moveInput) (string, error) {
		from, err := clean(in.From)
		if err != nil {
			return "", err
		}
		to, err := clean(in.To)
		if err != nil {
			return "", err
		}
		if from == "." || to == "." {
			return "", errors.New("will not move the whole workspace")
		}
		if _, err := w.root.Lstat(from); err != nil {
			return "", relErr(err)
		}
		// Rename would replace an existing file without a word.
		if _, err := w.root.Lstat(to); err == nil {
			return "", fmt.Errorf("%s already exists", to)
		}
		if dir := path.Dir(to); dir != "." {
			if err := w.root.MkdirAll(dir, 0o755); err != nil {
				return "", relErr(err)
			}
		}
		if err := w.root.Rename(from, to); err != nil {
			return "", relErr(err)
		}
		return fmt.Sprintf("moved %s to %s", from, to), nil
	}, tool.NeedsApproval())
}

// atomicWrite writes to a temp file, then renames it over p: a crash or a
// full disk leaves the old file intact, never a half-written one.
//
// The temp name is random and opened with O_EXCL, which fails on any
// existing path, symlinks included. A fixed name could be planted as a
// symlink beforehand, sending approved content to some other file.
func (w *Workspace) atomicWrite(p string, data []byte) error {
	tmp := fmt.Sprintf("%s.wayne-%s.tmp", p, rand.Text()[:12])
	f, err := w.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = w.root.Remove(tmp)
		return err
	}
	// Rename replaces p itself. If p is a symlink, the link is replaced by
	// the new file; whatever it pointed to is left alone.
	if err := w.root.Rename(tmp, p); err != nil {
		_ = w.root.Remove(tmp)
		return err
	}
	return nil
}

// relErr strips the absolute workspace path out of OS errors, so the model
// keeps thinking in relative paths.
func relErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %v", pe.Path, pe.Err)
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return fmt.Errorf("%s: %v", le.New, le.Err)
	}
	if errors.Is(err, io.EOF) {
		return errors.New("unexpected end of file")
	}
	return err
}
