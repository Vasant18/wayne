# Running agents in production

How an agent built on WAYNE is hosted, kept safe and kept running. It is for
the developer, or the small managed-service provider, who builds agents for a
company and has to answer "what happens when it goes wrong?".

WAYNE is a library and two commands, not a server. What you deploy is your own
service that uses the engine (see [`examples/service`](../examples/service)),
or the `wayne` command run per task from a scheduler or a container.

![Where WAYNE sits](diagrams/where-it-sits.png)

## What you need

- **To build:** Go 1.27 or later. To only run it, the release tarball or the
  container image needs nothing installed.
- **A host:** Linux or macOS, one or two cores, 512 MB of memory to start. The
  engine's own cost is tiny (see [Sizing](#sizing)); the model is where the time
  and the money go.
- **Network:** outbound HTTPS to the model API, and to any HTTP MCP servers.
  Nothing listens unless your service does.
- **A directory for journals and traces,** on a disk that is not lost when the
  process is restarted.
- **A model:** an Anthropic API key, an OpenAI key, or a local OpenAI-compatible
  server (Ollama, vLLM, llama.cpp). WAYNE never reads one from a general
  environment variable on its own: each provider reads its own.

## Install

| Way | How |
|---|---|
| Release binary | Download `wayne-<version>-<os>-<arch>.tar.gz` and `SHA256SUMS` from the release, check the sum, unpack. It holds `wayne` and `wayne-eval`. |
| Container | `make docker` builds a 31 MB image (`scratch` plus CA certificates, running as user 65532). |
| From source | `make build` writes `bin/wayne` and `bin/wayne-eval`. As a library: `go get github.com/Vasant18/wayne`. |

```sh
sha256sum -c --ignore-missing SHA256SUMS          # shasum -a 256 -c on macOS
tar -xzf wayne-v0.1.0-linux-amd64.tar.gz
./wayne-v0.1.0-linux-amd64/wayne -version
```

## Three ways to host an agent

**1. One task at a time, from a scheduler or CI.** Run the command per task:
`wayne -dir /srv/project -journal /var/lib/wayne/run-$ID.wal -trace
/var/lib/wayne/run-$ID.jsonl "..."`. The exit code says how it ended. If the job
is killed, run `wayne -resume` on the same journal.

**2. A small service.** Your code takes a task from a queue or an HTTP call,
starts a run with its own journal and trace, and routes approvals to a person.
[`examples/service`](../examples/service) is a complete one in about 320 lines:
`POST /tasks`, `GET /tasks/{id}`, `POST /tasks/{id}/approval`, and on start it
resumes every run whose journal has no end record. Use it as a template.

**3. A container.** The image's entry point is `wayne`; mount the workspace and
a data directory, and run as your own user so files stay yours:

```sh
docker run --rm --user "$(id -u):$(id -g)" \
  -e ANTHROPIC_API_KEY \
  -v "$PWD":/workspace -v /var/lib/wayne:/data \
  wayne:v0.1.0 -journal /data/run.wal -trace /data/run.jsonl \
  "list the TODOs and group them by package"
```

Add `--read-only` and `--network` rules as your environment allows; the image
writes only where you mount it.

## An example: a support agent for a 50-person company

One small VM runs your service. It reads tickets from the help desk, looks up
orders (a read-only tool), drafts replies, and refunds up to $50 on its own.
Larger refunds and every email to a customer wait for a person (`NeedsApproval`
tools with an approver that posts to a chat channel and waits). The model is
reached through VEIL, so keys and customer data in a prompt are redacted and
every call is logged. Each ticket is one run with a journal on disk. If the VM
restarts, the service resumes the runs that were open. A weekly job replays the
evals and fails if the agent got worse. Rewind sits under any tool that changes
files, so a bad run can be undone.

[`examples/support-desk`](../examples/support-desk) is the core of it, offline:
a lookup tool, a refund tool that asks first, a policy approver, a budget and an
audit trace.

## Safety settings that matter

| Concern | What to set |
|---|---|
| A runaway agent | `Budget.MaxSteps`, `MaxTokens` and `MaxDuration` on every run. The step limit defaults to 25. |
| A risky tool | Mark it `NeedsApproval()`. With no `Approver` the call is denied, so forgetting one fails safe. |
| A tool run twice after a crash | Mark it `Idempotent()` and dedupe on `tool.CallKey(ctx)`, or leave it unmarked and it is never repeated. |
| An approver nobody answers | Give the approver a timeout and deny on it, as the service example does (10 minutes by default). The model is told why. |
| Files | Give the agent one directory (`tools/files`). Escapes are refused inside the open call. |
| MCP servers | Leave `trust` off unless you wrote the server. Use the `tools` allowlist. List only the environment variables a server needs. |
| Secrets | Keys come from the environment of the service (a systemd `EnvironmentFile` with mode 0600, or your secret store), never from a config file in the repo. They are not passed to MCP servers or to local model servers. |
| Prompt injection | Everything a tool returns is data. Keep risky tools behind approval, and put VEIL in front so injected instructions and leaked secrets are caught. |

## Journals

A journal is one file per run, a CRC-checked line per record, fsynced before the
step it describes takes effect. Practical points:

- **Place and name:** one file per run, named by your own run or ticket id,
  under a directory only the service can write.
- **One process at a time:** a file lock refuses a second process that opens the
  same journal.
- **Size:** a run of three model turns and three tool calls with tiny messages
  writes 13 records and 2.3 KB. A real run is dominated by what is in the
  records: model text and tool results, each result up to 32 KiB.
- **Retention:** WAYNE never deletes a journal. Keep finished ones as long as you
  need an audit trail, then archive or delete them with your usual tools.
- **Resume on start:** list the journals, read the last record, and `Resume` any
  that is not an `end` record (the service example shows how). Approvals are
  asked again for any call that runs again.
- **Upgrades:** until the journal format is declared stable, finish or archive
  open runs before upgrading WAYNE.

## systemd unit for your service

```ini
[Unit]
Description=Support agent service (WAYNE)
After=network-online.target
Wants=network-online.target

[Service]
User=agent
EnvironmentFile=/etc/support-agent/env          # ANTHROPIC_API_KEY=..., mode 0600
ExecStart=/usr/local/bin/support-agent -data /var/lib/support-agent -addr 127.0.0.1:8080
Restart=on-failure
RestartSec=5
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
ReadWritePaths=/var/lib/support-agent
StateDirectory=support-agent

[Install]
WantedBy=multi-user.target
```

`Restart=on-failure` is safe because a restarted service resumes open runs
instead of repeating them.

## With the rest of the stack

- **VEIL** in front of the model: set `ANTHROPIC_BASE_URL` (or `-base-url`) to
  the VEIL data plane. Put an MCP server behind it with `veil mcp wrap`. With
  AgentShield on, add `--agent NAME --agent-key FILE` so each agent has an
  identity and a policy of what it may call.
- **Rewind** under the tools that change files: wrap them with `rec.Wrap(...)` and
  the run can be undone to before any step.
- **ARK** as the store for Rewind's history when it has to outlive the host.

![Production setup](diagrams/in-production.png)

## Sizing

Measured on an Apple-silicon laptop, scripted model, `go test -bench`:

| What | Cost |
|---|---|
| The engine for a run of 3 model turns and 3 tool calls | about 60 µs |
| One durable journal record (a line written and fsynced) | about 2.5 ms |
| A whole 3-step run with a file journal (13 records) | about 36 ms |

The engine is never the bottleneck; model latency and rate limits are. The
journal's fsync is the one fixed cost per step, and it is the price of being
able to resume. Plan concurrency from your model's rate limits, not from CPU.

## What is not here yet

Planned, not built: a metrics exporter for the events, journal backends other
than a local file, an approval adapter for chat tools, and a declared stable
journal format. See [roadmap](roadmap.md).
