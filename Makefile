# TerseWatch build tooling. POSIX make; needs only the Go toolchain.
# golangci-lint is optional: when it is not on PATH, `make lint` runs the
# pinned version through `go run` (downloaded into the module cache; go.mod
# is not touched).

GO              ?= go
GOFMT           ?= gofmt
BIN             ?= bin/tersewatch
PKG             ?= ./...
SRC_DIRS        = cmd internal
GOLANGCI_VERSION = v2.16.0
GOLANGCI_PKG    = github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
COVER_OUT       ?= coverage.out
# Version stamped into the binary (`tersewatch -version`, startup log):
# make build VERSION=v1.4.2
VERSION         ?= dev
LDFLAGS         = -s -w -X main.version=$(VERSION)

.PHONY: help fmt fmt-check vet lint test cover test-integration ai-eval build ci clean

help: ## List targets
	@grep -E '^[a-z][a-z-]*:.*## ' Makefile | \
		awk 'BEGIN {FS = ":.*## "} {printf "  %-18s %s\n", $$1, $$2}'

fmt: ## Rewrite Go files under cmd/ and internal/ with gofmt
	$(GOFMT) -w $(SRC_DIRS)

fmt-check: ## Fail if any Go file under cmd/ or internal/ is not gofmt-clean
	@out=`$(GOFMT) -l $(SRC_DIRS)`; \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi; \
	echo "gofmt: ok"

vet: ## go vet with default, integration and aieval build tags
	$(GO) vet $(PKG)
	$(GO) vet -tags=integration $(PKG)
	$(GO) vet -tags=aieval $(PKG)

lint: ## golangci-lint (local binary, else pinned version via go run)
	@if command -v golangci-lint >/dev/null 2>&1; then \
		echo "golangci-lint: using `command -v golangci-lint`"; \
		golangci-lint run $(PKG); \
	else \
		echo "golangci-lint: not on PATH, running $(GOLANGCI_PKG)"; \
		$(GO) run $(GOLANGCI_PKG) run $(PKG); \
	fi

test: ## Unit tests with the race detector (no Docker, no network)
	$(GO) test -race $(PKG)

cover: ## Unit tests with coverage; writes coverage.out and prints the total
	$(GO) test -race -covermode=atomic -coverprofile=$(COVER_OUT) $(PKG)
	$(GO) tool cover -func=$(COVER_OUT) | tail -n 1

test-integration: ## Integration tests (-tags=integration; needs Docker)
	@command -v docker >/dev/null 2>&1 || { echo "docker not found: integration tests need Docker"; exit 1; }
	$(GO) test -race -tags=integration $(PKG)

ai-eval: ## Real Claude API evaluation (needs ANTHROPIC_API_KEY; costs money)
	@if [ -z "$$ANTHROPIC_API_KEY" ]; then echo "ANTHROPIC_API_KEY is not set"; exit 1; fi
	TERSEWATCH_AI_EVAL=1 $(GO) test -tags=aieval -run TestAIEval -v ./internal/ai/...

build: ## Build the release binary into bin/tersewatch (VERSION=vX.Y.Z stamps -version)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags='$(LDFLAGS)' -o $(BIN) ./cmd/tersewatch

ci: fmt-check vet lint test build ## fmt-check, vet, lint, test, build

clean: ## Remove build and coverage output
	rm -f $(BIN) $(COVER_OUT)
