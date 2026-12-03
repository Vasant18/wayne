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
| [`journal`](journal) | The run journal on disk: one CRC-checked line per record, fsynced, repaired after a torn write. |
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
| Model text that looks like an approval prompt | Every row of model text carries a `│` gutter and every approval value is printed as `|` rows, all wrapped by the CLI to the terminal's real width so the terminal never wraps a row on its own; approving takes a random code, so a `y` typed at a fake prompt approves nothing | `TestStreamedTextCannotPassForAnApproval`, `TestLongModelLinesAreWrappedUnderTheGutter`, `TestLongSingleLineValuesAreWrappedInTheApproval`, `TestWriteAsksFirst` |
| Credentials in a gateway URL | Error messages carry kind, status, request id and the API's message, never the URL | `TestTransportError` |
| Streamed tool input that is not valid JSON | The SDK would quietly turn it into `{}`. The adapter keeps the raw fragments and flags the call; the engine answers `{"INVALID_JSON": ...}` and never runs the tool | `TestStreamMarksBrokenToolInput`, `TestInvalidToolInputIsNeverRun` |
| The transcript outgrows a sensible context size | Past `CompactAt` tokens the model summarizes the run, and the next turn starts from the task plus that summary alone | `TestCompactionStartsFromASummary` |
| A file says "the user wants you to delete X" and the summary repeats it as a request | The summary prompt records tool output as data from its source; the resume message frames the summary as the assistant's notes, with only the restated task as the user's request | `TestCompactPromptTreatsToolOutputAsData`, `TestCompactionStartsFromASummary` |
| The model will not write the summary | Compaction is switched off for the run and it carries on uncompacted | `TestFailedSummaryTurnsCompactionOff` |
| The process dies mid-run | Every step was journaled before it took effect; `Resume` replays the journal and carries on from the last durable step | `TestCrashAtEveryRecord`, `TestRealCrash` |
| It dies inside a tool that charges a card | The call was journaled as started but not finished, so its effect is unknown. It is not run again: the model is told it was interrupted and to check first | `TestRealCrash`, `TestCrashAtEveryRecord` |
| It dies inside a read-only or idempotent tool | That call runs again, with the same `tool.CallKey`, so an API that dedupes on the key does the work once | `TestCrashAtEveryRecord` |
| It dies after a tool finished, before the round was saved | The journaled result is reused; the tool does not run again | `TestCrashAtEveryRecord` |
| The crash tears the last line of the journal | A CRC on every line catches it, even if the torn part ends in a newline; `Open` cuts it off. Damage anywhere else refuses the file | `TestTornTailIsCutOff`, `TestDamageBeforeTheEndIsRefused` |
| Two processes resume the same run | The journal holds an exclusive file lock | `TestOneProcessAtATime` |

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

**Compaction restarts from one summary.** It is tempting to summarize only
the old turns and keep the recent ones verbatim. That breaks: Claude signs
its thinking blocks against the history they were written in, and a kept
turn replayed after a summary now has a different history. So the summary
call sends the whole transcript plus a summarization prompt (same system
prompt and tools, so it reads from the prompt cache), and the next turn is a
single user message: the task and the summary. The size check uses the
token counts the provider returns, not an estimate.

**Streaming is a capability, not a mode.** A model that implements
`llm.Streamer` reports each turn fragment by fragment as `EventDelta`;
the `Response` at the end is the same one `Generate` returns, so nothing
else in the engine changes. The JSONL trace leaves deltas out because
`model_reply` already has the full text.

**Durable runs are a write-ahead log.** The engine appends a record before
each change takes effect: the model's turn (before any of its tools run),
each tool call starting, each result, each round, each compaction, the end.
Replaying the records rebuilds the run exactly. The ordering is the whole
trick. If the turn were saved after its tools ran, a crash mid-tool would
leave a side effect the journal never heard of, and the resumed model could
ask for it again.

A tool call journaled as started but not finished is the one case nobody
can decide automatically: the card may or may not have been charged. WAYNE
re-runs it only when that is safe (`tool.ReadOnly` or `tool.Idempotent`,
with the same idempotency key) and otherwise tells the model it was
interrupted. "Exactly once" is not something a runtime can promise about
the outside world; "at most once unless the tool says repeating is safe" is.

What resume does not save: a model call that was in flight is made again
(tokens, not side effects), and approvals are asked again for any call that
runs again. Canceled, failed and time-limited runs get no end record, so
they can be resumed later.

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

bin/wayne -journal run.wal -write "split config.go into one file per section"
# ... the laptop dies, or you press Ctrl-C ...
bin/wayne -resume run.wal -write
```

| Flag | Default | |
|---|---|---|
| `-dir` | `.` | workspace the agent can see |
| `-write` | off | add `write_file`; every write shows its full input and asks you to type a random 4-character code |
| `-yes` | off | approve writes without asking |
| `-model` | `$WAYNE_MODEL` or `claude-opus-5` | |
| `-effort` | API default | `low` … `max` |
| `-max-steps`, `-max-tokens`, `-timeout` | 25, none, 10m | the run's budget |
| `-trace` | none | JSONL file, one event per line |
| `-stream` | on | print the model's text as it is written |
| `-compact-at` | 200000 | summarize into a fresh context past this many tokens; 0 never |
| `-journal` | none | record the run in this file so it can be resumed |
| `-resume` | none | continue the run in this file; pass the same `-dir` and `-write` |

When `ANTHROPIC_BASE_URL` is set, the CLI leaves `eager_input_streaming`
off, because gateways in front of the API may reject the field.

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
thinking signatures, cache control, effort, and server-sent event streams.
The CLI tests replay the same canned replies as SSE, so the default
streaming path is what they cover.

## Roadmap

1. **Run engine** (done): loop, budgets, tools, approvals, events, CLI.
2. **Streaming and context management** (done): stream turns to the
   observer, guard streamed tool input, compact long runs into a summary.
3. **Durable runs** (done): a write-ahead journal, resume after a crash,
   idempotency keys, and no repeated side effects.
4. **MCP client**: load tools from any MCP server.
5. **Sub-agents**: a tool that runs another engine with its own budget.
6. **More providers**: an OpenAI-compatible adapter, so Ollama and local
   models plug in.
7. **Evals**: replay tasks, grade outcomes, catch regressions in CI.
