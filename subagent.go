package wayne

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/tool"
)

// MaxAgentDepth bounds how deep sub-agents can nest. A sub-agent that can
// reach itself, directly or through another, would otherwise recurse until
// the money runs out.
const MaxAgentDepth = 3

const defaultSubAgentTimeout = 10 * time.Minute

type subAgentInput struct {
	Task string `json:"task" desc:"The whole task, with every detail the sub-agent needs. It sees nothing of this conversation, only this text."`
}

// SubAgent returns a tool that hands a task to child, a separate engine
// with its own model, tools, system prompt and budget, and returns the
// child's final answer. The child starts from the task alone, so its
// tool output stays out of the parent's context; only the answer comes
// back.
//
// The child is bound by its parent:
//
//   - every token it uses counts toward the parent's Budget.MaxTokens, and
//     it may not use more than the parent has left
//   - its calls that need approval go to its own Approver, or the parent's
//     if it has none, so delegating cannot skip an approval
//   - its events reach the parent's Observer, tagged with Event.Agent
//   - its time is the parent's tool timeout for this call: the child's
//     Budget.MaxDuration, or 10 minutes
//
// A child whose tools are all read-only is itself read-only, so several
// can run at once and a crashed run may run them again. That is decided
// now, from the tools child has at this point. opts are applied last.
func SubAgent(name, description string, child *Engine, opts ...tool.Option) tool.Tool {
	readOnly := true
	for _, spec := range child.cfg.Tools.Specs() {
		if t, _ := child.cfg.Tools.Get(spec.Name); !t.Info().ReadOnly {
			readOnly = false
		}
	}
	timeout := child.cfg.Budget.MaxDuration
	if timeout <= 0 {
		timeout = defaultSubAgentTimeout
	}
	base := []tool.Option{tool.Timeout(timeout)}
	if readOnly {
		base = append(base, tool.ReadOnly())
	}
	return tool.New(name, description, func(ctx context.Context, in subAgentInput) (string, error) {
		return runChild(ctx, name, child, in.Task)
	}, append(base, opts...)...)
}

// childLink is what a sub-agent run inherits from the run that called it.
type childLink struct {
	path     string // "researcher", or "researcher/fetcher" when nested
	depth    int
	approver Approver
	forward  Observer
	tokenCap int // tokens left in the parent's budget; 0 for no limit
}

func runChild(ctx context.Context, name string, child *Engine, task string) (string, error) {
	if strings.TrimSpace(task) == "" {
		return "", errors.New("the task is empty; say what the sub-agent should do")
	}
	link := &childLink{path: name, depth: 1}
	p := parentFrom(ctx)
	if p != nil {
		parent := p.run
		link.depth = parent.depth + 1
		if parent.agent != "" {
			link.path = parent.agent + "/" + name
		}
		link.approver = parent.approver()
		link.forward = parent.em.emit
		if limit := parent.tokenLimit(); limit > 0 {
			left := limit - parent.usage().Total()
			if left <= 0 {
				return "", errors.New("the run's token budget is spent; no sub-agent can start")
			}
			link.tokenCap = left
		}
	}
	if link.depth > MaxAgentDepth {
		return "", fmt.Errorf("sub-agents would nest %d deep; the limit is %d", link.depth, MaxAgentDepth)
	}

	res, err := child.Run(ctx, task, func(o *runOptions) { o.child = link })
	if res == nil {
		return "", err
	}
	if p != nil {
		p.sink.add(res.Usage)
	}
	if res.Status == StatusDone && err == nil {
		if strings.TrimSpace(res.Output) == "" {
			return "(the sub-agent finished without an answer)", nil
		}
		return res.Output, nil
	}
	msg := fmt.Sprintf("the sub-agent stopped: %s after %d steps", res.Status, res.Steps)
	if err != nil {
		msg += ": " + err.Error()
	}
	if out := strings.TrimSpace(res.Output); out != "" {
		msg += "\nIts last output:\n" + out
	}
	return "", errors.New(msg)
}

// parentLink lets a tool call see the run it belongs to. Only SubAgent
// uses it.
type parentLink struct {
	run  *run
	sink *usageSink
}

type parentKey struct{}

func withParent(ctx context.Context, p *parentLink) context.Context {
	return context.WithValue(ctx, parentKey{}, p)
}

func parentFrom(ctx context.Context) *parentLink {
	p, _ := ctx.Value(parentKey{}).(*parentLink)
	return p
}

// usageSink collects the tokens one tool call spent on sub-agents.
type usageSink struct {
	mu sync.Mutex
	u  llm.Usage
}

func (s *usageSink) add(u llm.Usage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.u = s.u.Add(u)
}

func (s *usageSink) get() llm.Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.u
}
