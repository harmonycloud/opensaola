#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
fail() { echo "FAIL: $*" >&2; exit 1; }

# Run each case in its own shell with no real GitHub or registry operations.
if [[ "${1:-}" == fixture ]]; then
  shift
  gh() {
    case "$*" in
      "api repos/$GITHUB_REPOSITORY/commits/$GITHUB_REF_NAME --jq .sha") echo "${TAG_SHA:-$GITHUB_SHA}" ;;
      "api repos/$GITHUB_REPOSITORY/git/ref/heads/master --jq .object.sha") echo "${MASTER_SHA:-$GITHUB_SHA}" ;;
      "api repos/$GITHUB_REPOSITORY/releases/latest --jq .tag_name") echo "${LATEST:-$GITHUB_REF_NAME}" ;;
      "api repos/$GITHUB_REPOSITORY/releases/tags/$GITHUB_REF_NAME --jq "*) echo "${PREVIEW:-true}" ;;
      "run list --repo $GITHUB_REPOSITORY --workflow ci.yml --branch master --commit $GITHUB_SHA "*) echo "${CI_RESULT-success}" ;;
      "run list --repo $GITHUB_REPOSITORY --workflow docker.yml --branch master --commit $GITHUB_SHA "*) echo "${DOCKER_RESULT:-success}" ;;
      "api --paginate repos/$GITHUB_REPOSITORY/releases?per_page=100 "*)
        [[ "${EXISTING:-}" != unavailable ]] || return 1
        echo "${EXISTING:-}" ;;
      "release create "*) [[ "${CREATE_FAILED:-}" != yes ]] || return 1; echo "$*" ;;
      *) fail "unexpected gh arguments $*" ;;
    esac
  }
  docker() {
    case "$*" in
      "buildx imagetools inspect "*:latest*) printf '{"digest":"%s"}\n' "${PROMOTED:-$IMAGE_DIGEST}" ;;
      "buildx imagetools inspect "*) printf '{"digest":"%s"}\n' "${PUSHED:-$IMAGE_DIGEST}" ;;
      "buildx imagetools create "*) echo "docker $*" ;;
      *) fail "unexpected docker arguments $*" ;;
    esac
  }
  source hack/release.sh
  exit 0
fi

export GITHUB_REPOSITORY=TestOrg/OpenSaola GITHUB_SHA=0123456789012345678901234567890123456789
export GITHUB_REF_NAME=v1.2.3 GITHUB_REF=refs/tags/v1.2.3
export IMAGE_DIGEST=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
run() { bash hack/release_test.sh fixture "$1"; }
reject() { if run "$1" >/dev/null 2>&1; then fail "unexpected success in $1"; fi; }

run check
GITHUB_REF=refs/heads/dev reject check
MASTER_SHA=dev-only reject check
TAG_SHA=moved reject check
CI_RESULT=failure reject check
if pending=$(CI_RESULT='' run check 2>&1); then fail "empty conclusion accepted"; fi
[[ "$pending" == *'missing or pending'* ]] || fail "missing CI diagnostic"
DOCKER_RESULT=pending reject check
MASTER_SHA=advanced reject publish
PUSHED=unexpected reject publish
IMAGE_DIGEST=invalid reject publish
EXISTING=draft reject publish
EXISTING=unavailable reject publish
EXISTING=preview reject publish
CREATE_FAILED=yes reject publish
LATEST=v1.2.2 reject publish
kept=$(EXISTING=stable run publish)
[[ "$kept" == *'Keeping the existing GitHub Release'* && "$kept" != *'release create'* ]] || fail "duplicate release"
notes=$(run publish)
[[ "$notes" == *'release create v1.2.3'*'--verify-tag'*'ghcr.io/testorg/opensaola:v1.2.3'*'oci://ghcr.io/testorg/charts/opensaola'*'1.2.3'*'--latest' ]] || fail "incomplete stable release"
[[ "$(run promote)" == *'--tag ghcr.io/testorg/opensaola:latest ghcr.io/testorg/opensaola@'"$IMAGE_DIGEST" ]] || fail "wrong digest promoted"
IMAGE_DIGEST=invalid reject promote
PUSHED=unexpected reject promote
PROMOTED=unexpected reject promote
export GITHUB_REF_NAME=v1.2.3-rc.1 GITHUB_REF=refs/tags/v1.2.3-rc.1
[[ "$(run publish)" == *'--prerelease --latest=false' ]] || fail "prerelease marked stable"
PREVIEW=false reject publish
EXISTING=stable reject publish
reject promote

workflow=.github/workflows/docker.yml
chart=.github/workflows/helm-chart.yml
grep -q 'bash hack/release.sh check' "$workflow" || fail "missing source check"
grep -q '^  workflow_call:' "$chart" || fail "chart must be called by the image workflow"
if grep -q '^  push:' "$chart"; then fail "independent chart publishing"; fi
if grep -q 'type=raw,value=latest' "$workflow"; then fail "latest published before Release"; fi
publish_job=$(sed -n '/^  publish:/,/^  chart:/p' "$workflow")
[[ "$publish_job" == *'needs: [manager-metadata, resolve-cli]'*'latest=false'* ]] || fail "publishing bypasses the tag check or auto-promotes latest"
chart_job=$(sed -n '/^  chart:/,/^  release:/p' "$workflow")
release_job=$(sed -n '/^  release:/,$p' "$workflow")
[[ "$chart_job" == *'needs: publish'*'uses: ./.github/workflows/helm-chart.yml'*'needs.publish.outputs.digest'* ]] || fail "chart skipped the image"
[[ "$release_job" == *'needs: [publish, chart]'*'bash hack/release.sh publish'*'bash hack/release.sh promote'* ]] || fail "release order"
echo 'PASS: release source, artifacts, retries, prereleases and stable promotion'
