# Changelog

## v0.1.0

The first public release.

- The engine: a model-and-tools loop with step, token and time budgets, parallel
  read-only tools, approvals, per-tool timeouts, panic recovery and an event
  stream.
- Durable runs: a write-ahead journal on disk, resume after a crash or a
  cancel, and tools marked read-only or idempotent that may safely run again.
- Providers: Anthropic, and any OpenAI-compatible server (OpenAI, Ollama, vLLM,
  llama.cpp, LM Studio), with streaming and prompt caching where available.
- MCP client over stdio and Streamable HTTP, for both protocol eras, with
  servers untrusted by default.
- Sub-agents as tools, bound by their parent's budget and approvals.
- Evals with recorded cassettes, replay in CI, a judge, and baseline comparison.
- The `wayne` and `wayne-eval` commands, with `-version`.
- Release tarballs, a container image, and three offline examples: a support
  agent with approvals, a killed and resumed run, and an HTTP service.
