#!/usr/bin/env bash
# Exercise cross-version Helm upgrades from an older release (default 1.4.0)
# to the current Chart and controller, verifying guards, pause/override/intent migrations,
# Phase 3C CRD validations, and PVC preservation on an isolated Kind cluster.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo"
source hack/with-test-kind.sh

if [[ -z ${KIND_BIN:-} ]] && ! command -v kind >/dev/null 2>&1 && [[ -x bin/kind ]]; then
  export KIND_BIN="$repo/bin/kind"
fi
export SAOLA_BIN=${SAOLA_BIN:-saola}

blocked() { echo "BLOCKED: $*" >&2; exit 77; }
for tool in "${KIND_BIN:-kind}" kubectl helm docker python3 git "$SAOLA_BIN"; do
  command -v "$tool" >/dev/null 2>&1 || blocked "Missing $tool"
done

previous=${HELM_PREVIOUS_VERSION:-1.4.0}
if ! [[ $previous =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo 'HELM_PREVIOUS_VERSION must match X.Y.Z' >&2
  exit 2
fi
if [[ -n ${HELM_PREVIOUS_CHART:-} && ! -r $HELM_PREVIOUS_CHART ]]; then
  blocked "Previous chart is unreadable: $HELM_PREVIOUS_CHART"
fi

revision=$(git rev-parse HEAD)
candidate=${HELM_CANDIDATE_IMAGE:-ghcr.io/harmonycloud/opensaola:sha-${revision:0:7}}
if [[ -z ${HELM_CANDIDATE_IMAGE:-} ]]; then
  if [[ -n $(git status --porcelain -- cmd internal pkg api build Dockerfile go.mod go.sum ':!**/*_test.go') ]]; then
    blocked 'Manager inputs differ from HEAD. Set HELM_CANDIDATE_IMAGE to an image built from the working tree.'
  fi
fi
if ! [[ $candidate =~ ^(.+)/opensaola:([a-zA-Z0-9_.-]+)$ ]]; then
  echo 'HELM_CANDIDATE_IMAGE must match <registry[/repo]>/opensaola:<tag>' >&2
  exit 2
fi

packages_root=${MIGRATION_PACKAGES_ROOT:-../dataservice-baseline}
for component in qdrant nacos; do
  git -C "$packages_root/$component" rev-parse --is-inside-work-tree >/dev/null 2>&1 || \
    blocked "Missing package repository: $packages_root/$component"
done

docker info >/dev/null 2>&1 || blocked "Docker daemon is not running"

export HELM_PREVIOUS_VERSION="$previous"
export HELM_PREVIOUS_CHART="${HELM_PREVIOUS_CHART:-}"
export HELM_CANDIDATE_IMAGE="$candidate"
export HELM_CANDIDATE_PREFIX="${BASH_REMATCH[1]}"
export HELM_CANDIDATE_TAG="${BASH_REMATCH[2]}"
export MIGRATION_PACKAGES_ROOT="$packages_root"
export MIGRATION_REPORT_PATH="${MIGRATION_REPORT_PATH:-}"

with_test_kind python3 "$repo/hack/test-helm-upgrade-migration.py"
