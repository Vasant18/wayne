.PHONY: test build cover

test:
	go vet ./...
	go test -race ./...

build:
	go build -o bin/wayne ./cmd/wayne

cover:
	go test -coverprofile=bin/cover.out ./... && go tool cover -func=bin/cover.out | tail -1
