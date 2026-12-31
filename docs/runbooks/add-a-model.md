# Add a model

**Trigger.** A model the catalog does not have yet. Pointing an existing alias at a model that is already in the catalog is a [swap](swap-a-model.md), not this.

Adding a catalog entry needs a re-rendered LiteLLM config and a restart of LiteLLM and the orchestrator ([design §4.3](../design/2026-12-17-vramgate-design.md#43-aliases)). The orchestrator adopts its running runtimes, so no model reloads, but the API is unavailable while the two restart (LiteLLM can take up to two minutes), and LiteLLM's rate-limit counters restart from zero.

Start with the catalog as it is, so that a finding afterwards is the new entry's: `./bin/vramgate catalog check --catalog catalog/prod.yaml --host --state /var/lib/vramgate/state.json` (repository root) must end with no failures.

## Diagnose: what the entry needs

- **A commit, not a branch.** `source.revision` must be the 40-character commit SHA of the Hugging Face repo (`revisionPattern` in [`internal/catalog/catalog.go`](../../internal/catalog/catalog.go)). The hub's API shows the current one: `curl -s https://huggingface.co/api/models/<org>/<repo> | jq -r .sha`. Read the repo at that commit before you pin it: vramgate verifies that the files are the ones the commit names, not that they are safe ([threat model](../THREAT_MODEL.md#6-residual-risks), item 9).
- **An image by digest.** `image` must be `<name>@sha256:<64 hex>`: `docker buildx imagetools inspect <image>:<tag> --format '{{.Manifest.Digest}}'`.
- **A compute range.** `compute` is what the image and the weights run on: `"7.5"` for one compute capability (TEI's builds), `"7.5-12.0"` for a range, `"8.9+"` for a minimum (FP8 weights). The GPU's is `nvidia-smi --query-gpu=compute_cap --format=csv`. Take the image's from its release notes or Dockerfile, and say in a comment where it comes from ([reference, The catalog](../reference.md#the-catalog)).
- **A VRAM estimate.** `vram_estimate_mib`. The scheduler reserves the larger of the estimate and the measured figure; for vLLM the estimate also sets `--gpu-memory-utilization`. `catalog/dev.yaml` and `catalog/prod.yaml` show complete entries for every runtime.
- **A price, if keys have budgets.** `price` ([reference, The catalog](../reference.md#the-catalog)): without one the model costs 0 and no `max_budget` limits it. An alias costs the most of any model of its modality, so a dearer new model raises the price of its modality's aliases.
- **The files.** `source.include` lists the files to fetch (globs allowed). Weights must be `.gguf`, `.safetensors`, CTranslate2 `.bin`, SentencePiece `.model` or UTF-8 text; pickle formats are refused unless `allow_pickle: true`. A `docling` entry has no `source`: its weights are in its image, and its digest is the revision ([reference, The catalog](../reference.md#the-catalog)).

## Fix

**1. Edit the catalog** that `VRAMGATE_CATALOG` names (`catalog/prod.yaml` by default). Add the entry under `models:`; add an alias under `aliases:` only if clients should call the model by a role name (an alias must name a catalog model and must not shadow an id). Leave the other entries as they are: a changed image, revision or argument of an existing entry changes its container spec, and that runtime is reloaded instead of adopted.

**2. Check the catalog** against this GPU, with the pinned models of the running gateway, then the host:

```bash
# repository root
./bin/vramgate catalog check --catalog catalog/prod.yaml --host --state /var/lib/vramgate/state.json
sudo ./bin/vramgate doctor --catalog catalog/prod.yaml --store /srv/vramgate/models
```

`catalog check` must end with no failures: a `compute` failure is an image built for another GPU, a `fit` failure a model that can never be loaded next to the pinned ones, a `pickle` failure weights the pull would refuse. In `doctor`, `catalog` must be `ok`. `images` lists runtime images that are not local yet, with the `docker pull` command; pull them now, so that the first request does not wait for a multi-GB download.

**3. Pull the weights** as the `vramgate` account, with the host CLI or the `pull` service:

```bash
# repository root
sudo -u vramgate ./bin/vramgate models pull --catalog catalog/prod.yaml --store /srv/vramgate/models <id>
# or, in deploy/compose/
docker compose --profile tools run --rm pull <id>
```

A gated repo needs a token: `--hf-token-file <file>` on the host CLI, with a file the `vramgate` account can read. The `pull` service has no token.

**4. Render the LiteLLM config and restart:**

```bash
# repository root
./bin/vramgate litellm-config --catalog catalog/prod.yaml > deploy/compose/litellm/prod.yaml
(cd deploy/compose && docker compose restart vramgate litellm)
```

Use your `LITELLM_CONFIG` path if it is not the shipped one.

**5. Allow the model per key.** A key with a `models` list reaches only those aliases and ids. Add the new id or alias to the keys that should use it with `key/update` ([API keys](api-keys.md)).

**6. Pin it if it must always be loaded:** `./bin/vramgate models activate <id>`. Without that it is on-demand: loaded at its first request, evictable when idle.

## Verify

```bash
# repository root
./bin/vramgate models list --catalog catalog/prod.yaml --store /srv/vramgate/models   # <id> pulled
./bin/vramgate models status                                                          # <id> listed (idle, or ready if pinned)
./bin/vramgate health                                                                 # ok
```

Then one request for the new model through the edge with a key that allows it, and `GET /v1/models` with that key lists it.

## Roll back

Revert the catalog edit, render the config again and restart:

```bash
# repository root
git checkout -- catalog/prod.yaml
./bin/vramgate litellm-config --catalog catalog/prod.yaml > deploy/compose/litellm/prod.yaml
(cd deploy/compose && docker compose restart vramgate litellm)
```

At its start the orchestrator removes a runtime whose model is no longer in the catalog (`removing leftover runtime`, reason `model not in catalog`). The state file keeps the model's mode, so it comes back if the entry does. The weights stay in the store until `models gc` removes them, once the orchestrator runs the reverted catalog:

```bash
# repository root
sudo -u vramgate ./bin/vramgate models gc --dry-run --catalog catalog/prod.yaml --store /srv/vramgate/models   # what would go
sudo -u vramgate ./bin/vramgate models gc --catalog catalog/prod.yaml --store /srv/vramgate/models
```

`gc` removes every store entry the catalog does not reference, so name the catalog the orchestrator serves (`VRAMGATE_CATALOG`); a model pulled for another catalog into the same store goes too.
