#!/usr/bin/env bash
# Run only from the tag path of the Docker workflow.
set -euo pipefail

fail() { printf 'Release blocked: %s\n' "$*" >&2; exit 1; }

repo=${GITHUB_REPOSITORY:?}
tag=${GITHUB_REF_NAME:?}
[[ "${GITHUB_REF:-}" == "refs/tags/$tag" && "$tag" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$ ]] ||
  fail "expected a version tag"
image="ghcr.io/$(printf '%s' "$repo" | tr '[:upper:]' '[:lower:]')"

# Resolve annotated and lightweight tags to the commit, not the tag object.
check_source() {
  local tagged master
  tagged=$(gh api "repos/$repo/commits/$tag" --jq '.sha')
  master=$(gh api "repos/$repo/git/ref/heads/master" --jq '.object.sha')
  [[ "$tagged" == "${GITHUB_SHA:?}" && "$master" == "$tagged" ]] ||
    fail "$tag must point to the checked master commit ${GITHUB_SHA}"
}

verify_image() {
  local actual
  [[ "${IMAGE_DIGEST:-}" =~ ^sha256:[0-9a-f]{64}$ ]] || fail "expected a valid image digest"
  actual=$(docker buildx imagetools inspect "$image:$1" --format '{{json .Manifest}}' | jq -er '.digest')
  [[ "$actual" == "$IMAGE_DIGEST" ]] || fail "unexpected digest for $image:$1"
}

case "${1:-}" in
  check)
    check_source
    for workflow in ci.yml docker.yml; do
      result=$(gh run list --repo "$repo" --workflow "$workflow" --branch master --commit "$GITHUB_SHA" \
        --json event,conclusion --jq 'map(select(.event == "push" or .event == "workflow_dispatch")) | .[0].conclusion // ""')
      [[ "$result" == success ]] || fail "$workflow on master at $GITHUB_SHA is ${result:-missing or pending}"
    done
    ;;
  publish)
    check_source
    verify_image "$tag"
    # Listing also detects drafts. A failed lookup must never become a create.
    existing=$(gh api --paginate "repos/$repo/releases?per_page=100" --jq \
      ".[] | select(.tag_name == \"$tag\") | if .draft then \"draft\" elif .prerelease then \"preview\" else \"stable\" end")
    mode=stable
    flags=(--latest)
    if [[ "$tag" == *-* ]]; then
      mode=preview
      flags=(--prerelease --latest=false)
    fi
    if [[ -n "$existing" ]]; then
      [[ "$existing" == "$mode" ]] || fail "$tag already has a conflicting or draft Release"
      echo "Keeping the existing GitHub Release for $tag."
    else
      notes=$(printf 'Image `%s`\n\nHelm chart `oci://%s/charts/opensaola` version `%s`\n\n[Changelog](https://github.com/%s/blob/%s/CHANGELOG.md)' \
        "$image:$tag" "${image%/*}" "${tag#v}" "$repo" "$tag")
      gh release create "$tag" --repo "$repo" --verify-tag --title "OpenSaola $tag" \
        --generate-notes --notes "$notes" "${flags[@]}"
    fi
    if [[ "$mode" == stable ]]; then
      latest=$(gh api "repos/$repo/releases/latest" --jq '.tag_name')
      [[ "$latest" == "$tag" ]] || fail "GitHub Latest is $latest, not promoting $tag"
    else
      preview=$(gh api "repos/$repo/releases/tags/$tag" --jq '.prerelease and (.draft | not)')
      [[ "$preview" == true ]] || fail "expected a published prerelease for $tag"
    fi
    ;;
  promote)
    [[ "$tag" != *-* ]] || fail "expected a stable version"
    verify_image "$tag"
    docker buildx imagetools create --prefer-index=false --tag "$image:latest" "$image@$IMAGE_DIGEST"
    verify_image latest
    ;;
  *) fail "usage: release.sh check|publish|promote" ;;
esac
