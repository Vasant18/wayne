# WAYNE Engine

Agent execution infrastructure, in Go.

An agent is a loop: ask the model what to do, run the tools it asks for,
give it the results, repeat until it answers. That loop fits in one
function ([`learn/agent.go`](learn/agent.go)). Everything else in this repo
is about running it safely: a model that never stops, a tool that hangs or
panics, a turn that gets cut off halfway through a tool call, a tool that
deletes things, and a run you need to explain afterwards.

## Layout

| Package | What it is |
|---|---|
| [`learn/`](learn) | The whole agent loop in one readable function, straight on the Claude SDK. Read it first. |
| [`llm`](llm) | Provider-neutral messages, tool specs, usage, stop reasons and error kinds. The engine only speaks this. |
| [`llm/anthropic`](llm/anthropic) | Claude adapter on the official Go SDK. Prompt caching on, errors classified, URLs kept out of messages. |
| [`llm/scripted`](llm/scripted) | A fake model that replays turns. Every engine test runs offline with it. |
| [`tool`](tool) | Typed tools: a Go struct becomes the JSON Schema, and input is checked against that schema before your function runs. |
| [`wayne`](.) | The engine: loop, budgets, parallel tool dispatch, approvals, timeouts, events. |
| [`tools/files`](tools/files) | list, read, search and write inside one directory, enforced by `os.Root`. |
| [`cmd/wayne`](cmd/wayne) | CLI: run a task on a directory, with a live log, write approval and a JSONL trace. |

## The loop

```
          ┌──────────────────────────────────────────────┐
          │                                              │
task ──▶ budgets ok? ──▶ model turn ──▶ stop reason? ────┤
             │ no                          │             │
             ▼                             ├─ end_turn ──▶ done
        step/token/time                    ├─ tool_use ──▶ run tools ──▶ append results
           budget                          ├─ max_tokens ─▶ drop turn, retry with 2× room
                                           ├─ refusal ───▶ stop, run nothing
                                           └─ pause_turn ▶ send it back as-is
```

## What can go wrong, and what WAYNE does

| Failure | Behaviour | Test |
|---|---|---|
| The model calls tools forever | `Budget.MaxSteps` (default 25), `MaxTokens`, `MaxDuration` | `TestStepBudget`, `TestTokenBudget`, `TestTimeBudget` |
| A turn is cut off at `max_tokens` mid-tool-call | The half turn is dropped, never run, and asked again with double the cap up to a ceiling | `TestMaxTokensRetriesWithMoreRoom` |
| The model refuses | The run stops; tool calls in that turn are not run | `TestRefusalRunsNoTools` |
| Unknown tool, bad input, tool error, panic, timeout | Each becomes an `is_error` tool result the model can react to; the run goes on | `TestToolFailuresBecomeErrorResults` |
| A tool ignores its context and hangs | The engine stops waiting at the timeout. The goroutine leaks until the tool returns: Go cannot kill it, only stop waiting | same |
| A read and a write to the same file in one turn | Read-only calls run in parallel; any other call is a barrier, run alone and in order | `TestWriteIsABarrier`, `TestReadOnlyCallsRunInParallel` |
| A tool with side effects | `NeedsApproval` routes it through an `Approver`; no approver means denied | `TestApproval` |
| Ctrl-C mid-tool | Interrupted calls still get a result, so the transcript stays valid to resume | `TestCanceled` |
| A model-written path like `../../etc/passwd` or a symlink out | `os.Root` refuses it inside the open call, so there is no check-then-open race | `TestEscapesAreRefused` |
| A planted symlink at the temp name of a write | Temp files get a random name and `O_EXCL` | `TestWriteOverSymlinkReplacesTheLink` |
| Escape codes in model output repainting the approval prompt | Control and bidi characters are escaped; long content shows its full size and how much is hidden | `TestApprovalShowsEverythingSafely` |
| Credentials in a gateway URL | Error messages carry kind, status, request id and the API's message, never the URL | `TestTransportError` |

## Design decisions

**The engine does not import a provider SDK.** It builds an `llm.Request`
and reads an `llm.Response`. The Claude adapter is under 250 lines, and a
second provider is another adapter, not a change to the loop. It also means
every engine behaviour above is tested without a network or an API key.

**Thinking blocks round-trip untouched.** Claude signs its thinking blocks
and checks the signature when they come back. The engine keeps them as
opaque blocks and never edits history, so the transcript stays append-only.
That also keeps the prompt cache prefix stable from turn to turn.

**Tool order is fixed.** The registry sends tools in registration order, and
schemas are generated with sorted keys. The tool list is byte-identical on
every turn, which is what prompt caching needs.

**Tool errors are data, not exceptions.** A failing tool is something the
model can work around: read another file, fix its input. Only the model
failing for good, or the caller's context, ends a run with an error.

**Every tool_use gets a tool_result.** Even on cancel. A transcript with an
unanswered call cannot be sent to the API again, so `Result.Transcript` is
always resumable with `RunMessages`.

## Quick start

```sh
make build
export ANTHROPIC_API_KEY=...

bin/wayne -dir ~/code/project "how are requests routed? cite files"
bin/wayne -dir . -write "add a section on configuration to README.md"
bin/wayne -trace run.jsonl -v "find every TODO and group them by package"
```

| Flag | Default | |
|---|---|---|
| `-dir` | `.` | workspace the agent can see |
| `-write` | off | add `write_file`; every write asks `y/N` first |
| `-yes` | off | approve writes without asking |
| `-model` | `$WAYNE_MODEL` or `claude-opus-5` | |
| `-effort` | API default | `low` … `max` |
| `-max-steps`, `-max-tokens`, `-timeout` | 25, none, 10m | the run's budget |
| `-trace` | none | JSONL file, one event per line |

Exit codes: 0 answered, 1 failed or canceled, 2 usage, 3 stopped by a budget,
a refusal or truncation.

## As a library

```go
weather := tool.New("weather", "Current weather for a city.",
    func(ctx context.Context, in struct {
        City string `json:"city" desc:"City name"`
    }) (string, error) {
        return lookup(ctx, in.City)
    }, tool.ReadOnly())

tools, _ := tool.NewRegistry(weather)
engine, _ := wayne.New(wayne.Config{
    Model:    anthropic.New(anthropic.Config{}),
    Tools:    tools,
    Budget:   wayne.Budget{MaxSteps: 10, MaxDuration: time.Minute},
    Observer: wayne.JSONL(os.Stderr),
})
res, err := engine.Run(ctx, "Do I need an umbrella in Bengaluru?")
```

[`example_test.go`](example_test.go) runs the same thing offline against the
scripted model.

## Tests

```sh
make test    # go vet + go test -race, all offline
```

The adapter tests run the real SDK against a fake Messages API server, so
they check the JSON on the wire: tool schemas, `tool_result` grouping,
thinking signatures, cache control, effort.

## Roadmap

1. **Run engine** (this): loop, budgets, tools, approvals, events, CLI.
2. **Streaming and context management**: stream tokens to the observer;
   clear old tool results and compact long transcripts.
3. **Durable runs**: checkpoint after every step, resume after a crash,
   idempotency keys so a retried step never repeats a side effect.
4. **MCP client**: load tools from any MCP server.
5. **Sub-agents**: a tool that runs another engine with its own budget.
6. **More providers**: an OpenAI-compatible adapter, so Ollama and local
   models plug in.
7. **Evals**: replay tasks, grade outcomes, catch regressions in CI.
