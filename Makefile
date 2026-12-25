.PHONY: build test vet cover eval eval-update examples dist docker clean

MODULE  := github.com/Vasant18/wayne
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo v0.1.0-dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%d)
LDFLAGS := -s -w -X $(MODULE)/internal/version.Version=$(VERSION) \
	-X $(MODULE)/internal/version.Commit=$(COMMIT) -X $(MODULE)/internal/version.Date=$(DATE)
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/wayne ./cmd/wayne
	go build -trimpath -ldflags "$(LDFLAGS)" -o bin/wayne-eval ./cmd/wayne-eval

vet:
	go vet ./...

test: vet
	go test -race ./...

cover:
	go test -coverprofile=bin/cover.out ./... && go tool cover -func=bin/cover.out | tail -1

# Replays the recorded example evals: offline, no API key, same result every time.
eval:
	go run ./cmd/wayne-eval -cases evals/cases.json -replay evals/cassettes -baseline evals/baseline.json

# Records the example evals again from their scripts, after an intended change.
eval-update:
	go test ./cmd/wayne-eval -run TestExampleEvalsReplay -update

# Builds and runs the examples that need no model and no network.
examples:
	go run ./examples/support-desk
	go run ./examples/resume

# Release tarballs for each platform, with checksums, in dist/.
dist:
	rm -rf dist && mkdir -p dist
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; name=wayne-$(VERSION)-$$os-$$arch; \
		mkdir -p dist/$$name; \
		for c in wayne wayne-eval; do \
			CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$$name/$$c ./cmd/$$c || exit 1; \
		done; \
		cp LICENSE README.md dist/$$name/; \
		tar -C dist -czf dist/$$name.tar.gz $$name && rm -rf dist/$$name; \
	done
	cd dist && shasum -a 256 *.tar.gz > SHA256SUMS

docker:
	docker build -t wayne:$(VERSION) --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) .

clean:
	rm -rf bin dist
