# Wayne

**The runtime for AI agents you can leave running.**

Wayne runs an agent's loop (ask the model, run the tools it asked for, repeat)
and adds what a company needs before it lets an agent work unattended: hard
budgets, approval for risky actions, a journal that survives a crash, an audit
trace, and evals that catch a regression in CI. It is a Go library and two
commands. There is no framework to adopt: your tools are Go functions, and the
engine is one struct.

It is for the developer, or the small managed-service provider, who builds
agents for a business and has to answer "what happens when it goes wrong?".

![Where Wayne sits: your service, the model, your tools and MCP servers](docs/diagrams/where-it-sits.png)

## Using it

**Day 1: build and run.** Write each tool as a Go function. Mark what is safe:
read-only tools run in parallel, tools that change things run one at a time,
and tools that cost money or send mail ask first. Give the run a budget. The
agent runs; the trace says what it did.

**Day 30: living with it.** Approvals are answered by a person or a policy. A
weekly job replays the evals and fails if a change made the agent worse. When
the service is restarted, the runs that were open carry on from their journals.
Token use, denials and tool errors are one `jq` away in the trace.

**The bad day.** The host loses power in the middle of a payment tool. On
restart the run resumes: the call that finished keeps its result, a read-only
call that had started runs again, and the payment, whose outcome nobody knows,
is not run again: the model is told it was interrupted and asked to check. No
customer is charged twice.

## Quick start

No account and no API key: these run against a scripted model.

```sh
git clone https://github.com/Vasant18/Wayne && cd Wayne
go run ./examples/support-desk
```

```text
task: the customer on order A-1001 says it arrived late
  step 1  lookup_order {"order_id":"A-1001"}
          -> order A-1001: 1 chair, $480, delivered 3 days late
  step 2  refund {"order_id":"A-1001","amount":20,"reason":"arrived late"}
          approval for refund: approved
          -> refunded $20 on order A-1001
  step 3  refund {"order_id":"A-1001","amount":480,"reason":"goodwill"}
          approval for refund: denied
          -> denied: refunds over $50 need a manager

status: done after 4 steps and 3 tool calls
answer: I refunded $20 for the late delivery. A $480 refund needs a manager, so I left it for them.
refunded in total: $20
audit trace: 18 events, one JSON line each
```

A policy approved the small refund and told the model why it refused the large
one. Now kill a run in the middle and resume it:

```sh
go run ./examples/resume
```

```text
first run, killed while the report is built
  status: failed (wayne: step 2: wayne: journal: the process died)
second run, resumed from the journal on disk
  recovered build_report: interrupted; running again, because it is read-only or idempotent
  status: done
  answer: Invoice sent and the report is ready.
invoices sent: 1
reports built: 2 (a read-only call is safe to run again)
```

The invoice, which cannot be undone, went out once. The report, which only
reads, ran again.

**The command line**, against a real model:

```sh
# release tarball, or: make build   (Go 1.27+)
export ANTHROPIC_API_KEY=...
wayne -dir ~/code/project "how are requests routed? cite files"
wayne -dir . -journal run.wal -write "split config.go into one file per section"
wayne -resume run.wal -dir . -write              # after a crash or Ctrl-C
wayne -mcp servers.json "list the open issues labelled bug"
wayne -provider ollama -model qwen3 "what does main.go do?"
```

With `-write` the agent can change files, and every write shows its whole input
and asks you to type a random code. `-version` prints the build.

**As a library:**

```go
weather := tool.New("weather", "Current weather for a city.",
    func(ctx context.Context, in struct {
        City string `json:"city" desc:"City name"`
    }) (string, error) {
        return lookup(ctx, in.City)
    }, tool.ReadOnly())

tools, _ := tool.NewRegistry(weather)
engine, _ := wayne.New(wayne.Config{
    Model:  anthropic.New(anthropic.Config{}),   // or openai.New, for Ollama, vLLM, llama.cpp
    Tools:  tools,
    Budget: wayne.Budget{MaxSteps: 10, MaxDuration: time.Minute},
})
res, err := engine.Run(ctx, "Do I need an umbrella in Bengaluru?")
```

A Go struct becomes the tool's JSON Schema, and the model's input is checked
against it before your function runs. [`example_test.go`](example_test.go) runs
this offline.

## How it works

![The loop, and what happens around every tool call](docs/diagrams/the-loop.png)

One run is a loop. Each turn the model either answers or asks for tools. Read-only
tools run in parallel; anything else is a barrier, run alone and in order. Every
call gets a result, an error included, so the transcript is always valid to send
again. Hard limits end the run: 25 steps unless you say otherwise, plus tokens
and wall-clock time if you set them.

Four ideas make it safe to leave alone:

**Tools declare what they are.** `ReadOnly` runs in parallel and may be repeated.
`Idempotent` may be repeated with the same call key. `NeedsApproval` goes to an
approver, and no approver means denied. A tool with none of these runs alone and
is never repeated.

**The journal is written first.** Before each step takes effect, the engine
appends a record and fsyncs it: the model's turn, a call starting, a call's
result. After a crash the journal says exactly how far the run got.

![The journal, and what resume does at each point where a process can die](docs/diagrams/after-a-crash.png)

**A call whose outcome is unknown is not guessed.** If the process died inside a
tool that charges a card, the call was journaled as started and not finished.
Wayne will not run it again on its own. It tells the model the call was
interrupted and asks it to check. "Exactly once" is not something a runtime can
promise about the outside world; "at most once unless the tool says repeating is
safe" is.

**Everything from outside is data.** Tool results, MCP servers and files are
untrusted. The engine never believes an MCP server's claim that a tool is
read-only unless you set `trust`, and the command-line approval prompt cannot be
faked by model text.

## What it survives

Every row has a test, offline, against a scripted model. The full list of 51 is
in [docs/how-it-works.md](docs/how-it-works.md).

| It happens | What Wayne does |
|---|---|
| The process dies mid-run | Resume from the journal. A finished call keeps its result; a call that may have taken effect is not repeated. |
| The journal's last line is torn by the crash | A checksum on every line catches it and the line is cut off. Damage anywhere else refuses the file. |
| A turn is cut off at `max_tokens` mid-tool-call | The half turn is dropped, never run, and asked again with more room. |
| A tool hangs, panics or fails | It becomes an error result the model can react to; a timeout stops the wait. |
| A read and a write race | Reads run in parallel; a write is a barrier. |
| A model-written path leaves the workspace (`../`, a symlink) | Refused inside the open call, with no check-then-open gap. |
| Model text pretends to be an approval prompt | Model text carries a gutter, and approving takes a random code. |
| An MCP server swaps a tool's description after you looked | The tool list is read once, at connect. |
| An MCP server reads your environment | It gets `PATH`, `HOME`, `USER` and what its config lists. Your API keys stay out. |
| A sub-agent spends tokens the parent never sees | They count against the parent's budget, and it cannot skip the parent's approvals. |
| Two processes resume one run | The journal holds an exclusive lock. |
| A change makes the agent worse | Replay fails at the exact turn the request differs from the recording. |

## Tools, models and MCP

| | |
|---|---|
| **Models** | Anthropic (the official SDK, prompt caching on); any OpenAI-compatible server over plain `net/http`: OpenAI, Ollama, vLLM, llama.cpp, LM Studio. The engine speaks one neutral format, so a provider is one package. |
| **Files** | `tools/files` gives an agent list, read, search, write, delete and move inside one directory, enforced by `os.Root`. |
| **MCP** | Tools from any MCP server, over stdio or Streamable HTTP, on both the 2026 stateless protocol and the older handshake. Servers are untrusted by default: every call asks, nothing runs in parallel, nothing is repeated after a crash. |
| **Sub-agents** | A second engine as a tool. Twenty file reads stay in the child's context; only its answer comes back. |

The MCP file is the format other clients use, plus two fields, `trust` and
`tools` (an allowlist):

```json
{"mcpServers": {
  "github": {"command": "github-mcp-server", "args": ["stdio"],
             "env": {"GITHUB_PERSONAL_ACCESS_TOKEN": "${GITHUB_TOKEN}"},
             "tools": ["list_issues", "get_issue"]},
  "docs":   {"type": "http", "url": "https://docs.example.com/mcp",
             "headers": {"Authorization": "Bearer ${DOCS_TOKEN}"}, "trust": true}
}}
```

A `${VAR}` that is not set is an error, not an empty string, so a missing token
fails loudly instead of sending `Bearer `. Every setting is in
[docs/configure.md](docs/configure.md).

## Evals in CI

An eval against a live model is slow, costs money, and gives a different answer
each time, so it does not run on every commit. Wayne records a trial once: every
request the engine sent and every reply, in a cassette. Replaying costs nothing
and checks two things at once: the outcome, as it would live, and that each
request equals the recorded one, so a changed prompt, tool description or loop
fails at the exact turn it first shows.

```sh
make eval
```

```text
case                     pass    steps   tokens
ship-day                 1/1       2.0      220  ok
find-todo                1/1       2.0      220  ok
write-config             1/1       2.0      220  ok
no regressions against evals/baseline.json
```

Checks cover the answer, the files afterwards, which tools ran, steps, tokens,
and a model as judge. A case is graded on its pass rate over several trials, not
one lucky run. The cassettes here were recorded from scripted models, so they
test the engine, the tools and the prompts, not a model's skill; record your own
with `wayne-eval -record` against the model you run.

## Running it for real

Wayne is not a server. You deploy your own service that uses the engine
([`examples/service`](examples/service) is a complete template: start a task
over HTTP, wait for an approval over HTTP, resume open runs on start), or run
`wayne` per task from a scheduler or a container.

| | |
|---|---|
| **Install** | A release tarball for Linux or macOS (amd64, arm64) with `SHA256SUMS`, a 31 MB container image (`make docker`), or `make build`. |
| **Needs** | One or two cores, 512 MB, outbound HTTPS to the model, a directory for journals. |
| **Safety to set** | A budget on every run; `NeedsApproval` on anything that spends, sends or deletes; one directory for the files tool; `trust` off for MCP servers you did not write. |
| **Keys** | From the service's environment (a systemd `EnvironmentFile`, mode 0600). Never in a config file. |
| **Restarts** | `Restart=on-failure` is safe: a restarted service resumes open runs instead of repeating them. |
| **Upgrades** | Pin the version, replay the evals, finish or archive open journals first. |

Hosting patterns, a systemd unit, an example for a 50-person company and sizing
are in [docs/deploy.md](docs/deploy.md). What to watch, what each way a run can
end means, and a failure table are in [docs/operate.md](docs/operate.md).

The settings customers change most:

| Setting | Default | |
|---|---|---|
| `Budget.MaxSteps` / `-max-steps` | 25 | Model calls per run. |
| `Budget.MaxTokens` / `-max-tokens` | none | Tokens across the run. |
| `Budget.MaxDuration` / `-timeout` | none / 10m | Wall clock. |
| `ToolTimeout` | 2m | For tools that set none. |
| `MaxToolOutput` | 32 KiB | A tool result is cut here so one read cannot fill the context. |
| `CompactAt` / `-compact-at` | none / 200000 | Summarize past this many tokens. |
| `Approver` | none | Without one, every `NeedsApproval` call is denied. |

## Works with the rest of the stack

![A production setup: the agent behind VEIL, Rewind under its tools, ARK for history](docs/diagrams/in-production.png)

Wayne is the runtime. The same author's other security tools plug into it:

- **[VEIL](https://github.com/Vasant18/Veil)** is a firewall for AI traffic. Point
  `-base-url` or `ANTHROPIC_BASE_URL` at it to redact secrets, pin tools and cap
  tokens; put an MCP server behind `veil mcp wrap`; with AgentShield, give the
  agent an identity and a policy of what it may call.
- **[Rewind](https://github.com/Vasant18/Rewind)** wraps the tools that change
  files (`rec.Wrap(...)`) and can restore the workspace to before any step.
- **[ARK](https://github.com/Vasant18/ARK)** stores Rewind's history on immutable,
  replicated storage when it has to outlive the host.

## Security model

Wayne protects against a model, a tool result or an MCP server pushing the agent
past what you allowed: tools that were denied, files outside the workspace,
prompts faked to look like approvals, a repeated side effect after a crash,
secrets leaking to an MCP server. It does not make a tool you wrote safe, it
cannot kill a goroutine that ignores its context (it stops waiting and the
goroutine leaks until the tool returns), and it cannot make an outside system
act once. Report a vulnerability through the repository's **Security** tab; see
[SECURITY.md](SECURITY.md).

## Measured

Apple-silicon laptop, scripted model, `go test -bench`:

| | |
|---|---|
| The engine, for 3 model turns and 3 tool calls | about 60 µs |
| One durable journal record (written and fsynced) | about 2.5 ms |
| A whole 3-step run with a file journal (13 records) | about 36 ms |

The engine is never the bottleneck; the model is. The journal's fsync is the one
fixed cost per step, and it is what buys the ability to resume. 148 tests run
offline, among them a crash test at every journal record and a real process
killed inside a tool.

## In this repository

| | |
|---|---|
| [`learn/`](learn) | The whole loop in one function of 133 lines. Read it first. |
| [`wayne`](.) | The engine: loop, budgets, approvals, journal, events. |
| [`tool`](tool), [`tools/files`](tools/files), [`journal`](journal) | Typed tools; files in one directory; the on-disk journal. |
| [`llm`](llm) | The neutral model interface and the Anthropic, OpenAI-compatible and scripted models. |
| [`mcp`](mcp) | The MCP client. |
| [`eval`](eval), [`evals`](evals) | Evals, cassettes and the example baseline. |
| [`cmd/wayne`](cmd/wayne), [`cmd/wayne-eval`](cmd/wayne-eval) | The commands. |
| [`examples`](examples) | Three programs that run offline: a support agent, a killed and resumed run, an HTTP service. |

## Status

Early release, v0.1.0: used on its own test suite and examples, not audited, and
no real model runs in CI. What is planned and what is missing is in
[docs/roadmap.md](docs/roadmap.md). Detail: [how it works](docs/how-it-works.md) ·
[configure](docs/configure.md) · [deploy](docs/deploy.md) ·
[operate](docs/operate.md) · [changelog](CHANGELOG.md) ·
[contributing](CONTRIBUTING.md). MIT licence.
