// Package providers builds the model a command line asked for.
package providers

import (
	"fmt"
	"os"

	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/anthropic"
	"github.com/Vasant18/wayne/llm/openai"
)

// OllamaBaseURL is where -provider ollama looks by default.
const OllamaBaseURL = "http://localhost:11434/v1"

// Names lists the providers New knows.
const Names = "anthropic, openai, or ollama (any OpenAI-compatible server with -base-url)"

// Provider is one way to reach a model.
type Provider struct {
	Name    string // "anthropic/claude-opus-5"
	Model   llm.Model
	KeyHelp string // what to say when the API rejects the credentials
}

// New builds a provider. sdkOptions go to the Claude SDK, for tests.
func New(name, model, effort, baseURL string, sdkOptions []option.RequestOption) (*Provider, error) {
	switch name {
	case "anthropic":
		if model == "" {
			model = anthropic.DefaultModel
		}
		opts := append([]option.RequestOption(nil), sdkOptions...)
		if baseURL != "" {
			opts = append(opts, option.WithBaseURL(baseURL))
		}
		return &Provider{Name: "anthropic/" + model, KeyHelp: "set ANTHROPIC_API_KEY", Model: anthropic.New(anthropic.Config{
			Model:   model,
			Effort:  effort,
			Options: opts,
			// Gateways in front of the API may reject eager_input_streaming.
			NoEagerToolInput: os.Getenv("ANTHROPIC_BASE_URL") != "" || baseURL != "",
		})}, nil
	case "openai", "ollama":
		if model == "" {
			return nil, fmt.Errorf("-provider %s needs -model (or WAYNE_MODEL)", name)
		}
		cfg := openai.Config{Model: model, BaseURL: baseURL, ReasoningEffort: effort}
		if name == "openai" {
			// OpenAI's reasoning models only accept max_completion_tokens.
			cfg.APIKey, cfg.MaxCompletionTokens = os.Getenv("OPENAI_API_KEY"), true
		} else if cfg.BaseURL == "" {
			cfg.BaseURL = OllamaBaseURL
		}
		return &Provider{Name: name + "/" + model, KeyHelp: "set OPENAI_API_KEY", Model: openai.New(cfg)}, nil
	}
	return nil, fmt.Errorf("unknown provider %q: use %s", name, Names)
}
