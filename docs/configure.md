# Configuration

Everything WAYNE can be told, in one place. There are three ways in: the
`wayne` command line, the Go library, and the MCP server file.

## The `wayne` command

```
wayne [flags] task...
wayne -resume run.wal [flags]
```

| Flag | Default | Meaning |
|---|---|---|
| `-dir` | `.` | The workspace: the one directory the agent can see. Paths outside it, `..` and symlinks that point out are refused. |
| `-write` | off | Adds `write_file`. Each write shows its full input and asks you to type a random four-character code. |
| `-yes` | off | Approves writes without asking. For unattended runs in a directory you can afford to lose. |
| `-provider` | `$WAYNE_PROVIDER`, else `anthropic` | `anthropic`, `openai`, or `ollama` (any OpenAI-compatible server, with `-base-url`). |
| `-model` | `$WAYNE_MODEL`; `claude-opus-5` for `anthropic` | Required for `openai` and `ollama`. |
| `-base-url` | provider default | API root. For `ollama` the default is `http://localhost:11434/v1`. Point it at VEIL to put a firewall in front. |
| `-effort` | API default | `low`, `medium`, `high`, and for `anthropic` `xhigh`, `max`. |
| `-max-steps` | 25 | Model calls before the run gives up. |
| `-max-tokens` | none | Token budget for the whole run, cached tokens included. |
| `-timeout` | 10m | Wall-clock budget for the run. |
| `-trace` | none | Write a JSON-lines trace of the run to this file. |
| `-v` | off | Print tool output too, and MCP server stderr. |
| `-stream` | on | Print the model's text as it is written. |
| `-compact-at` | 200000 | When a turn's context passes this many tokens, the model summarizes the run and it continues from the summary. `0` never. |
| `-journal` | none | Record the run in this file so it can be resumed. |
| `-resume` | none | Continue the run in this file. Pass the same `-dir`, `-write` and `-mcp`. |
| `-mcp` | none | A JSON file of MCP servers whose tools the agent gets. |
| `-explore` | off | Adds `explore`, a read-only sub-agent for wide searches (15 steps, 5 minutes). |
| `-version` | | Print the version and exit. |

`wayne-eval` has its own flags, listed under [Evals](#evals).

**Environment**

| Variable | Used by |
|---|---|
| `ANTHROPIC_API_KEY` | `-provider anthropic`. The Claude SDK reads it. |
| `ANTHROPIC_BASE_URL` | `-provider anthropic`: the API root. When it, or `-base-url`, is set, `eager_input_streaming` is turned off, because gateways in front of the API may reject the field. |
| `OPENAI_API_KEY` | `-provider openai` only. It is never sent to `ollama` or to a proxied server. |
| `WAYNE_PROVIDER`, `WAYNE_MODEL` | Defaults for `-provider` and `-model`. |

**Exit codes**

| Code | Meaning |
|---|---|
| 0 | The model answered. |
| 1 | The run failed or was canceled. |
| 2 | Usage error. |
| 3 | Stopped by a budget, a refusal or a truncation. |

## The Go library: `wayne.Config`

Only `Model` is required.

| Field | Default | Meaning |
|---|---|---|
| `Model` | | An `llm.Model`: `anthropic.New`, `openai.New`, `scripted.New` for tests, or your own. |
| `Tools` | none | A `*tool.Registry`. |
| `System` | none | The system prompt. |
| `Budget.MaxSteps` | 25 | Model calls. An agent with no step limit is a bug waiting to happen, so `0` means 25. |
| `Budget.MaxTokens` | none | Tokens across all model calls. |
| `Budget.MaxDuration` | none | Wall clock for the run. On `Resume` it applies to that call only. |
| `MaxTokens` | 16000 | The cap on one model turn. A turn cut off by it is asked again with double the cap. |
| `MaxTokensCeiling` | 64000 | The most a retried turn may ask for. |
| `Stream` | off | Pass each fragment of a turn to the observer as `delta` events. Needs a model that implements `llm.Streamer`. |
| `CompactAt` | none | Summarize and restart the context past this many tokens. |
| `CompactPrompt` | `wayne.DefaultCompactPrompt` | The summarization prompt. |
| `ToolTimeout` | 2m | For tools that do not set their own. |
| `MaxParallel` | 8 | How many read-only calls run at once. |
| `MaxToolOutput` | 32 KiB | A tool result is truncated to this, so one huge read cannot fill the context. |
| `Approver` | none (denies) | Decides on tools marked `NeedsApproval`. `wayne.AllowAll` and `wayne.DenyAll` are provided. |
| `Observer` | none | Receives every event, from one goroutine at a time. `wayne.JSONL(w)` writes the trace; `wayne.Observers(a, b)` combines observers. |

Per run: `engine.Run(ctx, task, wayne.WithJournal(j), wayne.WithObserver(o))`.
`engine.Resume(ctx, j)` continues a journaled run. `engine.RunMessages` starts
from an existing transcript.

**Tool options** (`tool.New(name, description, fn, options...)`)

| Option | Meaning |
|---|---|
| `tool.ReadOnly()` | Safe to run in parallel with other read-only calls, and to run again after a crash. |
| `tool.Idempotent()` | May be run again after a crash. `tool.CallKey(ctx)` is the same key on the repeat, so an API that dedupes on it does the work once. |
| `tool.NeedsApproval()` | Goes through the `Approver`. No approver means denied. |
| `tool.Timeout(d)` | This tool's own timeout. |

A tool with none of these runs alone, in order, and is not run again after a
crash.

**Sub-agents**: `wayne.SubAgent(name, description, childEngine, opts...)` makes
a second engine a tool. Its tokens count against the parent's budget, its
approvals go to its own approver or the parent's, and nesting stops at depth 3.

## MCP servers file

The `mcpServers` shape other MCP clients use, plus two WAYNE fields.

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

| Field | Meaning |
|---|---|
| `command`, `args`, `env`, `dir` | A stdio server. It gets `PATH`, `HOME`, `USER` and a few like them, plus what `env` lists. WAYNE's own environment, and with it your API keys, stays out. |
| `type: "http"`, `url`, `headers` | A Streamable HTTP server. Redirects to another origin are refused. |
| `trust` | Off by default. When set, a tool's `readOnlyHint` lets it run without approval and in parallel, and `idempotentHint` lets it run again after a crash. Off, every call asks and nothing runs again. |
| `tools` | An allowlist of the server's own tool names. |

`${VAR}` and `${VAR:-default}` come from the environment. A variable that is
missing and has no default is an error, so a token that is not set fails loudly
instead of sending `Bearer `. A tool is offered to the model as
`server__tool`, with characters outside `[a-zA-Z0-9_-]` cleaned and the name cut
to 64 characters.

To put VEIL in front of a stdio server, make the command `veil` and the server
its argument: `"command": "veil", "args": ["-c", "veil.toml", "mcp", "wrap",
"--name", "github", "--", "github-mcp-server", "stdio"]`. See
[deploy.md](deploy.md).

## Evals

`wayne-eval -cases cases.json [flags]`

| Flag | Default | Meaning |
|---|---|---|
| `-cases` | required | A JSON file of cases. |
| `-record DIR` | none | Run live and save each trial's model calls as cassettes in `DIR`. |
| `-replay DIR` | none | Replay cassettes instead of calling a model: offline, free, deterministic. |
| `-baseline FILE` | none | A report to compare with. A case that does worse fails the run. |
| `-out FILE` | none | Write this run's report as JSON, for the next baseline. |
| `-trials`, `-min-pass` | 1, 1.0 | Trials per case, and the share that must pass. |
| `-parallel` | 1 | Trials at once. |
| `-max-steps`, `-timeout` | 20, 5m | Per trial. |
| `-provider`, `-model`, `-base-url`, `-effort` | as `wayne` | The model for a live run. |
| `-keep` | off | Keep each trial's workspace for inspection. |
| `-version` | | Print the version. |

A case is `{"name", "task", "write", "files", "checks"}`. Checks:
`output_contains`, `output_matches`, `file_equals`, `file_contains`,
`file_missing`, `status`, `called`, `not_called`, `max_steps`, `max_tokens`,
`judge`. A replay is compared with the baseline on pass rate, mean tokens (more
than 25% up fails) and mean steps (more than 50% up fails), and a baseline case
that was not run fails too.
