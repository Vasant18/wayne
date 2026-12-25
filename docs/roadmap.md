# Roadmap

What is planned, so nobody has to guess what is missing. Nothing here is
built, and none of it is promised for a date.

| Item | Why |
|---|---|
| A declared stable journal format, with a version in the file | Upgrades could then resume old journals. Today, finish or archive open runs before upgrading. |
| A metrics observer (Prometheus or OpenTelemetry) | The JSON-lines trace is complete, but a dashboard wants counters and histograms without a log pipeline. |
| Journal backends other than a local file | A database or object store for hosts that are replaced rather than restarted. The `Journal` interface already allows it; the durability rule is that `Append` must be durable when it returns. |
| An approval adapter for chat tools | A ready-made approver that posts the call to a channel and waits for a button. Today you write it, as `examples/service` does over HTTP. |
| OAuth for MCP servers | Today put a token in `headers`. |
| The other parts of MCP: sampling, elicitation, roots, resources, prompts, change subscriptions | Tools are what agents use today. Subscriptions are left out on purpose: a server must not be able to change a tool's description after you looked at it. |
| Image, audio and binary tool results | They reach the model as a one-line description, because results here are text. |
| Run-level rate limiting across many runs | Today limits are per run; a service that starts many runs sets its own concurrency. |

Gaps in what has been tested: no real model has been run in CI, so the evals in
this repository test the engine, tools and prompts, not a model's skill, and
the adapters are tested against fake servers that speak each API's wire format.
