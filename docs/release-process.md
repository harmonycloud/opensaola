# Release Process

> Chinese version: [release-process_zh.md](release-process_zh.md)

This project uses a GitHub Flow style workflow with lightweight release branches when older minor versions need patch support. Release artifacts are driven by immutable `v*` Git tags.

## Branch Policy

| Branch | Purpose | Rules |
|--------|---------|-------|
| `master` | Stable trunk and default integration branch | Protected, PR-only, CI must pass |
| `dev` | Optional unstable integration branch | May exist for test deployments, then merge forward to `master` |
| `feature/*`, `fix/*`, `docs/*` | Short-lived work branches | Open PRs into `dev` or `master`, delete after merge |
| `release/x.y` | Patch support for an older minor release | Only accepts backports and hotfixes |
| `hotfix/*` | Temporary emergency fix branch | Merge into trunk first, then backport to `release/x.y` when needed |

Do not keep branch-specific values in source files. In particular, `chart/opensaola/Chart.yaml` must not be edited differently on `dev` and `master`; the release workflow injects the published chart version and app version from the Git tag.

## Helm Chart Policy

`Chart.yaml.version` is the Helm chart package version. It must be SemVer and identifies the chart package.

`Chart.yaml.appVersion` is application metadata and is also used as the default image tag when `image.tag` is empty.

Source branches keep development-safe defaults:

```yaml
appVersion: "dev"
version: 0.1.3-dev.0
```

Official releases are generated from tags. For `v0.1.3`, the Helm release workflow packages:

```bash
helm package chart/opensaola \
  --version "0.1.3" \
  --app-version "v0.1.3"
```

This keeps `dev` and `master` merge-friendly while still producing release charts with exact versions.

The Docker workflow publishes each official chart, image and GitHub Release under the same version.

## Image Tag Policy

| Image tag | Meaning | Use |
|-----------|---------|-----|
| `dev`, `master`, `main` | Floating branch images | Development and integration tests |
| `pr-<number>` | Pull request preview tag | Build validation only; not pushed by default |
| `sha-<shortsha>` | Commit tracking tag | Debugging and rollback |
| `v0.1.3`, `0.1.3`, `0.1` | Release tags | Stable installs |
| `latest` | Latest stable release | Produced only from stable `v*` tags |

The Helm chart default `image.pullPolicy` is `IfNotPresent` for reproducible release installs. The Makefile also uses `IfNotPresent` for immutable `sha-*` and `v*` tags, and switches to `Always` only when a floating tag such as `dev`, `master`, `main`, or `latest` is explicitly selected.

## Bundled Saola CLI Resolution

Saola CLI publishes independently. OpenSaola does not require a downstream dispatch token, automation PAT, bot login, label, scheduled promotion, candidate lock, or soak window. The Docker workflow resolves the highest published final SemVer Saola CLI Release at image-build time, verifies its tag, assets, checksums, and reproducible rebuilds, then pins the result in a strict five-field lock.

`build/saola-cli-stable.lock` is the only committed Saola CLI lock. It records `repository`, `version`, `commit`, `channel`, and `source_date_epoch`. Docker builds use a BuildKit named context pinned to that full commit and record the CLI version and revision in OCI labels. Official images remain exactly `linux/amd64` and `linux/arm64` and include BuildKit provenance and SBOM attestations.

Artifact rebuilds select the exact Go version declared in the released CLI source's `go.mod` through `GOTOOLCHAIN`, rather than inheriting the hosted runner's changing default compiler. The source must declare a Go version including its patch number; missing or invalid versions fail verification.

Branch and tag behavior is intentionally different:

| Git ref | Behavior |
|---------|----------|
| `dev` | Resolves the latest eligible final Saola CLI Release. If the committed stable lock is missing or stale, a dedicated sync job commits only `build/saola-cli-stable.lock` to `dev` with the repository `GITHUB_TOKEN`, explicitly re-runs `docker.yml` on the updated `dev`, and the current run does not publish. |
| `master` | Resolves the latest eligible final Release, but never writes. If the committed stable lock is missing or stale, the workflow fails and `dev` must sync the lock before merging forward. |
| `v*` tags | Do not resolve a newer CLI. The workflow verifies the stable lock already present in the tagged commit and builds from that immutable dependency record. |
| Pull requests | Build from the committed stable lock when it exists. Before the first final Saola CLI Release, missing-lock PRs perform an explicit bootstrap no-op instead of publishing. |

The bootstrap is fail-closed: until the first final Saola CLI Release exists and `dev` has synchronized `build/saola-cli-stable.lock`, `master` cannot publish an image and release tags fail instead of falling back to a floating CLI revision.

### Required GitHub configuration

The workflow uses the repository's `GITHUB_TOKEN`. Only the `dev` CLI lock sync job commits source changes and dispatches another build. The tag check reads Actions runs, the image and chart jobs write packages to GHCR, and the final job uses `contents: write` and `packages: write` to create the GitHub Release and promote the stable image.

Repository administrators should still verify the normal platform controls before relying on releases:

- Protect `master` as PR-only and require the relevant CI, Docker, and Helm checks.
- Allow the Docker workflow on `dev` to push the single stable-lock commit, or replace that write path with an equivalent GitHub App if `dev` is protected against workflow pushes.
- Keep release tags immutable and make sure formal releases are cut only after `master` is green with a current stable lock.
- Use normal reviewed lock changes for rollback to a previously verified Saola CLI version; never edit the lock to a floating ref.

Local validation can prove the workflow contract and lock contents, but it cannot prove hosted-runner permissions or branch protection behavior. Verify those settings in GitHub before relying on the path.

## Local Helm Deploy

Use the Makefile wrapper from a source checkout:

```bash
make helm-deploy
```

The wrapper uses an exact `v*` tag when the current commit is a release tag. Otherwise, when the current branch is `dev`, `master`, or `main`, it deploys the current commit image tag (`sha-<shortsha>`). Short-lived branches fall back to `dev` because their SHA images are not pushed by default.

For `sha-*` deployments, wait until the Docker workflow for that commit has completed so the image exists in GHCR.

On a server that tracks `dev`, the exact-commit upgrade command is:

```bash
git pull --ff-only && make helm-deploy
```

To follow the floating `dev` tag instead, use the explicit rollout target:

```bash
make helm-deploy-dev
```

The floating-tag target sets `image.tag=dev`, `image.pullPolicy=Always`, and refreshes `podAnnotations.redeployAt` so the Deployment restarts even though the tag string stays the same.

Override the image tag for release or SHA testing:

```bash
HELM_IMAGE_TAG=v0.1.3 make helm-deploy
HELM_IMAGE_TAG=sha-abcdef1 make helm-deploy
```

## Release Checklist

Before tagging a candidate, run `make test-release` on the local validation machine with the original packages and images. Keep the resulting `summary.tsv` and package matrix report, and verify the required cases passed for the candidate being promoted. See the [testing guide](testing-guide.md) for inputs and reruns.

1. Merge the candidate into `master` through a PR and verify the resulting source matches what was tested. Wait for CI and Docker to succeed on that exact `master` commit. If path filters skipped Docker for a documentation change, dispatch Docker manually on the same commit on `master`.
2. Verify the full SHA and tag the tested remote `master` commit. Substitute the actual remote and version.

   ```bash
   git fetch origin master
   git log -1 --format='%H %s' origin/master
   git tag -a v0.1.3 origin/master -m 'OpenSaola v0.1.3'
   git push origin refs/tags/v0.1.3
   ```

3. Follow the **Docker** run for the tag. It checks the tag against the current remote `master` commit and both successful branch runs. It publishes the versioned image and calls the Helm Chart Release workflow from the same commit. The chart uses the version from the tag. The job downloads the pushed chart and compares it byte for byte with the local package.
4. Once both artifacts are available, the workflow verifies the versioned image digest against the build and creates a GitHub Release with image and chart references. For a stable version it verifies GitHub Latest, promotes the exact multi-platform digest to `latest`, and verifies the result. For a prerelease, it checks the prerelease flag and leaves both stable pointers unchanged.
5. Verify the completed run, release URL, tag, image digest and chart version. Keep the development defaults in `Chart.yaml`.

### Failures and retries

- If a tag targets the wrong commit, keep the tag immutable. Merge the correction into `master` and use a new version. For pending branch checks, rerun failed jobs after the checks pass on that commit.
- Publishing the versioned image, chart and Release happens in separate steps. Inspect any existing artifacts and select **Re-run failed jobs** on the tagged Docker run. Never move the tag. Dispatching the chart workflow alone for a version tag cannot publish the chart.
- A retry leaves a matching published Release intact. Resolve any draft or conflicting release type manually. GitHub Latest and image `latest` change separately. Wait for the final digest check before considering the release complete.
- Rerunning a tag created before this change uses its original workflow. Only tags containing the new workflow have these checks.
- Run `make test-release-automation` to check scripts and job dependencies offline. Verify hosted permissions and branch protection on GitHub.

## Conflict Resolution Rule

When merging `dev` into `master`, prefer the version of files that preserves branch-neutral release automation. Do not resolve conflicts by setting `appVersion` to `master` on one branch and `dev` on another. Branch-specific image selection belongs in CI or Makefile values, not in chart source metadata.
