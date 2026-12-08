package tool

import (
	"fmt"

	"github.com/Vasant18/wayne/llm"
)

// Registry holds the tools one engine offers. Order is registration order,
// so the tool list sent to the model is byte-identical on every turn and
// the provider's prompt cache keeps hitting.
type Registry struct {
	order  []Tool
	byName map[string]Tool
}

// NewRegistry returns a registry with tools in it. It fails on duplicates.
func NewRegistry(tools ...Tool) (*Registry, error) {
	r := &Registry{byName: map[string]Tool{}}
	if err := r.Register(tools...); err != nil {
		return nil, err
	}
	return r, nil
}

// Register adds tools. A name can only be registered once.
func (r *Registry) Register(tools ...Tool) error {
	for _, t := range tools {
		info := t.Info()
		if !validName.MatchString(info.Name) {
			return fmt.Errorf("tool: name %q must match %s", info.Name, validName)
		}
		if _, dup := r.byName[info.Name]; dup {
			return fmt.Errorf("tool: %q is already registered", info.Name)
		}
		r.byName[info.Name] = t
		r.order = append(r.order, t)
	}
	return nil
}

// Get finds a tool by name.
func (r *Registry) Get(name string) (Tool, bool) {
	t, ok := r.byName[name]
	return t, ok
}

// Specs returns what the model needs to see, in registration order.
func (r *Registry) Specs() []llm.ToolSpec {
	specs := make([]llm.ToolSpec, len(r.order))
	for i, t := range r.order {
		specs[i] = t.Info().Spec()
	}
	return specs
}

// Tools returns the registered tools, in registration order.
func (r *Registry) Tools() []Tool { return append([]Tool(nil), r.order...) }

// Len is the number of registered tools.
func (r *Registry) Len() int { return len(r.order) }
