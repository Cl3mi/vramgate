GO       ?= go
GOLANGCI ?= golangci-lint
BIN      := bin/vramgate
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test lint e2e-gpu clean

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/vramgate

test:
	$(GO) test -race -count=1 ./...

lint:
	$(GOLANGCI) run

e2e-gpu:
	test/e2e/smoke.sh

clean:
	rm -rf bin
