package wayne_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/journal"
	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
)

type benchIn struct {
	N int `json:"n"`
}

// threeSteps asks for two tool calls in one turn, then one more, then answers.
func threeSteps() llm.Model {
	return llm.ModelFunc(func(_ context.Context, req llm.Request) (llm.Response, error) {
		switch len(req.Messages) {
		case 1:
			return scripted.Reply(llm.StopToolUse, scripted.Use("a", "echo", benchIn{1}), scripted.Use("b", "echo", benchIn{2})), nil
		case 3:
			return scripted.Reply(llm.StopToolUse, scripted.Use("c", "echo", benchIn{3})), nil
		}
		return scripted.Reply(llm.StopEndTurn, llm.Text("done")), nil
	})
}

func benchEngine(b *testing.B) *wayne.Engine {
	b.Helper()
	reg, err := tool.NewRegistry(tool.New("echo", "Echo.", func(context.Context, benchIn) (string, error) { return "ok", nil }, tool.ReadOnly()))
	if err != nil {
		b.Fatal(err)
	}
	e, err := wayne.New(wayne.Config{Model: threeSteps(), Tools: reg})
	if err != nil {
		b.Fatal(err)
	}
	return e
}

// BenchmarkRun is the engine's own cost for a run of three model turns and
// three tool calls against a model that answers instantly.
func BenchmarkRun(b *testing.B) {
	e := benchEngine(b)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := e.Run(context.Background(), "go"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkRunWithFileJournal adds the durable journal: every record is
// written and fsynced before the step it describes takes effect.
func BenchmarkRunWithFileJournal(b *testing.B) {
	e := benchEngine(b)
	dir := b.TempDir()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		j, err := journal.Open(filepath.Join(dir, fmt.Sprintf("run%d.wal", i)))
		if err != nil {
			b.Fatal(err)
		}
		if _, err := e.Run(context.Background(), "go", wayne.WithJournal(j)); err != nil {
			b.Fatal(err)
		}
		j.Close()
	}
}
