# vramgate threat model

- **Date:** 2026-12-28, updated 2026-12-30 for M7 (tracing: Tempo and its sidecar) and M9 (document OCR: the Docling runtime)
- **Covers:** the Docker Compose deployment in [`deploy/compose`](../deploy/compose/README.md) as built at M9: the stack of M5 (mTLS, the CA, the sidecars), M6's metrics, Prometheus, Grafana, alert rules, `vramgate doctor`, `models gc`, the services' own uids and the runtime policy and egress tests, Alertmanager, M7's traces in Tempo, and M9's document OCR (`/v1/ocr`, the Docling runtime).
- **Related:** the design ([§3.2 networks](design/2026-12-17-vramgate-design.md#32-networks), [§6 security](design/2026-12-17-vramgate-design.md#6-security), [§7 supply chain](design/2026-12-17-vramgate-design.md#7-supply-chain)), the [ADRs](adr/README.md), the deploy README's [residual risks](../deploy/compose/README.md#residual-risks), [`SECURITY.md`](../SECURITY.md) and the [runbooks](runbooks/README.md).

This document says what vramgate protects, from whom, where the trust boundaries are, which control enforces each mitigation, and which risks remain. Each control names the file, flag or test that enforces it, so a reviewer can check it and a change that weakens it fails a test.

## 1. Scope and assumptions

In scope: the Compose stack on one GPU host (Caddy, LiteLLM, Postgres, the orchestrator, three sidecars, the socket proxy, the runtimes, Prometheus, Grafana, Alertmanager, Tempo, the one-shot `pull` and `ca` tools) and the host CLI on its admin socket.

The model assumes:

- **The host is trusted.** Root, members of the `docker` group and anyone who can write the data directory, the catalog or `deploy/compose/` control vramgate completely. Docker group membership is root on the host.
- **The operator is trusted.** Members of the `vramgate` group may use the admin socket and read `pki/`. Whoever owns `deploy/compose/secrets/` holds every secret of the stack.
- **The host runs Docker Engine 28 or later with CDI**, as the deploy README requires. On older engines, LAN hosts that route to a bridge subnet can reach published ports directly.
- **Two dedicated system accounts** run the stack: `vramgate` (orchestrator, sidecars, Prometheus, `pull`) and `vramgate-ca` (the `ca` tool). Neither is a personal login. Caddy, LiteLLM, the socket proxy, Alertmanager and Tempo run as uids of their own (64180-64184 by default) that no host account or daemon uses.
- **The Hugging Face Hub and the image registries are trusted for what they publish under a pin**: a commit SHA for weights, a digest for images. vramgate checks that it got what the pin names, not that the pinned content is benign.
- **Clients reach only the published HTTPS port.** The admin listener (`127.0.0.1:4001`) and Grafana's listener (`127.0.0.1:13000`) are on the host's loopback.
- **The root CA key and its passphrase are off the machine** except while the intermediate is renewed (yearly).

## 2. Assets

| Asset | Where it lives | Who can read it | Loss means |
|---|---|---|---|
| Prompts and responses in flight | Caddy, LiteLLM, the orchestrator and one runtime, in memory (LiteLLM spools uploads to its tmpfs `/tmp`); not stored: no spend-log bodies, no request bodies in logs | those processes | disclosure of the data the deployment exists to keep in-house |
| Documents sent to OCR, and their text | the same, in memory; Docling writes its working files to its tmpfs (`/tmp`, scratch path), which goes with the container; not stored | those processes | disclosure of whole documents (contracts, invoices, letters) |
| Docling's model weights | inside its digest-pinned image (EasyOCR, TableFormer and layout models; PyTorch pickles among them), not in the store | everyone who can pull the image | code execution in the Docling runtime if the image's publisher or registry is compromised; the digest pins what was reviewed |
| Model weights and their integrity | `$VRAMGATE_DATA/models/<id>@<revision>/` with `manifest.json` | everyone on the host (`0755`, runtimes run as uid 65534); runtimes mount their model read-only | wrong or tampered answers; code execution in a runtime through a parser bug |
| LiteLLM master key | `secrets/litellm_master_key`; LiteLLM's environment | the secrets' owner; LiteLLM's own uid (`VRAMGATE_LITELLM_UID`, 64181) | full control of keys, limits and usage records |
| Virtual API keys | client apps; Postgres (as LiteLLM stores them) | key holders, LiteLLM, the database | API use in the key's name, within its allow-list and limits |
| Postgres password | `secrets/postgres_password`; LiteLLM's `DATABASE_URL` | the secrets' owner; Postgres and LiteLLM containers | read and write of keys and usage data |
| Usage data | Postgres volume `pgdata`: keys, spend logs (key, model, tokens, timing, call id), no prompts | LiteLLM, the database | who used which model when |
| Root CA key and `ca_root_passphrase` | off the machine; while renewing, `$VRAMGATE_CA_ROOT` (`0700`, `vramgate-ca`) and `secrets/` | the `ca` tool only | anyone can mint any identity until a new CA is created |
| Intermediate CA key and `ca_passphrase` | `pki/intermediate.key` (encrypted, `0640`, group `vramgate`); `secrets/ca_passphrase`; decrypted in the orchestrator's memory | the orchestrator; key file: the `vramgate` group; passphrase: the secrets' owner | any identity can be minted until the intermediate is renewed |
| Leaf keys | `certs/<service>/current/key.pem` (`0600`, dirs `0700`, owner `vramgate`); the orchestrator's own leaf only in memory | the `vramgate` uid | impersonation of that service for at most 7 days |
| Edge TLS key | `tls/key.pem` | the operator; Caddy | impersonation of the gateway to clients |
| Traces | Tempo's tmpfs (`/var/tempo`, 512 MiB, 24 hours), Tempo's memory; the orchestrator's export queue (at most 4096 spans) | Tempo's own uid (`VRAMGATE_TEMPO_UID`, 64184); Grafana's users through the Tempo data source; anything on the `tracing` network (Tempo, its sidecar, Grafana) | who used which model when, per request: route, status, catalog model id, phase on arrival, timings, error codes. No prompts, responses, header values or keys: span attributes come from a fixed allowlist |
| Alert receiver URL | `secrets/alertmanager_webhook_url` (a token in it, perhaps); Alertmanager's memory | the secrets' owner; Alertmanager's own uid (`VRAMGATE_ALERTMANAGER_UID`, 64183) | forged or suppressed notifications at the receiver |
| Admin socket | `/run/vramgate/admin.sock` (`0660`, run dir `0750`, group `vramgate`) | the `vramgate` group | control of the models: load, unload, swap, disable |
| State | `state.json` (modes, aliases, learned VRAM) | the `vramgate` uid | wrong aliases or reservations after a restart |
| The GPU host | — | — | the orchestrator's Docker access and host PID namespace make it the path to the host |

## 3. Actors

| Actor | Can | Cannot (by design) |
|---|---|---|
| External client without a key | open TLS connections to the edge, send any path | get past Caddy's eight routes or its client allowlist; reach LiteLLM's key API, UI, health or metrics; reach anything but LiteLLM's authentication |
| External client with a key | call the allowed routes for the models of its allow-list, within its limits | call other models, change its own limits, set per-request LiteLLM settings (`X-Litellm-*` is stripped), reach runtime endpoints outside the route allowlist |
| Compromised client app | everything its key allows; exhaust its own budget and limits | affect other keys beyond shared capacity (VRAM, queues) |
| Malicious model repo or upstream | publish weights or images that the operator then pins | change the content behind an existing pin without vramgate noticing; deliver pickle files unless `allow_pickle` |
| Compromised runtime container | read its own model, its prompts; reach the orchestrator's mTLS port and other runtimes on `runtime` | reach the internet, `control`, `docker-api` or the host; write the model store; sniff other containers' traffic (no `NET_RAW`) |
| Compromised LiteLLM | everything the master key and the database allow; call the orchestrator as `litellm`; read every metric from Prometheus' API on `control` (the data `/metrics` holds) | read `/metrics` from the orchestrator, use the admin socket, reach Grafana, the internet or Docker |
| Compromised Caddy | read client traffic in plaintext; use the edge TLS key; call LiteLLM through its sidecar as `caddy`; reach Grafana's login and Prometheus' API; send one-way packets with a private source address out of the edge network (section 6) | skip LiteLLM's key check; reach the orchestrator directly; open a connection to the internet or resolve a public name |
| Compromised orchestrator | everything the socket proxy allows, which amounts to root on the host (section 6) | read the root CA key (other uid, off the machine) |
| Local unprivileged user on the host | reach the loopback listeners; read the data directory (`0755`) and the model store | use the admin socket or read `certs/`, `pki/` or `secrets/` without the right group or ownership; hold a model's pull lock to block its pulls and `models gc` (the locks are in the store's `.partial/`, `0700`) |
| Operator mistakes | leave permissive mode on, a root key in the data directory, a personal login as `VRAMGATE_UID`, a weakened `compose.yaml` | most of these turn health `degraded` or fail `compose_test.go` (section 5) |

## 4. Trust boundaries

```mermaid
flowchart LR
    client(["API clients<br/>virtual key"])
    op(["Operator<br/>SSH to the host"])
    inet(["Internet<br/>Hugging Face · registries · alert receiver"])

    subgraph host["GPU host"]
        lo{{"host loopback<br/>127.0.0.1:4001 admin · 127.0.0.1:13000 Grafana"}}
        sock[["admin socket<br/>/run/vramgate/admin.sock"]]
        files[("data directory<br/>models · state.json · pki · certs")]
        rootdir[("root key directory<br/>off the box after ca init")]
        dockerd["Docker daemon"]

        subgraph nsc["netns of caddy-sidecar · edge + control"]
            caddy["Caddy"]
            csc["caddy-sidecar"]
        end
        subgraph nsl["netns of litellm-sidecar · control"]
            lsc["litellm-sidecar"]
            litellm["LiteLLM"]
        end
        pg[("Postgres")]
        vg["vramgate serve<br/>pid host · GPU"]
        prom["Prometheus"]
        graf["Grafana"]
        am["Alertmanager"]
        sp["docker-proxy"]
        rt["runtime containers"]
        pull["pull · one-shot"]
        ca["ca tool · one-shot<br/>no network"]
    end

    client -->|"HTTPS 443 · edge"| caddy
    op -->|"SSH tunnel"| lo
    op -->|"host CLI"| sock
    lo -->|"plain HTTP"| caddy
    caddy -->|"loopback · plain"| csc
    csc ==>|"control · mTLS caddy to litellm"| lsc
    lsc <-->|"loopback · plain"| litellm
    lsc ==>|"control · mTLS litellm to vramgate"| vg
    litellm -->|"control · password"| pg
    prom ==>|"control · mTLS prometheus to /metrics"| vg
    graf -->|"grafana · plain HTTP"| prom
    caddy -->|"grafana · plain HTTP"| graf
    prom -->|"alerting · plain HTTP"| am
    am -->|"alert-egress · webhook"| inet
    sock --> vg
    vg -->|"docker-api · plain HTTP"| sp
    sp -->|"Docker socket"| dockerd
    dockerd -->|"creates"| rt
    vg -->|"runtime · plain HTTP"| rt
    pull -->|"egress · HTTPS"| inet
    dockerd -->|"image pulls · host network"| inet
    vg -.->|"writes certs and state, reads pki"| files
    ca -.->|"writes pki"| files
    ca -.->|"root key"| rootdir
    rt -.->|"read-only model mount"| files
```

Thick arrows are mutual TLS, dotted ones file access.

### Networks

| Network | Internal | Members | Boundary |
|---|:-:|---|---|
| `edge` | no | caddy-sidecar at `VRAMGATE_EDGE_IP`, with Caddy in its namespace | the internet side. Only the published ports reach it: `${VRAMGATE_HTTPS_PORT:-443}`, `127.0.0.1:4001` and `127.0.0.1:13000`. It does not masquerade and Caddy's namespace has no DNS server for public names, so nothing in it connects out (section 6, item 17) |
| `control` | yes | caddy-sidecar, litellm-sidecar (as `litellm`), tempo-sidecar (as `traces`), Postgres, the orchestrator, Prometheus | between components. Caddy binds only the edge address, LiteLLM only its loopback, so control members reach LiteLLM only through its sidecar's mTLS port |
| `runtime` | yes | the orchestrator, every runtime container | the runtimes. No member reaches the internet |
| `docker-api` | yes | the orchestrator, docker-proxy | the Docker API, filtered by the proxy |
| `grafana` | yes | Grafana, Prometheus, caddy-sidecar (Caddy's `:13000` site) | Grafana's login and its queries to Prometheus; the control network does not reach Grafana |
| `egress` | no | `pull` | a container path to the internet. `pull` mounts only the model store |
| `alerting` | yes | Prometheus, Alertmanager | the alerts. Alertmanager reaches no other component |
| `alert-egress` | no | Alertmanager | the other container path to the internet, to the receiver of the notifications |
| `tracing` | yes | Tempo, tempo-sidecar, Grafana | the traces. The control network reaches Tempo only through its sidecar's mTLS port |
| none | — | the `ca` tool | `network_mode: none` |

`TestNetworks` in [`deploy/compose/compose_test.go`](../deploy/compose/compose_test.go) pins the names, the `internal` flags and every service's networks.

### Hops

| Hop | Where | Protection | Authentication |
|---|---|---|---|
| client → Caddy | `edge`, published port | TLS 1.2+ with the company certificate | none at Caddy; LiteLLM checks the key |
| admin → Caddy admin site | host loopback `127.0.0.1:4001` | plain HTTP, reached through SSH | LiteLLM's master key |
| Caddy → caddy-sidecar | namespace loopback `127.0.0.1:14000` | plain | shared namespace |
| caddy-sidecar → litellm-sidecar `:4443` | `control` | mutual TLS 1.3 | server allows `caddy`; client expects `litellm` |
| litellm-sidecar ⇄ LiteLLM | namespace loopback `127.0.0.1:4000`, `127.0.0.1:18090` | plain | shared namespace |
| litellm-sidecar → orchestrator `:8090` | `control` | mutual TLS 1.3 | server: `/v1/*` only for `litellm`; client expects `vramgate` |
| Prometheus → orchestrator `:8090/metrics` | `control` | mutual TLS 1.3 | server: `/metrics` only for `prometheus`; client expects `vramgate` (`server_name`) |
| orchestrator → tempo-sidecar `:4318` (`traces`) | `control` | mutual TLS 1.3 | server allows `vramgate`; client expects `tempo` (`--otlp-identity`) |
| tempo-sidecar → Tempo `:4318` | `tracing` | plain HTTP (OTLP/JSON) | none; only the sidecar sends |
| Grafana → Tempo `:3200` | `tracing` | plain HTTP | none (Tempo's API has no authentication; only Grafana and the sidecar share the network) |
| LiteLLM → Postgres `:5432` | `control` | plain TCP | password |
| Grafana → Prometheus `:9090` | `grafana` | plain HTTP | none (Prometheus' API has no authentication; it is on `control` too) |
| Prometheus → Alertmanager `:9093` | `alerting` | plain HTTP | none (Alertmanager's API has no authentication; only Prometheus shares the network) |
| Alertmanager → receiver | `alert-egress` | as the URL says (use HTTPS) | what the URL carries (a token in it, or none) |
| admin → Caddy's Grafana site → Grafana `:3000` | host loopback `127.0.0.1:13000`, then `grafana` | plain HTTP, reached through SSH | Grafana's admin login |
| orchestrator → docker-proxy `:2375` | `docker-api` | plain HTTP | source name (`-allowfrom=vramgate`) and the path allowlist |
| docker-proxy → Docker | the socket, bind-mounted read-only, socket group | — | — |
| orchestrator → runtimes | `runtime` | plain HTTP | none; the network is the boundary |
| host CLI → orchestrator | Unix socket, `0660` in a `0750` directory | file permissions | caller's uid from `SO_PEERCRED`, in the audit log |
| orchestrator → consumers of certificates | files in `$VRAMGATE_DATA/certs/<service>/` | `0700` directories, `0600` keys | file owner (`vramgate` uid) |
| `pull` → Hugging Face | `egress` | HTTPS only | SHA-256 per file against the hub's metadata for the pinned commit |
| Docker → registries | host network | HTTPS | image digest pins |
| health listeners | container loopback `127.0.0.1:8091`, `127.0.0.1:9901` | plain | none; status only |

## 5. STRIDE per component

S spoofing, T tampering, R repudiation, I information disclosure, D denial of service, E elevation of privilege. "run.sh" is [`test/compose/run.sh`](../test/compose/run.sh) (`make compose-test`, every push), named by its check line; Go tests are named by function.

Every long-running service runs as a non-root user with a read-only root filesystem, `cap_drop: [ALL]`, `no-new-privileges` and pids and memory limits (`TestServicePolicy`, with weakened variants in `TestServicePolicyRejects`, [`deploy/compose/policy_mutation_test.go`](../deploy/compose/policy_mutation_test.go)). The same policy is checked on the running containers, runtimes included: run.sh "policy: every container of the stack and every runtime complies (docker inspect)" feeds `docker inspect` to the inspector in [`test/compose/policy`](../test/compose/policy), with negative controls (a container with Docker's defaults, the orchestrator with each dangerous setting on its own rule). Caddy, LiteLLM and the socket proxy run as uids of their own (section 6, item 3). The tables below do not repeat this.

### Caddy (edge)

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | A client poses as another or sets LiteLLM's per-request settings | Spoofable forwarding headers are stripped or rewritten; every client `X-Litellm-*` header is deleted, and `X-Litellm-Call-Id` is set to Caddy's request UUID | [`Caddyfile`](../deploy/compose/caddy/Caddyfile) (`request_header -X-Litellm-*`, `upstream` snippet); run.sh "privacy: spend logs …" checks client call ids and metadata have no effect |
| T | A crafted path reaches LiteLLM routes beyond the eight (`/openai/../v1/models`, `/V1/MODELS`) | Matchers compare the raw path exactly, per method | `Caddyfile` (`@json`, `@transcribe`, `@models`); run.sh "edge allowlist: other paths and methods are Caddy's JSON 404" with `--path-as-is` |
| R | A request cannot be tied to its usage record | JSON access log; the request UUID is LiteLLM's `litellm_call_id` | `Caddyfile` (`access_log`); run.sh "privacy" |
| I | Keys end up in logs; LiteLLM's response headers leak its version, `api_base` or spend; weak TLS | Key headers and query strings dropped from the access log; `X-Litellm-*` and `Llm_provider-*` response headers removed; TLS 1.2 minimum; HSTS and security headers | `Caddyfile`; run.sh "access log: no key …", "edge: no x-litellm-* response headers …", "edge: TLS 1.1 is refused, TLS 1.2 accepted" |
| I | A control member uses Caddy's admin site to reach LiteLLM's whole API as `caddy` | Caddy binds only the edge address; with the address unset it listens nowhere | `bind {$VRAMGATE_EDGE_IP}`; `TestCaddyBindsEdgeOnly`; run.sh "edge: Caddy is unreachable from the control network …" |
| I | A compromised Caddy sends the plaintext it sees out | The edge network does not masquerade; Caddy's namespace has no DNS server for public names; the sites' upstreams are pinned | `TestNetworks` (`driver_opts`), `TestServicePolicy` (`dns`), `TestCaddyUpstreams`; run.sh "egress: nothing but pull and Alertmanager reaches the internet …"; one-way packets: residual (section 6, item 17) |
| D | Large or slow requests | 10 MB JSON and 26 MB upload limits; header, body and idle timeouts | `Caddyfile` (`request_body`, `timeouts`); run.sh "edge: an 11 MB JSON body is a 413 …" |
| E | Caddy's admin API reconfigures it at run time | `admin off`, `persist_config off`; config mounted read-only | `Caddyfile`; `compose.yaml` |

### LiteLLM

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | Use without a key, or of another key's models | Virtual keys with per-key model allow-lists; key API only on the host loopback listener | run.sh "no key: 401", "a key without embed: 403 on embeddings", "GET /v1/models lists only the key's models"; the edge allowlist above |
| S | A control member calls LiteLLM directly | LiteLLM listens on `127.0.0.1:4000` only; its sidecar's `:4443` accepts only `caddy` | `compose.yaml` (`--host 127.0.0.1`); `TestMTLSWiring`; run.sh "mTLS: LiteLLM listens on its loopback only …", "mTLS: the litellm sidecar refuses no certificate and the wrong identity" |
| T | Requests change LiteLLM's behaviour toward the upstream | No client headers forwarded, no retries, no cooldowns, fixed rendered config, read-only | [`cmd/vramgate/litellm.go`](../cmd/vramgate/litellm.go) (`forward_client_headers_to_llm_api: false`); `TestLiteLLMConfigFixedSettings`, `TestLiteLLMConfigShippedFilesAreCurrent` |
| R | API use without a record | Spend log per request in Postgres, correlated with Caddy's log | run.sh "privacy" |
| I | Prompts stored or sent out | `store_prompts_in_spend_logs: false`, `turn_off_message_logging: true`, `callbacks: []`, telemetry off, no internet | `litellm-config` output; `compose.yaml` (`LITELLM_TELEMETRY_DISABLED`); run.sh "privacy: spend logs hold no prompts or responses", "isolation: LiteLLM has no internet access …" |
| I | Model metadata to key holders | `GET /v1/model/info` and `/model/info` reach LiteLLM through the edge for clients' model pickers: the key's models only, their mode, context sizes, provider, prices, timeouts and the LiteLLM-internal `api_base` (`http://127.0.0.1:18090/v1`), without `api_key` | run.sh "model info: context sizes and provider through the edge, only the key's models, no credentials" |
| D | A key exhausts capacity | Per-key RPM/TPM limits; one worker | run.sh "rpm_limit 2: a 429 …". Counters live in memory and reset on restart (section 6) |
| E | A compromised LiteLLM holds the master key and the database password | Both only in its environment; it can call the orchestrator only as `litellm` (data API, not `/metrics` or admin) | [`cmd/vramgate/authz.go`](../cmd/vramgate/authz.go); `TestAPIAuthorizationPerPath` |

### Postgres

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | Another control member connects | Password from a secret that only `postgres` and `litellm` get | `compose.yaml` (`secrets:`); `TestMTLSWiring` checks who gets which secret |
| T | Records changed outside LiteLLM | Needs the password; only on `control` | as above |
| R | — | Postgres keeps no audit of its own; LiteLLM's records are the record of API use | — |
| I | Usage data read in transit | Plain TCP on the internal `control` network; containers have no `NET_RAW` to sniff | `TestNetworks`; `cap_drop: [ALL]` |
| D | Storage fills | Named volume on the host disk; nothing else writes to it | — |
| E | — | Runs as uid 70 with tmpfs for its run and temp directories; no internet | `compose.yaml`; run.sh "egress: nothing but pull and Alertmanager reaches the internet …" |

### Orchestrator (`vramgate serve`)

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | Anything on `control` or `runtime` calls the API | mTLS required; handshake allow-list `litellm,prometheus`; per path: `/v1/*` only `litellm`, `/metrics` only `prometheus`, else `403`. Peer checks (chain, extended key usage, exactly one `spiffe://vramgate/<service>` URI) run on every handshake, resumption included | [`cmd/vramgate/authz.go`](../cmd/vramgate/authz.go), [`internal/pki/verify.go`](../internal/pki/verify.go); `TestAPIAuthorizationPerPath`, `TestVerifyPeer`, `TestPeerIdentityIsWhatTheHandshakeVerified`; `--mtls=required` pinned by `TestMTLSWiring` and `TestMTLSWiringRejects`; run.sh "mTLS: vramgate:8090 refuses no certificate and the wrong identity, accepts litellm" |
| T | Requests reach runtime endpoints (vLLM `/sleep`, speaches downloads) | Five routes only, each to its modalities; an ambiguous `model` field is refused | [`internal/proxy`](../internal/proxy); `TestUnknownPathIsNotFoundBeforeResolving`, `TestEveryRouteReachesItsModalities`, `TestJSONModelKeyMustBeUnambiguous` |
| T | The catalog weakens runtime containers | Hardening is fixed in the backend; reserved runtime flags are refused; model mounts read-only | [`internal/backend/docker`](../internal/backend/docker); `TestStartPullsImageAndAppliesHardening`, `TestStartRejectsWritableMount`, the adapters' `TestContainerSpecRejectsReservedArgs` |
| R | Admin actions without an actor | Every admin action is an audit event with the caller's uid and the result | [`internal/audit`](../internal/audit); `TestAdminRoundTripAndAudit`, `TestAdminCancelledCallAuditedAsPending` |
| I | Prompts in logs or at runtimes' side doors; credentials forwarded | Request bodies are never logged; `Authorization`, cookies and API-key headers are stripped before runtimes; no internet | `TestForwardsRequestAndStripsCredentials`; run.sh "egress: nothing but pull and Alertmanager reaches the internet …" |
| I | The health listener tells too much | Only on the container's loopback; `/readyz` returns the status only | `--health-listen=127.0.0.1:8091` (default); `TestHealthHandler` |
| D | Overload or a model that cannot fit | Bounded per-model queues (`max_queue` → `429`, `queue_timeout` → `504`), `503` with `Retry-After` for a model that cannot fit, `--max-upload-mib` | [`internal/scheduler`](../internal/scheduler) (property tests of the invariants), [`internal/proxy/errors.go`](../internal/proxy/errors.go); `TestUploadLimitIsSeparateFromJSONLimit` |
| E | Its compromise reaches the host | Dedicated uid, no capabilities; Docker only through the proxy. It still shares the host PID namespace and can create containers (section 6) | [ADR 0006](adr/0006-host-pid-namespace-for-learned-vram.md), [ADR 0007](adr/0007-docker-socket-proxy-allowlist.md); `pid: host` allowed for this service only (`TestServicePolicy`) |

### Sidecars (`caddy-sidecar`, `litellm-sidecar`)

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | A peer with a wrong, expired or foreign certificate | Chain to the root, the role's extended key usage, one SPIFFE URI, the route's allow-list; client routes check the server's identity; the CA is name-constrained to `spiffe://vramgate/` | [`internal/pki`](../internal/pki); `TestVerifyPeer`, `TestTLSConfigsCheckTheRoleEKU`, `TestIdentityChecks`, `TestNameConstraintRejectsForeignTrustDomain`; run.sh "mTLS: after the first leaves expired, …" |
| T | A plain listener reachable from the network | Client routes must bind a loopback address | [`internal/sidecar/route.go`](../internal/sidecar/route.go) (`checkLoopback`); `TestParseRoute` |
| T | A reader sees a key that does not match its certificate | Version directories behind an atomically swapped `current` symlink; the watcher keeps the last good material | `TestPublishReadersNeverSeeMismatch`, `TestWatcherReloadsAndKeepsLastGood` |
| R | Rejected connections go unnoticed | `mtls_handshake_failed` with the reason; `mtls_permissive_unauthenticated` per connection in permissive mode | [`internal/sidecar/proxy.go`](../internal/sidecar/proxy.go), [`internal/pki/tlsconfig.go`](../internal/pki/tlsconfig.go) |
| I | Another account reads a leaf key | Keys `0600`, directories `0700`, owner `vramgate`; each sidecar mounts only its own directory, read-only | `TestPublishLayout`; `TestMTLSWiring` (mounts per service) |
| D | Handshake floods; a stopped route | At most `--max-handshakes` (1024) per route in the handshake, 10 s handshake timeout; a stopped route fails `/healthz` and ends the sidecar | `TestHandshakeLimit`, `TestStoppedRouteFailsServe`, `TestAcceptRetriesTransientErrors` |
| E | — | Runs as the `vramgate` uid with only its certificate directory mounted | `TestMTLSWiring` |

### docker-socket-proxy

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | Another container calls the proxy | Only on `docker-api`, which has only the orchestrator; `-allowfrom=vramgate` | `TestNetworks`; `compose.yaml` |
| T | Docker calls beyond what vramgate needs (exec, info, networks, volumes) | Exactly nine calls at API v1.45, as regular expressions on method and path; segments start with a letter or digit, so `..` never matches | `TestSocketProxyAllowlist` ([`internal/backend/docker/proxy_test.go`](../internal/backend/docker/proxy_test.go)); run.sh "socket proxy: the allowed calls pass, exec and info are refused" |
| T | Containers that mount host paths | Bind mounts only from the model store, `..` and prefix siblings refused | `-allowbindmountfrom`; run.sh "socket proxy: bind mounts only from the model store" |
| R | — | The proxy logs each request as JSON (`-logjson`) | `compose.yaml` |
| I | — | `GET` only on container lists, inspect and logs, image inspect | `TestSocketProxyAllowlist` |
| E | A create body with `Privileged`, host namespaces, devices or capabilities | **Not filtered.** The orchestrator builds every create body with fixed hardening; the risk is its compromise (section 6) | [ADR 0007](adr/0007-docker-socket-proxy-allowlist.md) |

### Runtimes (llama.cpp, vLLM, TEI, speaches, Docling)

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | Something other than the orchestrator calls a runtime | No ports published; only on the internal `runtime` network. Other runtimes on that network can (section 6) | `--runtime-network` in `compose.yaml`; `TestStartOnNetworkUsesContainerName` |
| T | A runtime changes its weights or fetches others | Model mounted read-only; offline flags (`--offline`, `HF_HUB_OFFLINE=1`); catalog `args` that fetch weights or override vramgate's flags are refused. Docling's weights are in its read-only image; its remote services, plugins and custom model configurations are off, and its catalog args are tuning settings only | `TestStartRejectsWritableMount`, `TestContainerSpecRejectsReservedArgs`, `internal/adapter/docling` `TestContainerSpec*`, `internal/catalog` `TestValidate` |
| T | A request makes a runtime fetch a URL (SSRF), or sets Docling's options | `/v1/ocr` takes only an inline `data:` document; LiteLLM passes URLs on, the adapter refuses them (400) before any model loads. vramgate builds the Docling request with fixed options and routes no other Docling path (`/v1/convert/source` fetches URLs) | `internal/adapter/docling` `TestRewriteRefuses`; `test/integration` `TestDocumentOCR`; run.sh "document OCR (/v1/ocr) …" |
| R | A crash leaves no trace | The last 30 log lines go into the orchestrator's log (`runtime_logs`) on a failed load or a crash | [`internal/scheduler/runtime.go`](../internal/scheduler/runtime.go), [`reconcile.go`](../internal/scheduler/reconcile.go) |
| I | A runtime sends prompts out | No internet from `runtime` | run.sh "egress: nothing but pull and Alertmanager reaches the internet …" |
| D | A runtime eats host memory or crash-loops | `memory_mib` (default 16 GiB) and pids limits; restarts with backoff, then the circuit breaker | `TestStartMemoryLimit`; scheduler breaker (`internal/scheduler/core.go`) |
| D | A document ties up the GPU or memory | size (`--max-document-mib`, 50), pages (`--max-document-pages`, 1000) and the request timeout are enforced by vramgate and by docling-serve itself, which stops the conversion | `TestDocumentBodyLimit`, `internal/adapter/docling` `TestContainerSpec`, `TestRewriteRefuses` |
| E | Container escape | uid 65534, read-only root, no capabilities, `no-new-privileges`, never privileged; the GPU through CDI exposes the NVIDIA kernel driver (section 6) | `TestStartPullsImageAndAppliesHardening` |

### Prometheus

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | Prometheus impersonated to the orchestrator, or the orchestrator to Prometheus | Client certificate from its own `certs/prometheus/` (identity `prometheus`), re-read on every scrape; `server_name: vramgate`, TLS 1.3 | `--mtls-issue` with `prometheus` (`TestMTLSWiring`); `TestPrometheusConfig`; run.sh "metrics: Prometheus scrapes vramgate over mTLS as prometheus", "metrics: Prometheus scrapes on after its first leaf expired, …" |
| T | Rules, targets or settings changed at run time | Configuration and rules from git, mounted read-only; no lifecycle, admin, remote-write or OTLP API (the command is pinned whole) | `wantCommands`, `wantVolumes` and their mutations (`TestMTLSWiringRejects`); `TestPrometheusConfig`, `TestPrometheusConfigRejects`; `promtool check rules` and `test rules` (`make prometheus-check`); run.sh "metrics: the alert rules are loaded and evaluated; no lifecycle or admin API" |
| R | — | — | — |
| I | Metrics read by others | Plain HTTP API on `control` (for the scrape) and `grafana` without authentication: metrics (model ids, counts, latencies, VRAM, certificate expiry; no prompts), `/debug/pprof`, `/api/v1/status/*` | residual (section 6, item 5) |
| D | TSDB fills; expensive queries | Retention in `prometheus.yml` (400 days or 10 GB); pids and 1 GB memory limits (an OOM kill restarts it) | `TestPrometheusConfig`; `TestServicePolicy`; expensive queries from control members: residual (section 6, item 5) |
| E | — | Runs as the orchestrator's uid (design §6.2: it reads its key, `0600`, as the owner), read-only, no internet; its storage outside the data directory | `TestMTLSWiring`; `check-ca-settings.sh` (storage apart); run.sh "egress: nothing but pull and Alertmanager reaches the internet …" |

### Grafana

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | Anonymous use, sign-up, or a guessed login | Anonymous access and sign-up off; the admin password from the secret `grafana_admin_password`; on its own network (`grafana`), reached only through Caddy's `127.0.0.1:13000` | `wantGrafanaEnv` (the whole environment, with mutations); `TestNetworks`; `TestCaddyUpstreams`; run.sh "Grafana: healthy behind its listener, the datasource and the dashboard provisioned, no anonymous access", "edge: Caddy is unreachable from the control network, …" (Grafana unreachable from control); lockout: residual (section 6, item 18) |
| T | Dashboards or data sources changed | Provisioned from git, mounted read-only | `TestGrafanaProvisioning`; `wantVolumes` |
| R | — | Grafana logs to the console (`GF_LOG_MODE=console`) | `wantGrafanaEnv` |
| I | Phone-home | Analytics, update checks, gravatar, plugin catalog, news, snapshots and public dashboards off; no internet | `wantGrafanaEnv`; run.sh "egress: nothing but pull and Alertmanager reaches the internet …" (its log is also searched for phone-home attempts, weak evidence) |
| D | — | pids and memory limits | `TestServicePolicy` |
| E | — | uid and gid 472 (not root's group, not the orchestrator's uid), read-only root, tmpfs `/tmp` | `grafanaUser` in `TestMTLSWiring`; `TestServicePolicy` |

### Alertmanager

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | Forged alerts or silences | Its API is reached only from the `alerting` network (Prometheus) and inside its own container; not published | `TestNetworks`; run.sh "alerting: Prometheus reaches Alertmanager, …" (it reaches neither the orchestrator, LiteLLM nor Postgres) |
| T | Routing or receivers changed at run time | Configuration from git (or the operator's `VRAMGATE_ALERTMANAGER_CONFIG`), mounted read-only; the command pinned whole | `wantVolumes`, `wantCommands`; `amtool check-config` (`make prometheus-check`) |
| R | — | Every failed delivery logged, counted (`alertmanager_notifications_failed_total`) and alerted on (`VramgateNotificationsFailing`) | `rules_test.yml`; run.sh "alerting: with no receiver URL a notification fails; …" |
| I | Alert contents or the webhook URL sent elsewhere | Alerts hold labels and annotations (model ids, services, instances), no prompts or keys; the URL is a secret file of its own account (`VRAMGATE_ALERTMANAGER_UID`) | `wantSecrets`, `serviceUsers`, `check-ca-settings.sh`; a compromised Alertmanager with internet access: residual (section 6, item 12) |
| D | Notifications lost | `VramgateAlertmanagerDown`, `VramgateNotificationsFailing`; `VramgateWatchdog` for a dead man's switch outside the host; silences and the notification log are lost on restart (tmpfs) | `rules_test.yml`; run.sh "alerting: …" |
| E | — | Its own uid and gid (not the image's `nobody`), read-only root, no capabilities, pids and memory limits, no cluster listener | `serviceUsers`; `TestServicePolicy`; `wantCommands` (`--cluster.listen-address=`) |

### Tempo and its sidecar

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | Forged spans | Only the orchestrator's identity passes `tempo-sidecar` (`--server=…:vramgate`); Tempo itself is on `tracing` only, not on `control` | `wantWiring` (`tempo-sidecar` routes) and its mutations; `TestNetworks`; run.sh "tracing: Tempo is reachable only through its sidecar, which admits the orchestrator only" (no certificate and litellm's are refused; `tempo:4318` unreachable from control) |
| T | Configuration changed at run time | `tempo/tempo.yaml` from git, mounted read-only; the command pinned whole | `wantVolumes`, `wantCommands` |
| R | — | Not an audit record: traces are kept 24 hours and lost on a restart | ADR 0009 |
| I | A prompt, response or key in a trace | Span attributes from an allowlist in `internal/trace` (a key outside it panics in tests); the requested model name recorded only once the catalog resolved it; the runtime's error text never recorded, only its status | `TestNoRequestValuesInSpans`, `TestUnknownKeyPanicsWhenStrict`; run.sh "tracing: a chat request's trace in Tempo …" (the run's unique prompt, the response and the keys in none of the stored traces) |
| I | Traces read by others | On the internal `tracing` network with Grafana and the sidecar only; read through Grafana's login | `TestNetworks`; Tempo's unauthenticated API: residual (section 6, item 19) |
| D | Tempo slow or down slows requests; its storage fills | Export is asynchronous and bounded (queue 4096, batches of 512, 10 s per POST), spans dropped and counted; a 512 MiB tmpfs, 24 hours of retention, pids and 1 GB memory limits | `TestBatchDropsWhenFull`, `TestShutdownBounded`; run.sh "tracing: requests go on while Tempo is down; …"; `TestServicePolicy` |
| E | — | Tempo as an account of its own (64184), read-only root, no capabilities; usage reporting off, no gossip listener, gRPC on its loopback; the sidecar as the other sidecars | `serviceUsers`, `check-ca-settings.sh`; `TestServicePolicy`; `tempo/tempo.yaml` |

### The `ca` tool

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | — | Runs by hand only (profile `tools`), with no network | `network_mode: none`; `TestNetworks` |
| T | A second `ca init` replaces the CA; an interrupted renewal leaves a broken pair | `init` refuses an existing or partial CA; renewal writes `.new` files and renames them, finishing or refusing on the next run | `TestInitCA`, `TestInitCARefusesPartialDirectory`, `TestRenewIntermediateCrashSafe` |
| R | — | Not audited: it is not a call to the gateway | — |
| I | The orchestrator reads the root key | The root key goes only to `--root-dir`, which may not be in `pki/` or the data directory; its own passphrase, never given to the orchestrator; its own uid, so the orchestrator cannot read it through `/proc` either; health turns `degraded` while a root key is anywhere in the data directory | `TestInitCASeparatesRootCustody`, `TestCAFileModesAndGroup`, `TestFindRootKeys`, `TestServeHealthRootKeyInDataDir`; [`check-ca-settings.sh`](../deploy/compose/check-ca-settings.sh) (paths with links resolved, uid and gid differ); run.sh "data directory, catalog, LiteLLM config, secrets, certificate, CA" and "health: a root key in the data directory degrades it" |
| D | The intermediate expires and every hop fails | `ca status` exits 1 and health is `degraded` 30 days before; `doctor` warns | `TestInspectCA`, `TestIssuerHealth` |
| E | — | In the orchestrator's group only to give the `pki/` files that group | `TestMTLSWiring` (`ca` user) |

### Host CLI and admin socket

| | Threat | Mitigation | Enforced by |
|---|---|---|---|
| S | An unprivileged user sends admin commands | Unix socket only (no network listener), `0660` in a `0750` directory of group `vramgate` | [`internal/admin/server.go`](../internal/admin/server.go); Setup step 1 of the deploy README |
| T | A second instance takes over the socket | A live socket is refused, only a stale one replaced | `TestListenRefusesLiveSocket`, `TestListenReplacesStaleSocketOnly` |
| R | Who did what | Audit event per action: actor uid (`SO_PEERCRED`), action, target, result (`ok`, `error`, `pending`) | `TestAdminRoundTripAndAudit`, `TestAdminBadBodyIsAudited`, `TestAdminCancelledCallAuditedAsPending` |
| I | — | Status and health show models, aliases and certificate expiry, nothing secret | `TestHealth` |
| D | A group member disables every model | Trusted by design; every action is audited | — |
| E | Group membership | Controls models, not the host. The `vramgate` group can also read `pki/` (the intermediate key, encrypted) | Setup step 1 |

## 6. Residual risks

These remain by design or for now. Each is also where an attacker would look first.

1. **The Docker API through the proxy is host root once the orchestrator is compromised.** The proxy filters paths and bind-mount sources, not `Privileged`, host namespaces, devices, capabilities or named volumes, and `images/create` pulls any image. Whoever controls the orchestrator controls the host ([ADR 0007](adr/0007-docker-socket-proxy-allowlist.md)).
2. **`pid: host` lets the orchestrator's uid reach every process of that uid.** It can signal them and read their environment and files through `/proc/<pid>/environ` and `/proc/<pid>/root`, unless AppArmor or SELinux confines the container. The sidecars and Prometheus run as that uid by design. A personal login as `VRAMGATE_UID` would expose that user's files and `secrets/` ([ADR 0006](adr/0006-host-pid-namespace-for-learned-vram.md)).
3. **Host processes of a container's uid reach that container's processes the same way.** A host account or daemon with a container's uid can read its files and environment through `/proc`, with the same AppArmor and SELinux caveat; LiteLLM's environment holds the master key and the database URL with the password. Mitigation: Caddy, LiteLLM and the socket proxy run as accounts of their own (`VRAMGATE_CADDY_UID`, `VRAMGATE_LITELLM_UID`, `VRAMGATE_DOCKER_PROXY_UID`, 64180-64182 by default, the gids alike), no longer uid 1000 (on many distributions the first login) and 65534 (`nobody`, shared with host daemons). `compose_test.go` pins them (`serviceUsers`, `TestServiceUsersAreTheirOwn`, with mutations), and [`check-ca-settings.sh`](../deploy/compose/check-ca-settings.sh), which `init-secrets.sh` runs, refuses a uid or gid that is another service's, the orchestrator's, the `ca` tool's, root's, 70, 472 or 65534 (and a gid that is `DOCKER_GID`), compared as numbers, and one that a host account or group has unless its name starts with `vramgate` (the reservations of the deploy README's Setup step 1): a daemon without a login runs processes as its uid as well. What remains: the defaults are safe only while no host account or daemon takes those uids later, which nothing checks after setup (the deploy README says to reserve them with system accounts). Postgres (70) and Grafana (472) keep their images' uids, which own their named volumes. Runtimes run as 65534: a host daemon running as `nobody` can read a runtime's files and environment (the model, its settings; nothing secret) and, where ptrace is unrestricted (Yama `ptrace_scope` 0), its memory with the prompts in flight. The sidecars and Prometheus share the orchestrator's uid by design (item 2).
4. **The intermediate key is in the orchestrator's memory, and its passphrase is a file next to the stack.** A compromised orchestrator, or a host user who can read `secrets/`, can issue any identity until the intermediate is renewed. There is no revocation list: a leaked leaf stays valid until it expires (at most 7 days); restarting the orchestrator replaces all leaves at once.
5. **Prometheus' API is open on `control`.** Prometheus is on `control` for the scrape, and its API has no authentication: any control member (both sidecars' namespaces, so Caddy and LiteLLM too, Postgres, the orchestrator) can query every metric, the same data the orchestrator's `/metrics` serves only to `prometheus` (model ids, request counts, latencies, VRAM, certificate expiry; no prompts), read `/debug/pprof` and `/api/v1/status/*` (flags, configuration, build), and send expensive queries that push Prometheus to its 1 GB memory limit (an OOM kill restarts it and loses the in-memory head). Prometheus' API is not in the authorization table of design §6.2. Grafana → Prometheus is plain HTTP on the `grafana` network.
6. **LiteLLM's admin API is plain HTTP on the host's loopback** (`127.0.0.1:4001`), reached through an SSH tunnel. Anyone with a shell on the GPU host can reach it; the master key is what protects it. Grafana's listener (`127.0.0.1:13000`) is the same, protected by Grafana's login (item 18).
7. **Plain hops remain**: LiteLLM → Postgres on `control` (password only), the orchestrator → socket proxy on `docker-api`, the orchestrator → runtimes on `runtime`, and each component ⇄ its sidecar on a shared loopback.
8. **Runtimes reach each other.** The `runtime` network is shared and runtimes listen without authentication. A compromised runtime can call other runtimes' APIs directly, including vLLM's development endpoints (`/sleep`, `/collective_rpc`), which are on for models with `standby_mib` (`VLLM_SERVER_DEV_MODE=1`). It cannot read other runtimes' traffic.
9. **The model supply chain trusts the hub and the pin.** vramgate checks each file against the SHA-256 (or git blob id) the hub publishes for the pinned commit, so transport and CDN tampering are caught, but the hub's own answer is trusted. A commit pinned by the operator can hold malicious weights in an allowed format; the runtimes' parsers (GGUF, safetensors, tokenizers) are the attack surface. Images are pinned by digest and trusted as their publishers built them.
10. **The GPU is shared.** Every runtime gets the NVIDIA device through CDI, so the NVIDIA kernel driver is an attack surface from each runtime.
11. **A sidecar restarted alone takes its component down for a while.** After a sidecar crash, its restart policy gives it a new network namespace while Caddy or LiteLLM stays in the old one, without networks. The component's entrypoint (`follow-sidecar.sh`) stops it after three checks 10 s apart find nothing listening on the sidecar's port, and the restart policy starts it in the new namespace: the edge answers `502` for about 30 s plus the component's start. A sidecar that crashes over and over keeps the edge down; its log and `unhealthy` status show it.
12. **Alertmanager has internet access.** It must reach the receiver of its notifications, so it is on `alert-egress`, a network with a way out, as `pull` is on `egress`. It holds the alerts (labels and annotations: model ids, services, instances; no prompts or keys) and the webhook URL, which may carry a token; a compromised Alertmanager could send them anywhere. It shares a network only with Prometheus, and its API has no authentication: anything in Prometheus' namespace can add or silence alerts. While `secrets/alertmanager_webhook_url` is empty, no alert reaches anyone (`VramgateNotificationsFailing` then fires, and shows in Prometheus and Grafana).
13. **Budgets count only priced models.** `max_budget` is charged at the catalog's per-model prices (`price`, rendered by `litellm-config`); a model without one costs 0, so a key limited only by a budget can use it without limit. An alias costs the most of any model of its modality. Spend is checked before a request, so the request that crosses the budget completes; streamed requests are counted when they end. Rate-limit counters live in LiteLLM's memory and restart from zero with it.
14. **The audit log is the orchestrator's stdout.** It lives as long as Docker's log driver keeps it and is not tamper-evident. Ship it elsewhere if it must survive the host.
15. **No rate limit before authentication.** Caddy has size limits and timeouts but no request rate limit; a flood of unauthenticated requests reaches LiteLLM's key check.
16. **Escape hatches.** `--mtls=permissive` accepts clients without a certificate (health stays `degraded`, `compose_test.go` fails while it is in `compose.yaml`); `--mtls off` is for host development only.
17. **Caddy's namespace is not cut off like the internal ones.** The edge network cannot be internal (Docker publishes no ports from internal networks). It does not masquerade (`com.docker.network.bridge.enable_ip_masquerade: "false"`, pinned by `TestNetworks`) and the caddy sidecar's DNS server is its own loopback (`dns: ["127.0.0.1"]`, pinned by `TestServicePolicy`), so a connection out gets no answer and public names do not resolve (run.sh "egress: nothing but pull and Alertmanager reaches the internet …" probes Caddy's namespace like the others). But a packet with the private source address still leaves through the host's uplink: a compromised Caddy, which sees requests in plaintext, could send data one way (to a router that translates any source, or a LAN peer with a route back), and it reaches the host's own addresses. A host firewall rule for `VRAMGATE_EDGE_SUBNET` (drop forwarded traffic from it except replies to published ports) closes that; vramgate does not install one.
18. **Grafana's login can be locked.** Grafana is on its own network (`grafana`: Grafana, Prometheus, Caddy's namespace), so of the containers only Caddy and Prometheus reach port 3000, and from the host only its loopback listener does. Its brute-force protection locks a user after repeated failed logins, so anyone with a shell on the host can keep `admin` locked out; `grafana cli admin reset-admin-password` inside the container (deploy README, Observability) still works.

19. **Tempo's API is unauthenticated on `tracing`.** Grafana and the Tempo sidecar can query every trace and, through the OTLP receiver, write spans; every Grafana user can read the traces through the data source. They hold request metadata (routes, statuses, catalog model ids, phases, timings, error codes), not content. A compromised orchestrator could put anything into spans it exports, as it could into its logs.
20. **Docling's answer about a failed document is vague.** docling-serve answers a document with too many pages, a damaged file and its own failures alike with HTTP 500; vramgate passes it on as `422 document_unprocessable`. A failure of Docling itself (for example out of GPU memory) looks like a bad document to the client; the runtime's log (`docker logs`) has the reason. Docling's parsers (pdfium, image decoders) are the attack surface of a malicious document, inside the hardened runtime.

## 7. Out of scope

- Attackers with root on the host, membership in the `docker` group, write access to the data directory, the catalog or `deploy/compose/`, or a valid admin-socket connection.
- Physical access, firmware and the host operating system itself.
- The content and behaviour of models: prompt injection, jailbreaks, harmful output. vramgate verifies weights against their pins, not their safety.
- Vulnerabilities inside third-party components (LiteLLM, Caddy, PostgreSQL, the socket proxy, the runtimes, Prometheus, Grafana, Alertmanager, Tempo), unless vramgate's configuration makes them exploitable.
- Denial of service by a key holder within the key's limits, and contention for shared VRAM and queues between keys.
- Side channels between runtimes on the shared GPU.
- Host mode (`vramgate serve` without the Compose stack, `--mtls off`), where runtimes sit on Docker's default bridge with egress.

[`SECURITY.md`](../SECURITY.md#scope) has the reporting scope, which matches this list.
