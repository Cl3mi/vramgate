# Security policy

## Reporting a vulnerability

Report vulnerabilities privately through GitHub's private vulnerability reporting: open the repository's **Security** tab and choose **Report a vulnerability** ([direct link](https://github.com/Cl3mi/vramgate/security/advisories/new)). Do not open a public issue, pull request or discussion for a suspected vulnerability.

Include the version (`vramgate version`, or the image digest), the deployment (host binary or Compose, `--mtls` mode), the steps to reproduce, and what an attacker gains. A proof of concept helps but is not required.

What to expect:

- an acknowledgement within 7 days;
- an assessment (accepted or not, with reasons) within 14 days;
- for accepted reports, a fix in a new release and a published GitHub security advisory that credits you, unless you prefer not to be named.

vramgate is maintained by one person, so these are goals, not guarantees. There is no bug bounty.

## Supported versions

Only the **latest release** receives security fixes. vramgate is pre-1.0: fixes are not backported to older releases, so upgrade to the latest one. The `main` branch is development and is not a supported deployment.

## Scope

In scope:

- the `vramgate` binary and the `ghcr.io/cl3mi/vramgate` image: the orchestrator, the request proxy, the scheduler, the admin socket, model pulls and their verification, the PKI and the sidecar;
- the deployment files in this repository (`deploy/compose/`, `catalog/`): for example a Compose setting that exposes an internal service, lets a container escape its hardening, or leaks a secret or a prompt;
- the release chain: anything that would let someone publish an archive or an image that passes the verification below without coming from this repository's release workflow.

Out of scope:

- vulnerabilities in third-party components (LiteLLM, Caddy, PostgreSQL, the socket proxy, llama.cpp, vLLM, TEI, speaches, Prometheus, Grafana). Report those upstream. Do tell us when our configuration makes an upstream issue exploitable, or when a pinned image is affected and needs an update.
- the residual risks that [`deploy/compose/README.md`](deploy/compose/README.md#residual-risks) documents, unless you find a way past the controls it describes: anyone who controls the orchestrator can create containers through the socket proxy, and the orchestrator shares the host's PID namespace.
- attacks that need root on the host, membership in the `docker` group, write access to the data directory or the catalog, or a valid admin-socket connection (the admin plane is trusted by design).
- `--mtls off` and `permissive` mode: both are documented escape hatches without client authentication.
- the content and behaviour of models: prompt injection, jailbreaks, or harmful output. vramgate verifies that weights are the ones pinned in the catalog, not that they are safe.
- denial of service by a holder of a valid API key within the limits configured for that key.
- reports from automated scanners without a demonstrated impact on vramgate.

## Verifying a release

Every release is built by [`.github/workflows/release.yml`](.github/workflows/release.yml) from a `v*` tag ([how to cut one](docs/runbooks/release.md)). It publishes:

- static Linux binaries for amd64 and arm64 as `vramgate_<version>_linux_<arch>.tar.gz`, each with an SPDX SBOM (`.spdx.json`);
- `checksums.txt` with the SHA-256 of every archive and SBOM, signed with cosign keyless signing (`checksums.txt.sigstore.json`);
- the multi-arch image `ghcr.io/cl3mi/vramgate:<version>`, signed by digest and carrying an SBOM attestation;
- SLSA build provenance for the archives and the image, stored as GitHub attestations.

`<version>` is the tag without the leading `v` (tag `v0.6.0`, version `0.6.0`). You need [cosign](https://github.com/sigstore/cosign) v3 and the [GitHub CLI](https://cli.github.com/).

### Archives

Download the archive, `checksums.txt` and `checksums.txt.sigstore.json` from the release, then check the signature of the checksums file and the archive against it:

```bash
cosign verify-blob checksums.txt \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity-regexp '^https://github\.com/Cl3mi/vramgate/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

sha256sum --ignore-missing -c checksums.txt
```

The identity proves that the signature was made by this repository's release workflow running for a tag. Then check the build provenance:

```bash
gh attestation verify vramgate_<version>_linux_amd64.tar.gz \
  --repo Cl3mi/vramgate \
  --signer-workflow Cl3mi/vramgate/.github/workflows/release.yml
```

### Image

Resolve the tag to a digest once and use the digest from then on (in `VRAMGATE_IMAGE`, for example):

```bash
docker buildx imagetools inspect ghcr.io/cl3mi/vramgate:<version> --format '{{.Manifest.Digest}}'

cosign verify ghcr.io/cl3mi/vramgate@sha256:<digest> \
  --certificate-identity-regexp '^https://github\.com/Cl3mi/vramgate/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

gh attestation verify oci://ghcr.io/cl3mi/vramgate@sha256:<digest> \
  --repo Cl3mi/vramgate \
  --signer-workflow Cl3mi/vramgate/.github/workflows/release.yml
```

A failure of any of these commands means the artifact did not come from this repository's release workflow, or was changed afterwards. Do not run it, and please report it as described above.
