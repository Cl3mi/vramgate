GO       ?= go
GOLANGCI ?= golangci-lint
BIN      := bin/vramgate
VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
IMAGE    ?= vramgate:local
GORELEASER ?= $(GO) run github.com/goreleaser/goreleaser/v2@v2.20.6
HADOLINT   ?= docker run --rm -i hadolint/hadolint:v2.17.0@sha256:fcfb13bca1f605f3eb57d6afe57feb3451d1d4cbdfee1d3bdeeb3e7275b0f569 hadolint -
DOCKERFILES := Dockerfile build/release.Dockerfile test/fakeruntime/Dockerfile
comma    := ,
# The archive SBOMs need syft on PATH; without it the snapshot skips them.
SNAPSHOT_SKIP := publish,sign$(if $(shell command -v syft 2>/dev/null),,$(comma)sbom)

.PHONY: build image test lint lint-docker prometheus-check compose-test e2e-gpu e2e-compose-gpu release-snapshot clean

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/vramgate

image:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

test:
	$(GO) test -race -count=1 ./...

lint:
	$(GOLANGCI) run

# hadolint from its pinned image; the Dockerfiles go in on stdin.
lint-docker:
	@for f in $(DOCKERFILES); do echo "hadolint $$f"; $(HADOLINT) < $$f || exit 1; done

# promtool from the pinned Prometheus image: the configuration, the alert
# rules and their unit tests (deploy/compose/prometheus).
prometheus-check:
	test/compose/promtool.sh

compose-test:
	test/compose/run.sh

e2e-gpu:
	test/e2e/smoke.sh

e2e-compose-gpu:
	test/e2e/compose-gpu.sh

# The release build without pushing or signing: archives, checksums, SBOMs
# and the images (one per platform, loaded into the local Docker) in dist/.
release-snapshot:
	$(GORELEASER) release --snapshot --clean --skip=$(SNAPSHOT_SKIP)

clean:
	rm -rf bin dist
