# Releasing

A release is a version tag. Pushing `v1.2.3` runs [`release.yaml`](../.github/workflows/release.yaml), which publishes and signs everything below. **No tag has been pushed yet, so the publishing half of that workflow has never run.**

## What a release publishes

| What | Where |
|---|---|
| The image, for `linux/amd64` and `linux/arm64`, with an SPDX SBOM and SLSA provenance attached by BuildKit | `ghcr.io/ruslanpylypiuk/llm-shadow-lane:1.2.3` |
| The Helm chart as an OCI artifact | `oci://ghcr.io/ruslanpylypiuk/charts/shadowlane`, version `1.2.3` |
| Both Linux binaries, the chart archive, one SBOM per platform and `SHA256SUMS` | the GitHub release |

The image and the chart are signed with cosign, keyless: the signature is tied to the workflow's identity, and there is no key to store.

## Cutting one

1. Set `version` and `appVersion` in [`charts/shadowlane/Chart.yaml`](../charts/shadowlane/Chart.yaml) to the new version, without the `v`, and merge that.
2. Tag the merge commit and push the tag:

   ```bash
   git tag -a v1.2.3 -m v1.2.3
   git push origin v1.2.3
   ```

The workflow stops before publishing anything if the tag and `appVersion` differ.

## Verifying a release

```bash
cosign verify ghcr.io/ruslanpylypiuk/llm-shadow-lane:1.2.3 \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  --certificate-identity-regexp '^https://github\.com/ruslanpylypiuk/LLM-Shadow-Lane/\.github/workflows/release\.yaml@refs/tags/v'

docker buildx imagetools inspect ghcr.io/ruslanpylypiuk/llm-shadow-lane:1.2.3 \
  --format '{{ json (index .SBOM "linux/amd64").SPDX }}'
```

## Before the first release

- **Keyless signing writes to a public log.** The signing certificate and the Rekor entry name the repository, the workflow and the tag. For a private repository that publishes its name and the fact of the release. Make the repository public first, or accept that.
- **Packages start private.** An image pushed from a private repository is private on GHCR. `helm install` and `docker pull` need credentials until the package is made public.
- There is no GitHub artifact attestation. Those need a public repository or an Enterprise plan. The provenance here is the one BuildKit attaches to the image.

## What was checked

- Every pull request runs the build half in CI: both binaries, the chart archive and the multi-arch image with its attestations, written to a file instead of a registry.
- The same `make release-image` was run once against a registry on the local machine. The image index held both platforms, the SBOM of each platform was extracted with the command the workflow uses, the image ran, and the chart was pushed as an OCI artifact.
- The cosign steps, the GHCR login and `gh release create` have not run anywhere.
