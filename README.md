# Wayne

An agent runtime for Go: the model-and-tools loop, made safe to leave running.

```go
weather := tool.New("weather", "Current weather for a city.",
    func(ctx context.Context, in struct {
        City string `json:"city" desc:"City name"`
    }) (string, error) {
        return lookup(ctx, in.City)
    }, tool.ReadOnly())

tools, _ := tool.NewRegistry(weather)
engine, _ := wayne.New(wayne.Config{
    Model:  anthropic.New(anthropic.Config{}),     // or openai.New, for Ollama, vLLM, llama.cpp
    Tools:  tools,
    Budget: wayne.Budget{MaxSteps: 10, MaxDuration: time.Minute},
})
res, err := engine.Run(ctx, "Do I need an umbrella in Bengaluru?")
```

```sh
go get github.com/Vasant18/wayne
```

A Go struct becomes the tool's JSON Schema, and the model's input is checked
against it before your function runs. [`example_test.go`](example_test.go) runs
the same thing offline against a scripted model.

![Wayne's architecture](docs/diagrams/wayne-architecture.svg)

## What it survives

- **A crash mid-run.** Every step is journaled before it takes effect; `Resume`
  carries on from the last durable step. A tool that was running when it died
  is not run again unless it is read-only or idempotent; the model is told to
  check first.
- **A turn cut off mid-tool-call.** The half turn is dropped, never run, and
  asked again with more room.
- **Tools that hang, panic or fail.** Each becomes an error result the model can
  react to; a timeout stops the wait.
- **A read and a write racing.** Read-only calls run in parallel; anything else
  is a barrier, run alone and in order.
- **A model-written path out of the workspace.** `os.Root` refuses it inside the
  open call: no check-then-open race.
- **A model faking an approval prompt.** Approving a write takes a random code
  shown in the real prompt; model text is fenced off by a gutter.

Every one has a test, offline, against a scripted model. The full list is in
[docs/how-it-works.md](docs/how-it-works.md).

![The loop](docs/diagrams/loop.svg)

## The command line

```sh
make build && export ANTHROPIC_API_KEY=...
bin/wayne -dir ~/code/project "how are requests routed? cite files"
bin/wayne -journal run.wal -write "split config.go into one file per section"
bin/wayne -resume run.wal -write                      # after a crash or Ctrl-C
bin/wayne -mcp servers.json "list the open issues labelled bug"
bin/wayne -provider ollama -model qwen3 "what does main.go do?"
```

MCP servers come from the usual `mcpServers` file, over stdio or HTTP, on both
the 2026 stateless protocol and the older handshake. `-explore` gives the agent
a read-only sub-agent for wide searches.

## Evals

`make eval` replays recorded cases against a baseline, offline, so CI catches a
change that makes the agent worse. `wayne-eval` runs them live and records new
cassettes. Checks cover files, calls, steps, tokens and an LLM judge.

## Built on it

[Rewind](https://github.com/Vasant18/Rewind) (undo for agents) and the attack
suite in [Veil](https://github.com/Vasant18/Veil).

[`learn/agent.go`](learn/agent.go), the whole loop in one function · [How it works](docs/how-it-works.md) · [Diagrams](docs/diagrams) · MIT
