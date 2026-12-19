# The fake runtime as an image, for the compose test (no GPU). Build from
# the repository root with BuildKit (the default builder of current Docker;
# the legacy builder ignores Dockerfile.dockerignore and fails):
#
#	docker buildx build --load -f test/fakeruntime/Dockerfile -t vramgate-fakeruntime .
FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY test/fakeruntime ./test/fakeruntime
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/fakeruntime ./test/fakeruntime/cmd/fakeruntime

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/fakeruntime /fakeruntime
ENTRYPOINT ["/fakeruntime"]
