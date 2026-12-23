# WAYNE Engine

Agent execution infrastructure, in Go.

An agent is a loop: ask the model what to do, run the tools it asks for,
give it the results, repeat until it answers. That loop fits in one
function ([`learn/agent.go`](learn/agent.go)). Everything else in this repo
is about running it safely: a model that never stops, a tool that hangs or
panics, a turn that gets cut off halfway through a tool call, a tool that
deletes things, and a run you need to explain afterwards.

## Architecture

![WAYNE's architecture](docs/diagrams/wayne-architecture.svg)

The engine runs the loop below. It speaks only its own `llm` types, so a model
is an adapter, and every behaviour in the table further down is tested offline
against a scripted model. Tools are typed Go functions or come from MCP servers;
every step is journaled before it takes effect, so a crashed run resumes without
repeating a side effect.

| | |
|---|---|
| [The packages, and what uses what](docs/diagrams/components.svg) | ![](docs/diagrams/components.svg) |
| [A durable run: journaled before it acts, resumed after a crash](docs/diagrams/durable-run.svg) | ![](docs/diagrams/durable-run.svg) |

The PlantUML sources and the Excalidraw file are beside the renders in
[docs/diagrams](docs/diagrams).

## Layout

| Package | What it is |
|---|---|
| [`learn/`](learn) | The whole agent loop in one readable function, straight on the Claude SDK. Read it first. |
| [`llm`](llm) | Provider-neutral messages, tool specs, usage, stop reasons and error kinds. The engine only speaks this. |
| [`llm/anthropic`](llm/anthropic) | Claude adapter on the official Go SDK. Prompt caching on, errors classified, URLs kept out of messages. |
| [`llm/openai`](llm/openai) | Chat Completions adapter on `net/http`, for OpenAI and every server that copies its API: Ollama, vLLM, llama.cpp, LM Studio. |
| [`llm/scripted`](llm/scripted) | A fake model that replays turns. Every engine test runs offline with it. |
| [`tool`](tool) | Typed tools: a Go struct becomes the JSON Schema, and input is checked against that schema before your function runs. |
| [`wayne`](.) | The engine: loop, budgets, parallel tool dispatch, approvals, timeouts, events. |
| [`tools/files`](tools/files) | list, read, search, write, delete and move inside one directory, enforced by `os.Root`. |
| [`journal`](journal) | The run journal on disk: one CRC-checked line per record, fsynced, repaired after a torn write. |
| [`mcp`](mcp) | MCP client: tools from any MCP server, over stdio or Streamable HTTP, on both the 2026 stateless protocol and the older handshake. |
| [`eval`](eval) | Evals: cases, checks, an LLM judge, reports, baseline comparison, and cassettes that record a trial's model calls and replay them offline. |
| [`cmd/wayne`](cmd/wayne) | CLI: run a task on a directory, with a live log, write approval and a JSONL trace. |
| [`cmd/wayne-eval`](cmd/wayne-eval) | Runs eval cases live, records them, or replays them in CI against a baseline. |
| [`evals`](evals) | Example cases, their cassettes and the baseline report CI compares with. |

## The loop

![The loop](docs/diagrams/loop.svg)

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
| An MCP server may speak the 2026-07-28 protocol, the older `initialize` handshake, or be slow to start | `server/discover` goes first. An answer, or an error only a modern server sends, means modern; any other error means legacy and gets the handshake. A stdio server that stays silent past `ProbeTimeout` is sent `initialize` as well, and whichever succeeds wins, so a slow `npx` start is not mistaken for a legacy server | `TestLegacyServerGetsTheHandshake`, `TestSilentLegacyServerAfterTheProbeTimeout`, `TestSlowModernServerIsNotMistakenForLegacy`, `TestNoCommonVersion`, `TestHTTPLegacy` |
| An MCP server says its tool is read-only | Annotations are the server's claim. Unless the server is marked `trust`, every call asks for approval, runs alone, and is not re-run after a crash | `TestAnnotationsNeedTrust`, `TestEngineRunsMCPTools`, `TestMCPToolsAskFirst` |
| A server swaps a tool's description after you started | The tool list is read once, at connect; change notifications are not listened to | `TestModernServer` |
| A third-party server reads your environment | A stdio server gets `PATH`, `HOME`, `USER` and a few like them, plus what its config lists. `ANTHROPIC_API_KEY` and the rest stay out | `TestSubprocessGetsOnlyTheBaseEnvironment` |
| A server dies mid-call | The call fails as "not known whether it took effect", with the server's last stderr. The next call starts a fresh process, at most 3 times | `TestServerCrashMidCall`, `TestRestartsAreLimited` |
| A server call hangs | The engine's tool timeout cancels it: `notifications/cancelled` on stdio, a closed stream on HTTP. The connection stays usable | `TestTimeoutCancelsTheCall` |
| A server writes a line that never ends | Anything over 32 MiB stops the server instead of eating memory | `TestOversizedMessageKillsTheServer` |
| A token in the server URL, or a redirect to another host | Errors drop the URL; redirects to another origin are refused, so configured headers never reach a host you did not name | `TestHTTPErrorsKeepTheURLOut`, `TestRedirectToAnotherOriginIsRefused` |
| `${TOKEN}` in the config is not set | Loading fails, rather than sending `Bearer ` | `TestParseConfigErrors`, `TestBadMCPConfigStopsTheRun` |
| A tool name a model API rejects, or two that clash once cleaned | Names become `server__tool` in `[a-zA-Z0-9_-]`, max 64; a shortened or clashing name gets a hash suffix | `TestToolNamesAndAllowlist` |
| A legacy HTTP server forgets the session | A 404 means it never ran the request, so WAYNE handshakes again and resends once | `TestHTTPLegacy` |
| A local server leaves tool call ids out, or ends a tool call with `finish_reason: "stop"` | Missing ids are made up, unique per turn; any tool call in the turn makes it a tool-use turn | `TestResponseMapping`, `TestOllamaProvider` |
| Tool arguments that are not a JSON object | The call is flagged, as with Claude's streamed input, and the engine refuses to run it | `TestResponseMapping`, `TestStreamFromLooseServers` |
| A server streams every tool call at index 0, or with no index | A fragment with a new id starts a new call; one without an id continues the last | `TestStreamFromLooseServers` |
| `OPENAI_API_KEY` is set and the model is local | The adapter never reads the environment. Only `-provider openai` sends that key, so it cannot leak to a local or proxied server | `TestOllamaProvider` |
| The stream dies halfway, or sends its error as a data line | An error, never half a turn; a failure before the first byte is retried | `TestStreamFailures` |
| 429, 5xx or no connection from a Chat Completions server | Retried twice with backoff, or as long as `Retry-After` says; other 4xx are not retried. Errors name the host, never the URL | `TestErrors`, `TestTransportErrorKeepsTheKeyOut` |
| A change to a prompt, a tool or the loop alters what the model is sent | Replay fails at the first turn whose request differs from the recording, and shows both sides: `message 3 (user): block 1 (tool_result) text: recorded "…friday", now "…monday"` | `TestReplayCatchesDrift`, `TestReplayFailsOnDrift` |
| A change makes the agent stop sooner | Recorded turns that were never asked for fail the trial | `TestReplayFailsWhenTheRunStopsEarly` |
| A case quietly gets worse | Against a baseline report, any drop in pass rate fails, so do mean tokens up 25% or steps up 50%, and so does a baseline case that was not run, so deleting a case does not hide it | `TestCompare` |
| Models are not deterministic | `-trials N` with `-min-pass`: a case is graded on its pass rate, not one lucky run | `TestRunGradesTrials` |
| An eval that writes files | Every trial gets a fresh temporary workspace, removed afterwards; writes are approved without asking only there, and case files cannot point outside it | `TestWorkspacesAreRemoved`, `TestBadCases` |
| The agent's answer tries to talk the judge into a PASS | The answer and the files reach the judge inside tags marked as data. A judge is still a model: exact checks come first, the judge for what they cannot say | `TestJudge` |
| A sub-agent spends tokens the parent's budget never sees | The child's tokens count toward the parent's `MaxTokens`, the child may use only what the parent has left, and they are journaled with the call, so a resumed run still counts them | `TestSubAgentTokensCountAgainstTheParent`, `TestSubAgentTokensAreJournaled` |
| A write is delegated to a sub-agent to get around its approval | The child's calls go to its own approver, or else the parent's; the prompt names the sub-agent | `TestSubAgentUsesTheParentsApprover` |
| An agent can reach itself as a sub-agent | Nesting stops at `MaxAgentDepth` (3) with an error result | `TestSubAgentsCannotNestForever` |
| A sub-agent runs out of steps, tokens or time | The parent gets an error result with the child's status and last output, and decides what to do | `TestSubAgentTokensCountAgainstTheParent` |
| What did the sub-agent actually do? | Its events reach the parent's observer and the trace, tagged `"agent": "researcher/fetcher"`; the CLI shows them indented | `TestSubAgentEventsReachTheParent`, `TestExploreSubAgent` |
| Several independent investigations | A child whose tools are all read-only and need no approval is read-only itself: it runs in parallel with the others, and a crashed run may run it again. This is checked each time, against the tools the child has then; a child that can reach itself is not read-only | `TestReadOnlyChildrenRunInParallel`, `TestSubAgentsCannotNestForever` |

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

**MCP tools are untrusted by default.** An MCP server is code someone else
wrote, and everything it says, its tool descriptions and its annotations
included, ends up in front of the model or decides what runs unasked. So
WAYNE believes none of it unless the config says `"trust": true`: every
call goes through the approver, nothing runs in parallel, and nothing is
re-run after a crash. Trusted, a `readOnlyHint` tool runs without asking.
The tool list is a snapshot from connect time, so a server cannot change
what a tool says it does after you looked at it.

The MCP client is written against the spec, with no SDK. Revision
2026-07-28 made the protocol stateless (no handshake, no sessions; each
request carries its version in `_meta`), but most servers still speak the
2025 handshake, so the client speaks both and settles which per server. What
it does not do: OAuth sign-in (put a token in `headers`), elicitation and
other mid-call user input, sampling, roots, resources, prompts, change
subscriptions, and the HTTP+SSE transport deprecated in 2025. Image, audio
and binary results reach the model as a one-line description, because tool
results here are text.

**A sub-agent is a tool.** `wayne.SubAgent` wraps a second engine (its
own model, tools, prompt and budget) as a tool with one input, the task.
So timeouts, approval, parallel dispatch and the journal treat it like any
other tool, and the engine loop did not change. The child starts from the
task alone and only its answer comes back, which is the point: twenty file
reads stay in the child's context, not the parent's. What a sub-agent
cannot do is get around its parent: tokens, approvals and nesting depth are
all inherited. Its run is not journaled on its own; after a crash a
read-only child starts over, and one with side effects is reported as
interrupted, like any other tool.

**A second provider is a second adapter.** `llm/openai` is the proof of
the first design decision: Chat Completions support is one package, and
the loop, budgets, journal, compaction, MCP and sub-agents work on it
unchanged. It is plain `net/http` rather than an SDK because the servers
that matter here, Ollama and friends, are only roughly compatible, and the
adapter has to be forgiving in exactly the places they differ. Claude's
thinking blocks are signed for Claude, so they are left out when a
transcript is sent to another provider. Token budgets and compaction rely
on the usage the server reports; a server that reports none (`-provider
ollama` asks for it with `stream_options`) leaves them blind.

**Evals replay, so CI can afford them.** An agent eval against a live model
is slow, costs money, needs a key and gives a different answer every
time, so it does not run on every commit. WAYNE records a trial once:
every request the engine sent and every response, in a cassette. Replaying
it needs no model, and it checks two things at once. The checks grade the
outcome, as they would live. And each request is compared with the
recorded one, so any change that alters what the model sees (a system
prompt, a tool description, a tool's output format, the loop's message
order) fails at the exact turn it first shows up. That failure is the
point: either it is a regression, or the change was intended and the
cassette is recorded again in the same commit, where review sees the diff.

The cassettes in `evals/` were recorded from scripted models, so they test
the engine, tools and prompts, not a model's skill. Record real ones with
`wayne-eval -record` against the model you care about, and commit them
with the baseline.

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

bin/wayne -mcp servers.json "list the open issues labelled bug"
bin/wayne -explore "which packages read the config, and how?"

bin/wayne -provider ollama -model qwen3 "what does main.go do?"
bin/wayne -provider openai -model gpt-5 "find the slowest test"   # OPENAI_API_KEY
bin/wayne -provider ollama -base-url http://gpu-box:8000/v1 -model llama-4 "..."  # vLLM, llama.cpp, LM Studio
```

`-explore` adds a read-only sub-agent the agent can hand wide searches to,
several at once.

`-mcp` takes the `mcpServers` file other MCP clients use, plus two
WAYNE fields: `trust` and `tools` (an allowlist of the server's tool names).

```json
{"mcpServers": {
  "github": {"command": "github-mcp-server", "args": ["stdio"],
             "env": {"GITHUB_PERSONAL_ACCESS_TOKEN": "${GITHUB_TOKEN}"},
             "tools": ["list_issues", "get_issue"]},
  "docs":   {"type": "http", "url": "https://docs.example.com/mcp",
             "headers": {"Authorization": "Bearer ${DOCS_TOKEN}"},
             "trust": true}
}}
```

`${VAR}` and `${VAR:-default}` come from your environment, and a missing
one is an error. Server stderr is shown with `-v`.

| Flag | Default | |
|---|---|---|
| `-dir` | `.` | workspace the agent can see |
| `-write` | off | add `write_file`; every write shows its full input and asks you to type a random 4-character code |
| `-yes` | off | approve writes without asking |
| `-provider` | `$WAYNE_PROVIDER` or `anthropic` | `anthropic`, `openai`, or `ollama` for any OpenAI-compatible server |
| `-model` | `$WAYNE_MODEL`, else `claude-opus-5` for anthropic | required for `openai` and `ollama` |
| `-base-url` | provider default | API root; `ollama` defaults to `http://localhost:11434/v1` |
| `-effort` | API default | `low` … `max` |
| `-max-steps`, `-max-tokens`, `-timeout` | 25, none, 10m | the run's budget |
| `-trace` | none | JSONL file, one event per line |
| `-stream` | on | print the model's text as it is written |
| `-compact-at` | 200000 | summarize into a fresh context past this many tokens; 0 never |
| `-journal` | none | record the run in this file so it can be resumed |
| `-resume` | none | continue the run in this file; pass the same `-dir`, `-write` and `-mcp` |
| `-mcp` | none | JSON file of MCP servers whose tools the agent gets |
| `-explore` | off | add `explore`, a read-only sub-agent for wide searches (15 steps, 5 minutes) |

When `ANTHROPIC_BASE_URL` or `-base-url` is set, the anthropic provider leaves `eager_input_streaming`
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

## Evals

```sh
make eval                                           # replay evals/ against evals/baseline.json, offline
bin/wayne-eval -cases evals/cases.json              # live, against $WAYNE_PROVIDER / -model
bin/wayne-eval -cases evals/cases.json -trials 5 -min-pass 0.8 -record evals/cassettes -out evals/baseline.json
```

A case is a task, the files it starts with, and checks:

```json
{"name": "write-config", "task": "Create config.yaml with exactly one line: port: 8080",
 "write": true, "files": {},
 "checks": [{"file_equals": {"path": "config.yaml", "content": "port: 8080"}},
            {"called": "write_file"}, {"max_steps": 3},
            {"judge": "The agent created config.yaml with only that line, and said so."}]}
```

Checks: `output_contains`, `output_matches`, `file_equals`, `file_contains`,
`file_missing`, `status`, `called`, `not_called`, `max_steps`, `max_tokens`,
`judge`. The judge is the trial's own model, so its verdict is recorded and
replayed with the rest; its tokens are not counted in the case's.

## Tests

```sh
make test    # go vet + go test -race, all offline
make eval    # the example evals, replayed
```

CI (`.github/workflows/ci.yml`) runs both on every push and pull request.

The adapter tests run the real SDK against a fake Messages API server, so
they check the JSON on the wire: tool schemas, `tool_result` grouping,
thinking signatures, cache control, effort, and server-sent event streams.
The CLI tests replay the same canned replies as SSE, so the default
streaming path is what they cover.

## Parts

| Part | Status | What it is |
|---|---|---|
| Run engine | done | loop, budgets, tools, approvals, events, CLI. |
| Streaming and context management | done | stream turns to the observer, guard streamed tool input, compact long runs into a summary. |
| Durable runs | done | a write-ahead journal, resume after a crash, idempotency keys, and no repeated side effects. |
| MCP client | done | tools from any MCP server, stdio or Streamable HTTP, 2026 stateless protocol and the 2025 handshake. |
| Sub-agents | done | a tool that runs another engine, bound by its parent's token budget and approvals. |
| More providers | done | an OpenAI-compatible adapter, so Ollama and local models plug in. |
| Evals | done | record tasks, replay them offline, grade outcomes, compare with a baseline in CI. |
