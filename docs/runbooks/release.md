# Cut a release

**Trigger.** A version to publish: binaries, the image `ghcr.io/cl3mi/vramgate` and their signatures and provenance ([`SECURITY.md`](../../SECURITY.md#verifying-a-release)). Publishing is a maintainer's decision; nothing tags by itself.

**How it works.** A `v*` tag runs the `release` job of [`.github/workflows/release.yml`](../../.github/workflows/release.yml): GoReleaser builds the static binaries (amd64, arm64), archives, SPDX SBOMs and a multi-arch image, publishes them to the GitHub release and ghcr.io, signs `checksums.txt` and the image with cosign keyless signing, and records SLSA provenance with `actions/attest`. Every change to the release files on a pull request or `main` (and a manual run) runs the `snapshot` job instead: the same build without publishing or signing, read-only, with a check of the checksums and the version the binary reports.

## Diagnose: ready to release

```bash
# repository root
git switch main && git pull --ff-only
gh run list --branch main --limit 10        # ci, security, scorecard green on the commit to tag
gh workflow run release.yml --ref main      # the snapshot job, if no release file changed since the last one
make release-snapshot                       # the same locally (SBOMs only with syft installed)
```

The first release is also the first run of the signing and attestation steps: the snapshot cannot exercise them.

## Fix

Tag a commit of `main` that passed CI, with a version of the form `vMAJOR.MINOR.PATCH`, and push the tag:

```bash
# repository root
git tag -a v0.1.0 -m "vramgate v0.1.0"
git push origin v0.1.0
gh run watch "$(gh run list --workflow release.yml --limit 1 --json databaseId -q '.[0].databaseId')"
```

## Verify

Follow [`SECURITY.md`](../../SECURITY.md#verifying-a-release) on the published files: `cosign verify-blob` for `checksums.txt`, `sha256sum -c`, `gh attestation verify` for an archive, `cosign verify` and `gh attestation verify` for the image by digest. Then deploy the image by digest (`VRAMGATE_IMAGE` in `.env`) as the [upgrade](upgrade.md) runbook shows.

## Roll back

A failed run publishes nothing that GoReleaser did not finish; delete the draft or partial release (`gh release delete v0.1.0`), fix the cause on `main`, and tag the next patch version. Do not move a pushed tag: the signatures and attestations name it. A published release with a defect stays; release a fixed patch version and say so in its notes.
