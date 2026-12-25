# Operating agents

What to watch, what the signals mean, and what to do when a run does not end
the way you wanted. [deploy.md](deploy.md) covers getting it running;
[configure.md](configure.md) lists every setting.

## The trace

Give the engine `wayne.JSONL(file)` as its observer (the command's `-trace`
flag does the same). Each event is one JSON line with a time, a step and the
fields for its type. Deltas are left out, since `model_reply` carries the full
text. Write errors are dropped, so tracing can never break a run.

| Event | Meaning | Fields worth reading |
|---|---|---|
| `run_start` | A run began, or `resumed: true` | `run_id`, `text` (the task) |
| `model_call` | A turn was asked for | `step`, `max_tokens` |
| `model_reply` | The turn came back | `stop_reason`, `usage`, `context_tokens`, `text` |
| `retry_turn` | A turn was cut off at `max_tokens` and is asked again with a bigger cap | `max_tokens` |
| `tool_start` | A tool call began | `tool`, `input`, `agent` (for a sub-agent) |
| `approval` | An approver answered | `tool`, `allowed` |
| `tool_end` | The call ended | `output`, `is_error`, `duration_ms` |
| `recovered` | On resume, what happened to a call that was in flight | `tool`, `text` |
| `compact` | The transcript was replaced by a summary | `context_tokens` |
| `run_end` | The run ended | `status`, `error`, `usage`, `duration_ms` |

Questions the trace answers, with `jq`:

```sh
jq -r 'select(.type=="run_end") | [.run_id, .status, .duration_ms] | @tsv' trace/*.jsonl
jq -r 'select(.type=="approval" and .allowed==false) | [.time, .tool] | @tsv' trace/*.jsonl
jq -r 'select(.type=="tool_end" and .is_error) | [.tool, .output] | @tsv' trace/*.jsonl
jq -s '[.[] | select(.type=="model_reply") | .usage.output_tokens] | add' trace/run-42.jsonl
```

For dashboards and alerts, count these per day: runs by `status`, denials,
tool errors, retries, compactions, and tokens per run. A rise in `retry_turn` or
`compact` usually means prompts or tool outputs got larger.

## How a run ends

`run_end.status` (and the command's exit code) tells you what to do next.

| Status | Exit | Meaning | What to do |
|---|---|---|---|
| `done` | 0 | The model gave a final answer | Nothing. |
| `step_budget` | 3 | `MaxSteps` reached | Read the trace for a loop (the same call repeated). Raise the limit only if the task is truly long. |
| `token_budget` | 3 | `MaxTokens` reached | Check for a tool returning huge output; lower `MaxToolOutput` or use `-compact-at`. |
| `time_budget` | 3 | `MaxDuration` reached | A slow tool or model; the run can be resumed. |
| `refused` | 3 | The model declined | `refusal_category` is in the result. Review the task; no tools were run in that turn. |
| `truncated` | 3 | A turn hit the ceiling | The task asks for more output than a turn can hold; split it. |
| `context_full` | 3 | The transcript outgrew the context | Turn compaction on, or split the task. |
| `canceled` | 1 | The caller's context ended (Ctrl-C, a shutdown) | Resume from the journal. |
| `failed` | 1 | The model call failed for good, or the journal could not be written | Read `error`; resume once the cause is fixed. |

A canceled, failed or time-limited run gets no `end` record, so it can be
resumed. A run that ended (done, refused, a budget) is returned as it ended.

## Resuming a run

```sh
wayne -resume run.wal -dir /srv/project -write -mcp servers.json
```

Pass the same `-dir`, `-write` and `-mcp` as the original run. The journal
replays what happened and carries on from the last durable step. Read the
`recovered` events to see what it did with a call that was in flight:

- a call that had **finished** keeps its result and is not run again;
- a **read-only or idempotent** call that had started is run again, with the same
  call key;
- any **other** call that had started is not run again. The model is told it was
  interrupted and to check whether it took effect, because only the outside
  world knows.

A model call that was in flight is made again: that costs tokens, not side
effects. Approvals are asked again for any call that runs again.

## Approvals

An approver is a function that may block. Whatever you put behind it, decide the
cases up front:

- **Nobody answers:** time out and deny, with a reason the model can act on.
- **The service restarts while one is open:** the run resumes and asks again.
- **Many at once:** each run waits on its own, so one slow person holds up only
  that run.
- **What the approver shows:** the full input of the call. In the command line
  the approval prompt escapes control characters, marks model text with a
  gutter, and asks for a random code, so a model cannot fake an approval prompt
  or have a stray `y` approve a write.

## Evals in CI

`make eval` replays the recorded cases against the baseline, offline and free.
It fails when a case stops passing, when mean tokens grow more than 25%, when
mean steps grow more than 50%, when a baseline case was not run, and when the
request the engine sends at some turn differs from the recording. That last one
is the point: a change to a system prompt, a tool description, a tool's output
format or the loop is caught at the exact turn it first shows.

When the change was intended, record again in the same commit, so review sees
the diff:

```sh
make eval-update                                   # the example cassettes
wayne-eval -cases evals/cases.json -trials 5 -min-pass 0.8 \
  -record evals/cassettes -out evals/baseline.json  # your own, live
```

The cassettes in this repository were recorded from scripted models, so they
test the engine, the tools and the prompts, not a model's skill. Record your own
against the model you run.

## Failures and what to do

| What you see | Likely cause | What to do |
|---|---|---|
| Every tool call is denied | No `Approver` is set, and a tool is `NeedsApproval` | Set one. Denial is the safe default. |
| `line N is damaged and is not the last line` on open | A line in the middle of the file is bad. A crash can only damage the last line | Keep the file as evidence, start a new run. Check the disk and any tool that edits the file. |
| `journal ... is in use by another process` | Another process has the journal open | Stop it, or use a different file. Two processes must never resume one run. |
| `journal write failed` or `journal sync failed, refusing further appends` | The disk is full or failing | The run stops rather than go on without a record of what it did. Fix the disk, then resume. |
| A tool call says "not known whether it took effect" | An MCP server died mid-call | Check the outside system before asking the agent to retry. The next call starts a fresh server, up to three times. |
| MCP tools do not appear | Config error, a missing `${VAR}`, or the `tools` allowlist | Run with `-v` to see the server's stderr and what was skipped. |
| `429` or `5xx` from the model | Rate limit or an outage | Providers retry twice with backoff, or as long as `Retry-After` says. For more, lower concurrency or add a gateway. |
| The agent loops on one call | A tool error the model cannot fix, or a vague tool description | Read the `tool_end` outputs; fix the tool's message or description. Keep `MaxSteps` low. |
| Token use keeps rising | Large tool outputs, no compaction | Set `CompactAt`, lower `MaxToolOutput`, or return less from the tool. |
| A resumed run repeats a read | That is by design for read-only calls | Nothing; the repeat has the same call key. |
| A tool ignores its context and hangs | Go cannot kill a goroutine | The engine stops waiting at the timeout and the goroutine leaks until the tool returns. Make tools respect `ctx`. |

## A restore drill

Run this once before you rely on resume. It kills a run and checks that it
finishes without repeating a side effect.

```sh
go run ./examples/resume          # a run is killed while a report is built, then resumed
go test ./journal -run TestRealCrash -v     # a child process is killed inside a tool
```

The first prints that the invoice went out once and the read-only report ran
twice. The second kills a real process in the middle of a payment tool and
checks that the journal does not charge twice.

## Upgrades

- Read `CHANGELOG.md`. Pin the version you deploy.
- Run `make eval` (or your own replay) before and after: a changed prompt or
  tool shows up as drift at one turn.
- Finish or archive open journals first, until the journal format is declared
  stable.
- Keep the previous release tarball for a quick rollback.
