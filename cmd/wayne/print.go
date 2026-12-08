package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/term"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm"
)

// printer shows a run as it happens, one short line per event. Streamed
// text is printed as it arrives, so you can read along.
func printer(w io.Writer, verbose bool) wayne.Observer {
	streaming := false // text of the current turn is being printed live
	col := 0           // columns used on the current streamed row
	return func(e wayne.Event) {
		if e.Agent != "" && e.Type == wayne.EventDelta {
			return // a sub-agent's text is not streamed; its answer comes back as a tool result
		}
		if streaming && e.Type != wayne.EventDelta {
			fmt.Fprintln(w)
			streaming = false
		}
		if e.Agent != "" {
			agentLine(w, e, verbose)
			return
		}
		switch e.Type {
		case wayne.EventRunStart:
			if e.Resumed {
				fmt.Fprintf(w, "· resuming %s after step %d\n", e.RunID, e.Step)
			} else {
				fmt.Fprintf(w, "· %s\n", e.RunID)
			}
		case wayne.EventRecovered:
			fmt.Fprintf(w, "  ↻ %s %s: %s\n", oneLine(e.Tool, 40), e.ToolUseID, e.Text)
		case wayne.EventModelCall:
			fmt.Fprintf(w, "· step %d: thinking\n", e.Step)
		case wayne.EventDelta:
			if e.DeltaKind != llm.DeltaText {
				return
			}
			// Every row of model text carries the gutter, so it can never pass
			// for the engine's own output, approval prompts included. Rows
			// are wrapped here rather than by the terminal, because a row
			// the terminal wraps would continue without the gutter.
			if !streaming {
				fmt.Fprint(w, modelGutter)
				streaming, col = true, 0
			}
			width := termWidth(w) - len([]rune(modelGutter))
			var b strings.Builder
			for _, r := range safeText(e.Text) {
				if r == '\n' {
					b.WriteString("\n" + modelGutter)
					col = 0
					continue
				}
				if col+runeWidth(r) > width {
					b.WriteString("\n" + modelGutter)
					col = 0
				}
				b.WriteRune(r)
				col += runeWidth(r)
			}
			fmt.Fprint(w, b.String())
		case wayne.EventModelReply:
			if e.Error != "" {
				fmt.Fprintf(w, "  model error: %s\n", safe(e.Error))
				return
			}
			fmt.Fprintf(w, "  %s · %d in, %d cached, %d out · %s\n", e.StopReason,
				e.Usage.InputTokens, e.Usage.CacheReadTokens, e.Usage.OutputTokens, ms(e.DurationMS))
		case wayne.EventCompact:
			if e.Error != "" {
				fmt.Fprintf(w, "  compaction failed: %s\n", safe(e.Error))
				return
			}
			fmt.Fprintf(w, "  context at %d tokens: summarized into %s, starting a fresh window\n",
				e.ContextTokens, size(e.Text))
		case wayne.EventRetryTurn:
			fmt.Fprintf(w, "  turn cut off, retrying with max_tokens %d\n", e.MaxTokens)
		case wayne.EventToolStart:
			name := oneLine(e.Tool, 40)
			fmt.Fprintf(w, "  → %s %s\n", name, oneLine(string(e.Input), termWidth(w)-len([]rune(name))-5))
		case wayne.EventToolEnd:
			mark := "ok"
			if e.IsError {
				mark = "error"
			}
			fmt.Fprintf(w, "    %s · %s · %s\n", mark, size(e.Output), ms(e.DurationMS))
			if verbose || e.IsError {
				fmt.Fprintf(w, "    %s\n", oneLine(e.Output, termWidth(w)-5))
			}
		case wayne.EventRunEnd:
			fmt.Fprintf(w, "· %s after %d steps · %d tokens · %s\n", e.Status, e.Step, e.Usage.Total(), ms(e.DurationMS))
		}
	}
}

// agentLine shows a sub-agent's event as one indented line.
func agentLine(w io.Writer, e wayne.Event, verbose bool) {
	p := "    ↳ " + oneLine(e.Agent, 30) + " "
	width := termWidth(w) - len([]rune(p)) - 4
	switch e.Type {
	case wayne.EventRunStart:
		fmt.Fprintf(w, "%sstarted: %s\n", p, oneLine(e.Text, width-9))
	case wayne.EventModelReply:
		if e.Error != "" {
			fmt.Fprintf(w, "%smodel error: %s\n", p, oneLine(e.Error, width-13))
		}
	case wayne.EventToolStart:
		name := oneLine(e.Tool, 40)
		fmt.Fprintf(w, "%s→ %s %s\n", p, name, oneLine(string(e.Input), width-len([]rune(name))-3))
	case wayne.EventToolEnd:
		if verbose || e.IsError {
			mark := "ok"
			if e.IsError {
				mark = "error"
			}
			fmt.Fprintf(w, "%s  %s · %s\n", p, mark, oneLine(e.Output, width-10))
		}
	case wayne.EventRunEnd:
		fmt.Fprintf(w, "%s%s after %d steps · %d tokens · %s\n", p, e.Status, e.Step, e.Usage.Total(), ms(e.DurationMS))
	}
}

// terminalApprover asks on the terminal before each call that needs it.
// Every input field is shown in full up to approvalLines lines, and
// anything hidden is counted, so you never approve text you did not see
// without being told.
func terminalApprover(in *bufio.Reader, w io.Writer) wayne.Approver {
	return wayne.ApproverFunc(func(_ context.Context, c wayne.Call) wayne.Decision {
		who := safe(c.Tool)
		if c.Agent != "" {
			who += " (for sub-agent " + safe(c.Agent) + ")"
		}
		fmt.Fprintf(w, "\n  ── approval required ──\n  %s wants to run:\n", who)
		var fields map[string]any
		if err := json.Unmarshal(c.Input, &fields); err != nil {
			fmt.Fprintf(w, "    (input is not a JSON object: %s)\n", oneLine(string(c.Input), 200))
		}
		keys := make([]string, 0, len(fields))
		for k := range fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		// Every value, one line or many, is printed as "| " rows wrapped to
		// the terminal, so no row of it can stand alone as a fake prompt.
		width := termWidth(w) - 9
		for _, k := range keys {
			v, ok := fields[k].(string)
			if !ok {
				raw, _ := json.Marshal(fields[k])
				v = string(raw)
			}
			lines := strings.Split(v, "\n")
			if len(lines) == 1 {
				fmt.Fprintf(w, "    %s:\n", oneLine(k, 40))
			} else {
				fmt.Fprintf(w, "    %s: (%d bytes, %d lines)\n", oneLine(k, 40), len(v), len(lines))
			}
			rows := 0
		field:
			for i, line := range lines {
				for _, row := range wrap(safe(line), width) {
					if rows == approvalLines {
						fmt.Fprintf(w, "      [cut at %d rows: %d of %d lines shown in full]\n", approvalLines, i, len(lines))
						break field
					}
					fmt.Fprintf(w, "      | %s\n", row)
					rows++
				}
			}
		}
		// A random code instead of y/N: a key typed early, at a fake prompt
		// the model printed, cannot approve the real one. Anything already
		// buffered is thrown away for the same reason.
		code := approvalCode()
		_, _ = in.Discard(in.Buffered())
		fmt.Fprintf(w, "  type %s to allow, anything else denies: ", code)
		line, _ := in.ReadString('\n')
		if strings.TrimSpace(line) == code {
			return wayne.Decision{Allow: true}
		}
		return wayne.Decision{Reason: "the user declined this call"}
	})
}

// approvalCode is a variable so tests can fix it.
var approvalCode = func() string { return strings.ToLower(rand.Text()[:4]) }

// termWidth is the width of the terminal w writes to, asked fresh each time
// so a resized window is picked up. Wrapping depends on it, so when it
// cannot be read it falls back to COLUMNS, then to a narrow 60.
func termWidth(w io.Writer) int {
	cols := 0
	if f, ok := w.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		cols, _, _ = term.GetSize(int(f.Fd()))
	}
	if cols <= 0 {
		cols, _ = strconv.Atoi(os.Getenv("COLUMNS"))
	}
	if cols <= 0 {
		cols = 60
	}
	// One spare column: some terminals wrap when a row fills the last one.
	return max(cols-1, 20)
}

// runeWidth counts wide (mostly East Asian) characters as two columns. It
// errs on the wide side: wrapping early is harmless, wrapping late is not.
func runeWidth(r rune) int {
	if r >= 0x1100 {
		return 2
	}
	return 1
}

func wrap(s string, width int) []string {
	var rows []string
	var b strings.Builder
	col := 0
	for _, r := range s {
		if col+runeWidth(r) > width {
			rows = append(rows, b.String())
			b.Reset()
			col = 0
		}
		b.WriteRune(r)
		col += runeWidth(r)
	}
	return append(rows, b.String())
}

const (
	approvalLines = 40
	modelGutter   = "  │ "
)

// safe escapes control characters and bidi overrides. Model output and file
// contents can carry terminal escape codes that redraw the screen, so
// nothing from them reaches the terminal raw.
func safe(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t':
			b.WriteString("    ")
		case unicode.IsControl(r), r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
			fmt.Fprintf(&b, "\\u%04x", r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// safeText is safe for multi-line output such as the final answer.
func safeText(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = safe(l)
	}
	return strings.Join(lines, "\n")
}

func oneLine(s string, n int) string {
	n = max(n, 10)
	s = safe(strings.Join(strings.Fields(s), " "))
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func size(s string) string {
	lines := strings.Count(s, "\n") + 1
	if lines > 1 {
		return fmt.Sprintf("%d lines", lines)
	}
	return fmt.Sprintf("%d bytes", len(s))
}

func ms(v int64) string { return (time.Duration(v) * time.Millisecond).String() }
