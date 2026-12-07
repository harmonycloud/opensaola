#!/usr/bin/env bash
# Run one command in a local Kind cluster with a private temporary kubeconfig.
# By default, a disposable cluster is created and deleted on exit. Set KIND_CLUSTER_PREFIX=opensaola-*
# (default opensaola-e2e) to customize the prefix, KIND_REUSE=1 (with optional
# KIND_REUSE_CLUSTER=opensaola-*) to reuse a local dev cluster, and KIND_CERTS_DIR
# to mount containerd registry mirror configs into new nodes.
with_test_kind() {
  set -euo pipefail
  [[ $# -gt 0 ]] || { echo 'Usage: with-test-kind.sh COMMAND [ARG...]' >&2; exit 2; }
  umask 077
  local kind_bin=${KIND_BIN:-kind}
  local reuse=${KIND_REUSE:-0}
  local prefix=${KIND_CLUSTER_PREFIX:-opensaola-e2e}
  if [[ ! "$prefix" =~ ^opensaola-[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]]; then
    echo "Invalid KIND_CLUSTER_PREFIX (must start with opensaola- and use lowercase alphanumerics/hyphens): $prefix" >&2
    exit 2
  fi
  local tmp cluster existing owned=0 child=
  tmp=$(mktemp -d "${TMPDIR:-/tmp}/opensaola-e2e.XXXXXXXXXX")
  if [[ "$reuse" == "1" ]]; then
    if [[ -n "${KIND_REUSE_CLUSTER:-}" ]]; then
      cluster=$KIND_REUSE_CLUSTER
    elif [[ -n "${KIND_CLUSTER_PREFIX:-}" ]]; then
      cluster="${prefix}-dev"
    else
      cluster=opensaola-dev-test
    fi
  else
    cluster="${prefix}-$(basename "$tmp" | cut -d. -f2 | tr '[:upper:]' '[:lower:]')"
  fi
  export KUBECONFIG="$tmp/kubeconfig" KIND_CLUSTER="$cluster"

  cleanup_kind() {
    local status=$?
    trap - EXIT
    trap '' INT TERM
    if [[ -n "$child" ]]; then
      kill -TERM -- "-$child" 2>/dev/null || true
      wait "$child" 2>/dev/null || true
    fi
    if (( owned )); then
      if ! "$kind_bin" delete cluster --name "$cluster"; then
        echo "Failed to remove test cluster $cluster (test exit $status)" >&2
        status=1
      fi
    fi
    rm -rf "$tmp"
    exit "$status"
  }
  trap cleanup_kind EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  if [[ "$reuse" == "1" && "$cluster" != opensaola-* ]]; then
    echo "Refusing to reuse non-OpenSaola cluster (must start with opensaola-): $cluster" >&2
    exit 2
  fi

  existing=$("$kind_bin" get clusters)
  if [[ "$reuse" == "1" ]] && grep -Fxq "$cluster" <<<"$existing"; then
    set -m
    "$kind_bin" export kubeconfig --name "$cluster" --kubeconfig "$KUBECONFIG" &
    child=$!
    wait "$child"
    child=
  else
    if grep -Fxq "$cluster" <<<"$existing"; then
      echo "Test cluster name already exists: $cluster" >&2
      exit 1
    fi
    # Kind can leave a node after a failed create, before writing the kubeconfig.
    local -a create=(create cluster --name "$cluster" --kubeconfig "$KUBECONFIG"
      --image "${KIND_NODE_IMAGE:-kindest/node:v1.34.3}" --wait 180s)
    local kind_cfg=${KIND_TEST_CONFIG:-}
    if [[ -n "$kind_cfg" ]]; then
      [[ -r "$kind_cfg" ]] || { echo "Cannot read Kind config: $kind_cfg" >&2; exit 2; }
      create+=(--config "$kind_cfg")
    elif [[ -n "${KIND_CERTS_DIR:-}" ]]; then
      [[ -d "$KIND_CERTS_DIR" && -r "$KIND_CERTS_DIR" ]] || {
        echo "Cannot read KIND_CERTS_DIR: $KIND_CERTS_DIR" >&2; exit 2
      }
      kind_cfg="$tmp/kind-certs-config.yaml"
      cat >"$kind_cfg" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
nodes:
- role: control-plane
  extraMounts:
  - hostPath: ${KIND_CERTS_DIR}
    containerPath: /etc/containerd/certs.d
    readOnly: true
EOF
      create+=(--config "$kind_cfg")
    fi
    if [[ "$reuse" != "1" ]]; then
      owned=1
    fi
    # Separate process groups let a signal stop the entire test or create command.
    set -m
    "$kind_bin" "${create[@]}" &
    child=$!
    wait "$child"
    child=
  fi

  [[ $(kubectl config current-context) == "kind-$cluster" ]] || {
    echo "Unexpected kubeconfig for $cluster" >&2; exit 1
  }
  "$@" <&0 &
  child=$!
  wait "$child"
  child=
  exit 0
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  with_test_kind "$@"
fi
