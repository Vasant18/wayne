package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// maxMessage caps one message from a server. A server that streams an
// endless line would otherwise grow the buffer until the process dies.
var maxMessage = 32 << 20

// shutdownGrace is how long a server gets to exit after its stdin closes,
// and again after SIGTERM, before it is killed.
var shutdownGrace = 2 * time.Second

// stdio runs a server as a subprocess and speaks newline-delimited
// JSON-RPC on its stdin and stdout.
type stdio struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stderr *tail
	warn   func(string)

	wmu sync.Mutex // one message per write, never interleaved

	mu      sync.Mutex
	pending map[int64]chan outcome
	dead    error         // why the connection ended; set once
	done    chan struct{} // closed when the server is gone
}

type outcome struct {
	result json.RawMessage
	err    error
}

func startStdio(command string, args []string, dir string, env []string, stderr io.Writer, warn func(string)) (*stdio, error) {
	cmd := exec.Command(command, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.WaitDelay = shutdownGrace
	// Its own process group: Ctrl-C in the terminal reaches WAYNE, which
	// then shuts the server down in order, and a kill reaches its children.
	setProcessGroup(cmd)
	t := &stdio{cmd: cmd, stderr: newTail(stderr), warn: warn, pending: map[int64]chan outcome{}, done: make(chan struct{})}
	cmd.Stderr = t.stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", command, err)
	}
	t.stdin = stdin
	go t.read(stdout)
	return t, nil
}

func (t *stdio) read(stdout io.Reader) {
	r := bufio.NewReaderSize(stdout, 64<<10)
	var cause error
	for {
		line, err := readLine(r, maxMessage)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				cause = err
				terminate(t.cmd, true)
			}
			break
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var m message
		if err := json.Unmarshal(line, &m); err != nil {
			// Servers must not print anything else on stdout, but a stray
			// log line is common and harmless to skip.
			t.warn(fmt.Sprintf("ignored a line that is not JSON-RPC: %.80q", line))
			continue
		}
		switch {
		case m.isResponse():
			t.deliver(&m)
		case m.isRequest():
			_ = t.write(reply(&m))
		}
		// Notifications (progress, log messages, list changes) are not used.
	}
	err := t.cmd.Wait()
	if cause == nil {
		cause = fmt.Errorf("the server exited (%v)", exitText(err))
	}
	if s := t.stderr.String(); s != "" {
		cause = fmt.Errorf("%w; its last stderr output: %s", cause, s)
	}

	t.mu.Lock()
	t.dead = cause
	for id, ch := range t.pending {
		ch <- outcome{err: fmt.Errorf("%w: %w", ErrUnknownOutcome, cause)}
		delete(t.pending, id)
	}
	t.mu.Unlock()
	close(t.done)
}

func (t *stdio) deliver(m *message) {
	id, err := strconv.ParseInt(string(m.ID), 10, 64)
	if err != nil {
		return
	}
	t.mu.Lock()
	ch, ok := t.pending[id]
	delete(t.pending, id)
	t.mu.Unlock()
	if !ok {
		return // a late answer to a call that was canceled
	}
	if m.Error != nil {
		ch <- outcome{err: m.Error}
		return
	}
	ch <- outcome{result: m.Result}
}

func (t *stdio) call(ctx context.Context, id int64, body []byte, _ headers) (json.RawMessage, error) {
	ch := make(chan outcome, 1)
	t.mu.Lock()
	if t.dead != nil {
		t.mu.Unlock()
		return nil, t.dead
	}
	t.pending[id] = ch
	t.mu.Unlock()

	if err := t.write(body); err != nil {
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
		// The request never reached the server. Wait briefly for the reader
		// to see the exit, which carries a better reason than EPIPE.
		select {
		case <-t.done:
			return nil, t.dead
		case <-time.After(time.Second):
			return nil, err
		}
	}
	select {
	case o := <-ch:
		return o.result, o.err
	case <-ctx.Done():
		t.mu.Lock()
		delete(t.pending, id)
		t.mu.Unlock()
		// stdio has no per-request stream to close, so the server is told.
		if n, err := notification("notifications/cancelled", map[string]any{"requestId": id, "reason": context.Cause(ctx).Error()}); err == nil {
			_ = t.write(n)
		}
		return nil, ctx.Err()
	}
}

func (t *stdio) notify(_ context.Context, body []byte, _ headers) error { return t.write(body) }

func (t *stdio) write(body []byte) error {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	_, err := t.stdin.Write(append(body, '\n'))
	return err
}

// alive reports whether the server process is still running.
func (t *stdio) alive() bool {
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

// close shuts the server down the way the spec asks: close its stdin, wait,
// then SIGTERM, then SIGKILL.
func (t *stdio) close() error {
	t.wmu.Lock()
	_ = t.stdin.Close()
	t.wmu.Unlock()
	for _, force := range []bool{false, true} {
		select {
		case <-t.done:
			return nil
		case <-time.After(shutdownGrace):
			terminate(t.cmd, force)
		}
	}
	<-t.done
	return nil
}

// readLine reads up to and including '\n', refusing lines over limit bytes.
func readLine(r *bufio.Reader, limit int) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		if len(line) > limit {
			return nil, fmt.Errorf("the server sent a message over %d bytes", limit)
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case err == nil:
			return line, nil
		case errors.Is(err, io.EOF) && len(line) > 0:
			return line, nil
		}
		return nil, err
	}
}

func exitText(err error) string {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ProcessState.String()
	}
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

// tail keeps the last few KiB written to it, for error messages, and
// copies everything to an optional writer.
type tail struct {
	mu  sync.Mutex
	buf []byte
	out io.Writer
}

const tailSize = 2 << 10

func newTail(out io.Writer) *tail { return &tail{out: out} }

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.out != nil {
		_, _ = t.out.Write(p)
	}
	t.buf = append(t.buf, p...)
	if len(t.buf) > tailSize {
		t.buf = t.buf[len(t.buf)-tailSize:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.Join(strings.Fields(string(t.buf)), " ")
}
