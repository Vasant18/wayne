package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
)

func TestEngineRunsMCPTools(t *testing.T) {
	cfg, _ := stdioServer(t, "modern")
	c := connect(t, cfg)
	reg, err := tool.NewRegistry(c.Tools()...)
	if err != nil {
		t.Fatal(err)
	}
	call := scripted.Call(scripted.Use("t1", "fake__echo", map[string]string{"msg": "hi"}))
	var seen string
	answer := func(req llm.Request) (llm.Response, error) {
		res := req.Messages[len(req.Messages)-1].Blocks[0]
		seen = res.Text
		return scripted.Reply(llm.StopEndTurn, llm.Text("ok")), nil
	}

	// No approver: an untrusted server's tool is denied, not run.
	e, _ := wayne.New(wayne.Config{Model: scripted.New(call, answer), Tools: reg})
	if _, err := e.Run(context.Background(), "echo hi"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(seen, "denied") {
		t.Errorf("without approval the model saw %q", seen)
	}

	e, _ = wayne.New(wayne.Config{Model: scripted.New(call, answer), Tools: reg, Approver: wayne.AllowAll})
	res, err := e.Run(context.Background(), "echo hi")
	if err != nil {
		t.Fatal(err)
	}
	// The engine's idempotency key reaches the server in _meta.
	if want := `{"msg":"hi"} key=` + res.RunID + "/t1"; seen != want {
		t.Errorf("model saw %q, want %q", seen, want)
	}
}
