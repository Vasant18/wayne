package main

import (
	"fmt"
	"os"

	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/anthropic"
	"github.com/Vasant18/wayne/llm/openai"
)

const ollamaBaseURL = "http://localhost:11434/v1"

// provider is one way to reach a model.
type provider struct {
	name    string
	model   llm.Model
	keyHelp string // shown when the API rejects the credentials
}

func newProvider(name, model, effort, baseURL string) (*provider, error) {
	switch name {
	case "anthropic":
		if model == "" {
			model = anthropic.DefaultModel
		}
		opts := sdkOptions
		if baseURL != "" {
			opts = append(append([]option.RequestOption(nil), opts...), option.WithBaseURL(baseURL))
		}
		return &provider{name: "anthropic/" + model, keyHelp: "set ANTHROPIC_API_KEY", model: anthropic.New(anthropic.Config{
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
			cfg.BaseURL = ollamaBaseURL
		}
		return &provider{name: name + "/" + model, keyHelp: "set OPENAI_API_KEY", model: openai.New(cfg)}, nil
	}
	return nil, fmt.Errorf("unknown provider %q: use anthropic, openai or ollama", name)
}
