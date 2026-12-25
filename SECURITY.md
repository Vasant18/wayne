# Security

## Reporting a vulnerability

Please do not open a public issue for a security problem. Use GitHub's private
reporting on this repository: **Security**, then **Report a vulnerability**. Say
what you found, how to reproduce it, and what you think it allows.

This is an early release maintained by one person. Expect an acknowledgement
within a few days and a fix or a written answer after that; there is no bug
bounty.

## Supported versions

Fixes go into the latest release (v0.1.x). Older versions are not patched.

## What counts

WAYNE's job is to make an agent safe to leave running, so these are in scope:

- a way for model output, a tool result or an MCP server to make the engine run
  a tool that was denied, or skip an approval;
- a way for an agent to read or write outside the workspace directory;
- a way for a model to forge or hide an approval prompt in the command line;
- a way for credentials (API keys, headers, tokens in URLs) to reach a model, a
  log, an error message or an MCP server that was not meant to have them;
- a way to make a resumed run repeat a tool call with side effects that was
  recorded as started and not finished, when the tool is not read-only or
  idempotent;
- a journal that accepts damage it should refuse.

Out of scope: a tool you wrote doing something harmful, an MCP server you marked
`trust` lying about its annotations, and a model giving a wrong answer.

## What WAYNE does not protect against

It runs inside your process. It cannot stop a tool from doing what its code
does, it cannot kill a goroutine that ignores its context (it stops waiting and
the goroutine leaks until the tool returns), and it cannot promise a tool runs
exactly once against the outside world. The security model and the failures it
handles are in [docs/how-it-works.md](docs/how-it-works.md) and the README.
