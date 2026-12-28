# ADR 0007: Docker access only through a socket proxy with an exact allowlist

- **Status:** Accepted
- **Date:** 2026-12-19

## Context

The orchestrator starts, stops, inspects and adopts runtime containers and pulls their images (design §4, §8). It needs the Docker Engine API. Access to the Docker socket is equivalent to root on the host: whoever can call `containers/create` with arbitrary options can mount `/`, run privileged containers or join the host's namespaces.

The orchestrator is a network-facing service (it proxies inference requests), so it should not hold that power directly.

## Decision

The orchestrator never mounts the Docker socket. It talks to `docker-proxy` (`wollomatic/socket-proxy`, pinned by digest) over the internal `docker-api` network (`deploy/compose/compose.yaml`). The proxy:

- allows exactly the calls that `internal/backend/docker` makes, as regular expressions on method and path, at API version 1.45 only: list and inspect containers, read their logs, inspect images, create, start, stop and delete containers, and pull images. Path segments must start with a letter or digit, so `..` never matches;
- allows bind mounts only from the model store (`-allowbindmountfrom=$VRAMGATE_DATA/models`);
- accepts connections only from the `vramgate` service (`-allowfrom=vramgate`);
- runs as an account of its own with the socket's group, read-only, without capabilities. (Until M6 it ran as uid 65534, `nobody`, which host daemons share; a host process of the proxy's uid could read its files and environment through `/proc`. It is now `VRAMGATE_DOCKER_PROXY_UID`, 64182 by default.)

`TestSocketProxyAllowlist` (`internal/backend/docker/proxy_test.go`) checks the allowlist in the Compose file against the calls the backend makes and against Docker API calls it must refuse (`/info`, `/version`, exec, and others). The backend builds create bodies with fixed hardening (non-root, read-only, all capabilities dropped, limits, CDI GPU, no host network) that the catalog cannot override (design §6.4).

## Consequences

- A compromised orchestrator cannot exec into containers, read Docker's configuration, manage networks or volumes, or bind-mount anything outside the model store.
- It can still create containers with options the proxy does not filter: the proxy checks paths and bind-mount sources, not the rest of the create body (for example `Privileged` or host namespaces). This residual risk is documented in the deploy README and the threat model; the backend's own create bodies are covered by tests.
- Every new Docker call needs an allowlist change; the test fails until both match.
- One more small container, and the API version is pinned in two places (backend and allowlist).

## Alternatives considered

- **Mounting the socket into the orchestrator.** Simplest, and equal to giving the network-facing service root on the host.
- **Tecnativa docker-socket-proxy.** Filters by endpoint group (`CONTAINERS=1`, `IMAGES=1`), which allows far more than the nine calls vramgate uses, and cannot restrict bind-mount sources.
- **Rootless Docker or Podman for the runtimes.** Reduces what the socket is worth, but GPU access through CDI and the operator's existing rootful Docker make it a deployment change beyond v1.
- **An authorization plugin (OPA) in the daemon.** Can inspect create bodies, but changes the host's daemon configuration for every user of it.
