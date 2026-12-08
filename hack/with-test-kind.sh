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
  # Keep cleanup state outside function-local scope because Bash 5.x unwinds
  # locals on set -e function return before running the EXIT trap.
  _wtk_kind_bin=${KIND_BIN:-kind}
  _wtk_owned=0
  _wtk_child=
  _wtk_cluster=
  _wtk_tmp=
  local reuse=${KIND_REUSE:-0}
  local prefix=${KIND_CLUSTER_PREFIX:-opensaola-e2e}
  if [[ ! "$prefix" =~ ^opensaola-[a-z0-9]([a-z0-9-]*[a-z0-9])?$ ]]; then
    echo "Invalid KIND_CLUSTER_PREFIX (must start with opensaola- and use lowercase alphanumerics/hyphens): $prefix" >&2
    exit 2
  fi
  local existing
  _wtk_tmp=$(mktemp -d "${TMPDIR:-/tmp}/opensaola-e2e.XXXXXXXXXX")
  if [[ "$reuse" == "1" ]]; then
    if [[ -n "${KIND_REUSE_CLUSTER:-}" ]]; then
      _wtk_cluster=$KIND_REUSE_CLUSTER
    elif [[ -n "${KIND_CLUSTER_PREFIX:-}" ]]; then
      _wtk_cluster="${prefix}-dev"
    else
      _wtk_cluster=opensaola-dev-test
    fi
  else
    _wtk_cluster="${prefix}-$(basename "$_wtk_tmp" | cut -d. -f2 | tr '[:upper:]' '[:lower:]')"
  fi
  export KUBECONFIG="$_wtk_tmp/kubeconfig" KIND_CLUSTER="$_wtk_cluster"

  cleanup_kind() {
    local status=$?
    trap - EXIT
    trap '' INT TERM
    if [[ -n "${_wtk_child:-}" ]]; then
      kill -TERM -- "-$_wtk_child" 2>/dev/null || true
      wait "$_wtk_child" 2>/dev/null || true
    fi
    if (( ${_wtk_owned:-0} )); then
      if ! "$_wtk_kind_bin" delete cluster --name "$_wtk_cluster"; then
        echo "Failed to remove test cluster $_wtk_cluster (test exit $status)" >&2
        status=1
      fi
    fi
    if [[ -n "${_wtk_tmp:-}" ]]; then
      rm -rf "$_wtk_tmp"
    fi
    exit "$status"
  }
  trap cleanup_kind EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  if [[ "$reuse" == "1" && "$_wtk_cluster" != opensaola-* ]]; then
    echo "Refusing to reuse non-OpenSaola cluster (must start with opensaola-): $_wtk_cluster" >&2
    exit 2
  fi

  existing=$("$_wtk_kind_bin" get clusters)
  if [[ "$reuse" == "1" ]] && grep -Fxq "$_wtk_cluster" <<<"$existing"; then
    set -m
    "$_wtk_kind_bin" export kubeconfig --name "$_wtk_cluster" --kubeconfig "$KUBECONFIG" &
    _wtk_child=$!
    wait "$_wtk_child"
    _wtk_child=
  else
    if grep -Fxq "$_wtk_cluster" <<<"$existing"; then
      echo "Test cluster name already exists: $_wtk_cluster" >&2
      exit 1
    fi
    # Kind can leave a node after a failed create, before writing the kubeconfig.
    local -a create=(create cluster --name "$_wtk_cluster" --kubeconfig "$KUBECONFIG"
      --image "${KIND_NODE_IMAGE:-kindest/node:v1.34.3}" --wait 180s)
    local kind_cfg=${KIND_TEST_CONFIG:-}
    if [[ -n "$kind_cfg" ]]; then
      [[ -r "$kind_cfg" ]] || { echo "Cannot read Kind config: $kind_cfg" >&2; exit 2; }
      create+=(--config "$kind_cfg")
    elif [[ -n "${KIND_CERTS_DIR:-}" ]]; then
      [[ -d "$KIND_CERTS_DIR" && -r "$KIND_CERTS_DIR" ]] || {
        echo "Cannot read KIND_CERTS_DIR: $KIND_CERTS_DIR" >&2; exit 2
      }
      kind_cfg="$_wtk_tmp/kind-certs-config.yaml"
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
      _wtk_owned=1
    fi
    # Separate process groups let a signal stop the entire test or create command.
    set -m
    "$_wtk_kind_bin" "${create[@]}" &
    _wtk_child=$!
    wait "$_wtk_child"
    _wtk_child=
  fi

  [[ $(kubectl config current-context) == "kind-$_wtk_cluster" ]] || {
    echo "Unexpected kubeconfig for $_wtk_cluster" >&2; exit 1
  }
  "$@" <&0 &
  _wtk_child=$!
  wait "$_wtk_child"
  _wtk_child=
  exit 0
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  with_test_kind "$@"
fi
