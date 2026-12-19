GO       ?= go
GOLANGCI ?= golangci-lint
BIN      := bin/vramgate
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
IMAGE    ?= vramgate:local

.PHONY: build image test lint compose-test e2e-gpu e2e-compose-gpu clean

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/vramgate

image:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

test:
	$(GO) test -race -count=1 ./...

lint:
	$(GOLANGCI) run

compose-test:
	test/compose/run.sh

e2e-gpu:
	test/e2e/smoke.sh

e2e-compose-gpu:
	test/e2e/compose-gpu.sh

clean:
	rm -rf bin
