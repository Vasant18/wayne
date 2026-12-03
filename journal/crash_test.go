package journal

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
)

type none struct{}

// payments builds the tools for the crash test. charge appends a line to
// ledger for every real charge; with dieAfterCharge it then kills the
// process, before the engine can journal the result.
func payments(t *testing.T, ledger string, dieAfterCharge bool) *tool.Registry {
	charge := tool.New("charge", "Charge the card.", func(ctx context.Context, _ none) (string, error) {
		f, err := os.OpenFile(ledger, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return "", err
		}
		f.WriteString("charged " + tool.CallKey(ctx) + "\n")
		f.Sync()
		f.Close()
		if dieAfterCharge {
			os.Exit(7)
		}
		return "charged $42", nil
	})
	reg, err := tool.NewRegistry(charge)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func checkout() llm.Model {
	return llm.ModelFunc(func(_ context.Context, req llm.Request) (llm.Response, error) {
		last := req.Messages[len(req.Messages)-1]
		if last.Blocks[0].Kind == llm.KindToolResult {
			return scripted.Reply(llm.StopEndTurn, llm.Text("result: "+last.Blocks[0].Text)), nil
		}
		return scripted.Reply(llm.StopToolUse, scripted.Use("c1", "charge", none{})), nil
	})
}

// TestHelperCrashingRun is not a test on its own: TestRealCrash runs it in a
// child process, which dies inside the charge tool.
func TestHelperCrashingRun(t *testing.T) {
	dir := os.Getenv("WAYNE_CRASH_DIR")
	if dir == "" {
		t.Skip("only runs as TestRealCrash's child process")
	}
	j, err := Open(filepath.Join(dir, "run.wal"))
	if err != nil {
		t.Fatal(err)
	}
	e, _ := wayne.New(wayne.Config{Model: checkout(), Tools: payments(t, filepath.Join(dir, "ledger"), true)})
	e.Run(context.Background(), "pay for the order", wayne.WithJournal(j))
	t.Fatal("the process should have died in the charge tool")
}

func TestRealCrash(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperCrashingRun$")
	cmd.Env = append(os.Environ(), "WAYNE_CRASH_DIR="+dir)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 7 {
		t.Fatalf("child should exit 7 inside the tool, got %v\n%s", err, out)
	}

	// A new process: reopen the journal from disk and resume.
	ledger := filepath.Join(dir, "ledger")
	j := open(t, filepath.Join(dir, "run.wal"))
	e, _ := wayne.New(wayne.Config{Model: checkout(), Tools: payments(t, ledger, false)})
	res, err := e.Resume(context.Background(), j)
	if err != nil || res.Status != wayne.StatusDone {
		t.Fatalf("resume: %v %+v", err, res)
	}
	if !strings.HasPrefix(res.Output, "result: interrupted:") {
		t.Errorf("the model should be told the charge was interrupted, got %q", res.Output)
	}
	raw, _ := os.ReadFile(ledger)
	if n := strings.Count(string(raw), "charged"); n != 1 {
		t.Errorf("the card was charged %d times:\n%s", n, raw)
	}

	// The finished run is closed: resuming again changes nothing.
	again, err := e.Resume(context.Background(), j)
	if err != nil || again.Status != wayne.StatusDone || again.Output != res.Output {
		t.Errorf("second resume: %v %+v", err, again)
	}
}
