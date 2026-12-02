package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Vasant18/wayne"
)

// printer shows a run as it happens, one short line per event.
func printer(w io.Writer, verbose bool) wayne.Observer {
	return func(e wayne.Event) {
		switch e.Type {
		case wayne.EventModelCall:
			fmt.Fprintf(w, "· step %d: thinking\n", e.Step)
		case wayne.EventModelReply:
			if e.Error != "" {
				fmt.Fprintf(w, "  model error: %s\n", e.Error)
				return
			}
			fmt.Fprintf(w, "  %s · %d in, %d cached, %d out · %s\n", e.StopReason,
				e.Usage.InputTokens, e.Usage.CacheReadTokens, e.Usage.OutputTokens, ms(e.DurationMS))
			if e.StopReason == "tool_use" && e.Text != "" {
				fmt.Fprintf(w, "  %s\n", oneLine(e.Text, 160))
			}
		case wayne.EventRetryTurn:
			fmt.Fprintf(w, "  turn cut off, retrying with max_tokens %d\n", e.MaxTokens)
		case wayne.EventToolStart:
			fmt.Fprintf(w, "  → %s %s\n", e.Tool, oneLine(string(e.Input), 120))
		case wayne.EventToolEnd:
			mark := "ok"
			if e.IsError {
				mark = "error"
			}
			fmt.Fprintf(w, "    %s · %s · %s\n", mark, size(e.Output), ms(e.DurationMS))
			if verbose || e.IsError {
				fmt.Fprintf(w, "    %s\n", oneLine(e.Output, 300))
			}
		case wayne.EventRunEnd:
			fmt.Fprintf(w, "· %s after %d steps · %d tokens · %s\n", e.Status, e.Step, e.Usage.Total(), ms(e.DurationMS))
		}
	}
}

// terminalApprover asks on the terminal before each call that needs it.
func terminalApprover(in *bufio.Reader, w io.Writer) wayne.Approver {
	return wayne.ApproverFunc(func(_ context.Context, c wayne.Call) wayne.Decision {
		fmt.Fprintf(w, "\n  %s wants to run:\n", c.Tool)
		var fields map[string]any
		if json.Unmarshal(c.Input, &fields) == nil {
			for k, v := range fields {
				fmt.Fprintf(w, "    %s: %s\n", k, oneLine(fmt.Sprint(v), 200))
			}
		}
		fmt.Fprint(w, "  allow? [y/N] ")
		line, _ := in.ReadString('\n')
		if strings.EqualFold(strings.TrimSpace(line), "y") {
			return wayne.Decision{Allow: true}
		}
		return wayne.Decision{Reason: "the user declined this call"}
	})
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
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
