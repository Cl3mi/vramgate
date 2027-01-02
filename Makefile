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

.PHONY: build image test lint catalog-check lint-docker prometheus-check compose-test e2e-gpu e2e-compose-gpu e2e-prod-gpu e2e-prod-gpu-dryrun bench demo release-snapshot clean

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN) ./cmd/vramgate

image:
	docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

test:
	$(GO) test -race -count=1 ./...

lint:
	$(GOLANGCI) run

# The shipped catalogs against the GPUs they declare: offline, no GPU needed.
catalog-check:
	$(GO) run ./cmd/vramgate catalog check --catalog catalog/dev.yaml
	$(GO) run ./cmd/vramgate catalog check --catalog catalog/prod.yaml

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

# Benchmarks the dev profile on the GPU and regenerates the docs' tables.
bench:
	test/e2e/bench.sh

e2e-compose-gpu:
	test/e2e/compose-gpu.sh

e2e-prod-gpu:
	test/e2e/prod-gpu.sh

e2e-prod-gpu-dryrun:
	test/e2e/prod-gpu-dryrun.sh

# The README's demo GIF, recorded from a real session on the dev GPU
# (docs/assets/demo/record.py runs docs/assets/demo/demo.sh against a
# gateway of its own; the dev catalog's chat models must be pulled into
# DEMO_STORE), then rendered by agg from its pinned image, without network,
# seeing only the cast and an empty output directory (removed whether agg
# succeeds or not).
DEMO_STORE ?= .data/models
AGG_IMAGE  ?= ghcr.io/asciinema/agg:1.9.0@sha256:f68b3018fc52df7b9d643c1bb02607f42e26d243a7c24d2186964b9bf313a94e
demo: build
	python3 -I docs/assets/demo/record.py --store "$(DEMO_STORE)" --out docs/assets/demo/demo.cast
	out=$$(mktemp -d) && trap 'rm -rf "$$out"' EXIT && \
	docker run --rm --network none --read-only --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges \
	  --user "$$(id -u):$$(id -g)" -v "$(CURDIR)/docs/assets/demo/demo.cast:/in/demo.cast:ro" -v "$$out:/out" \
	  $(AGG_IMAGE) --quiet --theme github-dark --font-size 14 --idle-time-limit 2.5 --last-frame-duration 6 \
	  /in/demo.cast /out/demo.gif && \
	mv "$$out/demo.gif" docs/assets/demo.gif

# The release build without pushing or signing: archives, checksums, SBOMs
# and the images (one per platform, loaded into the local Docker) in dist/.
release-snapshot:
	$(GORELEASER) release --snapshot --clean --skip=$(SNAPSHOT_SKIP)

clean:
	rm -rf bin dist
