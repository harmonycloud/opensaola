#!/usr/bin/env bash
# Run deep / periodic real-cluster OpenSaola scenarios sequentially on isolated
# disposable Kind clusters (pending-upgrade, zookeeper, minio, kafka).
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo"

case_arg=${PERIODIC_CASE:-all}
report_path=${PERIODIC_REPORT_PATH:-}

usage() {
  cat >&2 <<'EOF'
Usage: test-periodic-runtime.sh [--case pending-upgrade|zookeeper|minio|kafka|all] [--report PATH]
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --case)
      [[ $# -ge 2 ]] || { echo "Missing value for --case" >&2; usage; exit 2; }
      case_arg=$2
      shift 2
      ;;
    --case=*)
      case_arg=${1#--case=}
      shift
      ;;
    --report)
      [[ $# -ge 2 ]] || { echo "Missing value for --report" >&2; usage; exit 2; }
      report_path=$2
      shift 2
      ;;
    --report=*)
      report_path=${1#--report=}
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown argument: $1" >&2
      usage
      exit 2
      ;;
  esac
done

case "$case_arg" in
  pending-upgrade|zookeeper|minio|kafka|all) ;;
  *)
    echo "Invalid case '$case_arg' (expected pending-upgrade, zookeeper, minio, kafka, or all)" >&2
    exit 2
    ;;
esac

if [[ -n ${HELM_CANDIDATE_IMAGE:-} ]]; then
  if ! [[ $HELM_CANDIDATE_IMAGE =~ ^(.+)/opensaola:([a-zA-Z0-9_.-]+)$ ]]; then
    echo 'HELM_CANDIDATE_IMAGE must match <registry[/repo]>/opensaola:<tag>' >&2
    exit 2
  fi
fi

if [[ -z ${KIND_BIN:-} ]] && ! command -v kind >/dev/null 2>&1 && [[ -x "$repo/bin/kind" ]]; then
  export KIND_BIN="$repo/bin/kind"
fi
export KIND_BIN=${KIND_BIN:-kind}
export SAOLA_BIN=${SAOLA_BIN:-saola}

blocked() { echo "BLOCKED: $*" >&2; exit 77; }
for tool in "$KIND_BIN" kubectl helm docker python3 git "$SAOLA_BIN"; do
  command -v "$tool" >/dev/null 2>&1 || blocked "Missing $tool"
done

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
candidate_prefix=${BASH_REMATCH[1]}
candidate_tag=${BASH_REMATCH[2]}

packages_root=${PERIODIC_PACKAGES_ROOT:-../dataservice-baseline}

declare -a cases=()
if [[ "$case_arg" == all ]]; then
  cases=(pending-upgrade zookeeper minio kafka)
else
  cases=("$case_arg")
fi

for item in "${cases[@]}"; do
  case "$item" in
    zookeeper|minio|kafka)
      git -C "$packages_root/$item" rev-parse --is-inside-work-tree >/dev/null 2>&1 || \
        blocked "Missing package repository: $packages_root/$item"
      ;;
  esac
done

docker info >/dev/null 2>&1 || blocked "Docker daemon is not running"

source "$repo/hack/with-test-kind.sh"

tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/opensaola-periodic.XXXXXXXXXX")
cleanup_tmp() {
  rm -rf "$tmpdir"
}
trap cleanup_tmp EXIT

export HELM_CANDIDATE_IMAGE="$candidate"
export HELM_CANDIDATE_PREFIX="$candidate_prefix"
export HELM_CANDIDATE_TAG="$candidate_tag"
export PERIODIC_PACKAGES_ROOT="$packages_root"

run_one_case() {
  local item=$1 prefix=$2 kind_cfg=$3 case_report=$4 rc=0
  set +e
  (
    export KIND_CLUSTER_PREFIX="$prefix"
    if [[ -n "$kind_cfg" ]]; then
      export KIND_TEST_CONFIG="$kind_cfg"
    else
      unset KIND_TEST_CONFIG || true
    fi
    with_test_kind python3 "$repo/hack/test-periodic-runtime.py" --case "$item" --report "$case_report"
  )
  rc=$?
  set -e
  return "$rc"
}

overall_status=0
has_blocked=0
declare -a report_files=()

for item in "${cases[@]}"; do
  case "$item" in
    pending-upgrade)
      prefix="opensaola-periodic-upgrade"
      kind_cfg=""
      ;;
    zookeeper)
      prefix="opensaola-periodic-zk"
      kind_cfg="$repo/hack/fixtures/periodic/kind-3workers.yaml"
      ;;
    minio)
      prefix="opensaola-periodic-minio"
      kind_cfg="$repo/hack/fixtures/periodic/kind-4workers-2zones.yaml"
      ;;
    kafka)
      prefix="opensaola-periodic-kafka"
      kind_cfg=""
      ;;
  esac

  case_report="$tmpdir/${item}.json"
  echo "=== Periodic runtime case: $item ==="
  rc=0
  set +e
  run_one_case "$item" "$prefix" "$kind_cfg" "$case_report"
  rc=$?
  set -e
  if [[ -f "$case_report" ]]; then
    report_files+=("$case_report")
  fi
  if [[ "$rc" -eq 77 ]]; then
    has_blocked=1
    echo "=== Case $item BLOCKED (exit 77) ==="
  elif [[ "$rc" -ne 0 ]]; then
    overall_status=1
    echo "=== Case $item FAILED (exit $rc) ==="
  else
    echo "=== Case $item PASSED ==="
  fi
done

if [[ -n "$report_path" && ${#report_files[@]} -gt 0 ]]; then
  python3 - "$report_path" "$candidate" "${report_files[@]}" <<'PY'
import json
import sys
from pathlib import Path

out_path = Path(sys.argv[1])
candidate = sys.argv[2]
inputs = [Path(p) for p in sys.argv[3:]]
cases = {}
for p in inputs:
    data = json.loads(p.read_text())
    cases[data["case"]] = data

statuses = [v.get("status") for v in cases.values()]
if any(s not in ("passed", "blocked") for s in statuses):
    summary_status = "failed"
elif any(s == "blocked" for s in statuses):
    summary_status = "blocked"
else:
    summary_status = "passed"

payload = {
    "status": summary_status,
    "candidateImage": candidate,
    "cases": cases,
}
out_path.parent.mkdir(parents=True, exist_ok=True)
out_path.write_text(json.dumps(payload, indent=2, sort_keys=True) + "\n")
print(f"Wrote periodic runtime report to {out_path}", flush=True)
PY
fi

if [[ "$overall_status" -ne 0 ]]; then
  exit "$overall_status"
fi
if [[ "$has_blocked" -ne 0 ]]; then
  exit 77
fi
exit 0
