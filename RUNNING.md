# Running

Everything here is offline: the tests use a scripted model or a fake API server.

```sh
go vet ./...
go test -short ./...              # a few seconds
go test -race ./...               # what `make test` runs
make eval                         # replay the example evals
make examples                     # the two programs that need no network
go test -run NONE -bench . ./...  # the engine and journal benchmarks
```

## Ports

| Program | Port | |
|---|---|---|
| `examples/service` | 18100 (`127.0.0.1`) | Only when you run it. Its tests use `httptest` and bind no fixed port. |

Nothing else listens. `wayne` and `wayne-eval` are command-line programs.

```sh
go run ./examples/service -data /tmp/wayne-data
curl -s -XPOST localhost:18100/tasks -d '{"task":"Tell Ana her tickets are closed"}'
```
