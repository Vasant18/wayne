// Command support-desk is a small support agent run the way WAYNE is meant to
// be run: a lookup tool that cannot change anything, a refund tool that asks
// first, a budget, and a trace that can be audited afterwards.
//
// It uses a scripted model so it runs offline and gives the same answer every
// time. Swap in anthropic.New or openai.New to use a real one.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
)

type lookupInput struct {
	OrderID string `json:"order_id" desc:"Order number"`
}

type refundInput struct {
	OrderID string `json:"order_id" desc:"Order number"`
	Amount  int    `json:"amount" desc:"Whole dollars"`
	Reason  string `json:"reason" desc:"Why the customer is refunded"`
}

// payments records refunds by the engine's call key, so a call that runs twice
// after a crash still refunds once.
type payments struct {
	mu      sync.Mutex
	refunds map[string]int
}

func (p *payments) refund(ctx context.Context, in refundInput) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := tool.CallKey(ctx)
	if _, done := p.refunds[key]; !done {
		p.refunds[key] = in.Amount
	}
	return fmt.Sprintf("refunded $%d on order %s", p.refunds[key], in.OrderID), nil
}

func (p *payments) total() (n int) {
	for _, v := range p.refunds {
		n += v
	}
	return n
}

// policy approves small refunds and tells the model why a large one was not.
func policy(_ context.Context, c wayne.Call) wayne.Decision {
	var in refundInput
	if err := json.Unmarshal(c.Input, &in); err != nil {
		return wayne.Decision{Reason: "the refund request could not be read"}
	}
	if in.Amount <= 50 {
		return wayne.Decision{Allow: true}
	}
	return wayne.Decision{Reason: "refunds over $50 need a manager"}
}

func script() llm.Model {
	return scripted.New(
		scripted.Call(scripted.Use("c1", "lookup_order", lookupInput{OrderID: "A-1001"})),
		scripted.Call(scripted.Use("c2", "refund", refundInput{OrderID: "A-1001", Amount: 20, Reason: "arrived late"})),
		scripted.Call(scripted.Use("c3", "refund", refundInput{OrderID: "A-1001", Amount: 480, Reason: "goodwill"})),
		scripted.Say("I refunded $20 for the late delivery. A $480 refund needs a manager, so I left it for them."),
	)
}

// watch prints what an operator would want to see as the run goes.
func watch(out io.Writer) wayne.Observer {
	return func(e wayne.Event) {
		switch e.Type {
		case wayne.EventToolStart:
			fmt.Fprintf(out, "  step %d  %s %s\n", e.Step, e.Tool, e.Input)
		case wayne.EventApproval:
			verdict := "denied"
			if e.Allowed != nil && *e.Allowed {
				verdict = "approved"
			}
			fmt.Fprintf(out, "          approval for %s: %s\n", e.Tool, verdict)
		case wayne.EventToolEnd:
			fmt.Fprintf(out, "          -> %s\n", strings.TrimSpace(e.Output))
		}
	}
}

func run(out io.Writer) error {
	pay := &payments{refunds: map[string]int{}}
	tools, err := tool.NewRegistry(
		tool.New("lookup_order", "Look up an order by number.",
			func(_ context.Context, in lookupInput) (string, error) {
				return "order " + in.OrderID + ": 1 chair, $480, delivered 3 days late", nil
			}, tool.ReadOnly()),
		tool.New("refund", "Refund part of an order. A person or a policy approves each refund.",
			pay.refund, tool.NeedsApproval(), tool.Idempotent()),
	)
	if err != nil {
		return err
	}

	var trace bytes.Buffer
	engine, err := wayne.New(wayne.Config{
		Model:    script(),
		Tools:    tools,
		System:   "You are a support agent. Refund what policy allows and escalate the rest.",
		Approver: wayne.ApproverFunc(policy),
		Observer: wayne.Observers(watch(out), wayne.JSONL(&trace)),
		Budget:   wayne.Budget{MaxSteps: 8, MaxTokens: 50_000, MaxDuration: time.Minute},
	})
	if err != nil {
		return err
	}

	fmt.Fprintln(out, "task: the customer on order A-1001 says it arrived late")
	res, err := engine.Run(context.Background(), "Customer on order A-1001 says it arrived late. Sort it out.")
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\nstatus: %s after %d steps and %d tool calls\n", res.Status, res.Steps, res.ToolCalls)
	fmt.Fprintf(out, "answer: %s\n", res.Output)
	fmt.Fprintf(out, "refunded in total: $%d\n", pay.total())
	fmt.Fprintf(out, "audit trace: %d events, one JSON line each\n", bytes.Count(trace.Bytes(), []byte("\n")))
	return nil
}

func main() {
	if err := run(os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "support-desk:", err)
		os.Exit(1)
	}
}
