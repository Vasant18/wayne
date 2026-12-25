# Contributing

Bug reports and pull requests are welcome. For a security problem, see
[SECURITY.md](SECURITY.md) instead.

## Build and test

```sh
make build        # bin/wayne and bin/wayne-eval
make test         # go vet and go test -race, all offline
make eval         # replay the example evals against the baseline
make examples     # run the offline examples
```

Go 1.27 or later. Tests must run offline: use the scripted model
(`llm/scripted`) or a fake API server, never a real key.

## Changing behaviour

- Every behaviour in [docs/how-it-works.md](docs/how-it-works.md) has a test
  named in its table. A change that adds a failure mode adds a row and a test.
- A change that alters what the model is sent (a prompt, a tool description, a
  tool's output format, the loop's message order) will fail `make eval` at the
  first turn that differs. If the change is intended, run `make eval-update` and
  commit the new cassettes with it, so the diff is reviewed.
- Keep comments to the non-obvious why. Commit subjects say what changed, in
  plain words.

## Working on WAYNE together with a project that uses it

Other projects (Rewind, VEIL's attack suite, Inquest) depend on this module by
version. To work on both at once without editing their `go.mod`, use a Go
workspace in the parent directory:

```sh
cd ..                        # the directory that holds both checkouts
go work init ./wayne ./rewind
```

Do not commit the `go.work` file.
