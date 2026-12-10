# ssh-turbo — build, test and release helpers. Run `make` for the list.
MODULE  := github.com/jfrmorales/ssh-turbo
VERSION ?= $(shell git describe --tags --exact-match 2>/dev/null || echo dev)
LDFLAGS := -s -w -X $(MODULE)/internal/version.Version=$(VERSION)
BIN     := bin/ssh-turbo

.DEFAULT_GOAL := help
.PHONY: help build test race bench bench-go lint fmt dist release clean

help: ## list the available targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-10s %s\n", $$1, $$2}'

build: ## build ./bin/ssh-turbo for this machine
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/ssh-turbo

test: ## run the tests with vet
	go test -vet=all ./...

race: ## run the tests with the race detector
	go test -race ./...

bench: ## run the benchmark tool (table); pass ARGS="--host my-server --runs 5" for live SSH
	go run ./benchmarks $(ARGS)

bench-go: ## run the Go testing.B micro-benchmarks
	go test -run '^$$' -bench . -benchmem ./internal/...

lint: ## gofmt + go vet + shellcheck (when installed)
	@test -z "$$(gofmt -l .)" || { echo 'gofmt needed on:'; gofmt -l .; exit 1; }
	go vet ./...
	@command -v shellcheck >/dev/null && shellcheck install.sh scripts/*.sh || echo 'shellcheck not installed; skipped'

fmt: ## format the code
	gofmt -w .

dist: ## cross-compile every release target into dist/
	@mkdir -p dist
	@for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do \
		os=$${t%/*}; arch=$${t#*/}; ext=; [ $$os = windows ] && ext=.exe; \
		echo ">> $$os/$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" \
			-o dist/ssh-turbo_$${os}_$${arch}$$ext ./cmd/ssh-turbo || exit 1; \
	done
	@cd dist && sha256sum ssh-turbo_* > checksums.txt

# V is mandatory and checked here so it can be explained with an example.
release: ## tag and push vX.Y.Z (the Forgejo CI publishes it): make release V=0.2.0
	@if [ -z '$(V)' ]; then \
		echo 'error: missing version. Example:  make release V=0.2.0' >&2; \
		exit 1; \
	fi
	@scripts/release.sh '$(V)'

clean: ## remove build output
	rm -rf bin dist
