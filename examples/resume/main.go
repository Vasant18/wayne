// Command resume shows what the journal is for. A run dies in the middle, as if
// the process had been killed while a tool was running, and a second engine
// carries on from the journal on disk. The invoice, which has a side effect,
// goes out once; the report, which only reads, is run again.
//
// It uses a scripted model, so it runs offline and gives the same answer every
// time.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/journal"
	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
)

type none struct{}

var errDied = fmt.Errorf("the process died")

// dying stops writing at the moment the report's result would be saved, which
// is what a journal looks like after a kill: the report was started, and
// nobody knows how it ended.
type dying struct{ *journal.File }

func (d dying) Append(r wayne.Record) error {
	if r.Type == wayne.RecordCallFinished && r.Tool == "build_report" {
		return errDied
	}
	return d.File.Append(r)
}

// The assistant decides from the transcript alone, so a resumed run gets the
// same answer however many times it was cut.
func assistant() llm.Model {
	return llm.ModelFunc(func(_ context.Context, req llm.Request) (llm.Response, error) {
		last := req.Messages[len(req.Messages)-1]
		if len(last.Blocks) == 0 || last.Blocks[0].Kind != llm.KindToolResult {
			return scripted.Reply(llm.StopToolUse,
				scripted.Use("c1", "read_account", none{}),
				scripted.Use("c2", "send_invoice", none{})), nil
		}
		if last.Blocks[0].ToolUseID == "c1" {
			return scripted.Reply(llm.StopToolUse, scripted.Use("c3", "build_report", none{})), nil
		}
		return scripted.Reply(llm.StopEndTurn, llm.Text("Invoice sent and the report is ready.")), nil
	})
}

func run(out io.Writer, dir string) error {
	var invoices, reports atomic.Int32

	tools, err := tool.NewRegistry(
		tool.New("read_account", "Read the customer's account.",
			func(context.Context, none) (string, error) { return "account in good standing", nil }, tool.ReadOnly()),
		tool.New("send_invoice", "Email the customer an invoice. It cannot be undone.",
			func(context.Context, none) (string, error) {
				invoices.Add(1)
				return "invoice sent", nil
			}),
		tool.New("build_report", "Build the monthly report from the account.",
			func(context.Context, none) (string, error) {
				reports.Add(1)
				return "report built", nil
			}, tool.ReadOnly()),
	)
	if err != nil {
		return err
	}
	engine, err := wayne.New(wayne.Config{
		Model: assistant(), Tools: tools,
		Observer: func(e wayne.Event) {
			if e.Type == wayne.EventRecovered {
				fmt.Fprintf(out, "  recovered %s: %s\n", e.Tool, e.Text)
			}
		},
	})
	if err != nil {
		return err
	}

	path := filepath.Join(dir, "run.wal")
	j, err := journal.Open(path)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "first run, killed while the report is built")
	first, err := engine.Run(context.Background(), "Invoice the customer and build the monthly report.", wayne.WithJournal(dying{j}))
	fmt.Fprintf(out, "  status: %s (%v)\n", first.Status, err)
	j.Close()

	fmt.Fprintln(out, "second run, resumed from the journal on disk")
	j, err = journal.Open(path)
	if err != nil {
		return err
	}
	defer j.Close()
	second, err := engine.Resume(context.Background(), j)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "  status: %s\n  answer: %s\n", second.Status, second.Output)
	fmt.Fprintf(out, "invoices sent: %d\nreports built: %d (a read-only call is safe to run again)\n", invoices.Load(), reports.Load())
	return nil
}

func main() {
	dir, err := os.MkdirTemp("", "wayne-resume")
	if err != nil {
		fmt.Fprintln(os.Stderr, "resume:", err)
		os.Exit(1)
	}
	defer os.RemoveAll(dir)
	if err := run(os.Stdout, dir); err != nil {
		fmt.Fprintln(os.Stderr, "resume:", err)
		os.Exit(1)
	}
}
