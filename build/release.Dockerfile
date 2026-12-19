# The release image. GoReleaser (dockers_v2) builds the static binaries and
# runs this with a context that holds them as <os>/<arch>/vramgate, so
# nothing is compiled here. Same pinned distroless base as ../Dockerfile
# (glibc, for the nvidia-smi that the CDI device injects).
FROM gcr.io/distroless/base-debian13:nonroot@sha256:90ec1ffea069bc956aefca8e868eaf22db7126950e25fc63913c07a5c518ec75
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/vramgate /vramgate
ENTRYPOINT ["/vramgate"]
