.PHONY: test build cover eval eval-update

test:
	go vet ./...
	go test -race ./...

build:
	go build -o bin/wayne ./cmd/wayne
	go build -o bin/wayne-eval ./cmd/wayne-eval

cover:
	go test -coverprofile=bin/cover.out ./... && go tool cover -func=bin/cover.out | tail -1

# Replays the recorded example evals: offline, no API key, same result every time.
eval:
	go run ./cmd/wayne-eval -cases evals/cases.json -replay evals/cassettes -baseline evals/baseline.json

# Records the example evals again from their scripts, after an intended change.
eval-update:
	go test ./cmd/wayne-eval -run TestExampleEvalsReplay -update
