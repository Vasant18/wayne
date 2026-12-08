package wayne

import (
	"context"
	"encoding/json"
)

// Call is a tool call waiting for a decision.
type Call struct {
	// Agent is the sub-agent asking, empty for the top-level run.
	Agent     string
	Step      int
	ToolUseID string
	Tool      string
	Input     json.RawMessage
}

// Decision is the answer to an approval request. Reason is shown to the
// model when the call is denied, so it can change course.
type Decision struct {
	Allow  bool
	Reason string
}

// Approver decides whether a tool call that needs approval may run. It may
// block, for example to ask a human; the run waits.
type Approver interface {
	Approve(ctx context.Context, c Call) Decision
}

// ApproverFunc lets a plain function act as an Approver.
type ApproverFunc func(ctx context.Context, c Call) Decision

func (f ApproverFunc) Approve(ctx context.Context, c Call) Decision { return f(ctx, c) }

// AllowAll approves every call. Use it only where the tools cannot do harm.
var AllowAll Approver = ApproverFunc(func(context.Context, Call) Decision {
	return Decision{Allow: true}
})

// DenyAll refuses every call that needs approval.
var DenyAll Approver = ApproverFunc(func(context.Context, Call) Decision {
	return Decision{Reason: "tools that change things are disabled for this run"}
})
