#!/usr/bin/env bash
# No Kubernetes or container runtime is used by these regression tests.
set -euo pipefail
runner=$(cd "$(dirname "$0")" && pwd)/with-test-kind.sh
sandbox=$(mktemp -d)
trap 'rm -rf "$sandbox"' EXIT
mkdir -p "$sandbox/bin" "$sandbox/tmp" "$sandbox/certs.d"
export TMPDIR="$sandbox/tmp" PATH="$sandbox/bin:$PATH"
export KIND_BIN="$sandbox/bin/kind" KIND_CLUSTER=existing KUBECONFIG="$sandbox/existing"
export TRACE="$sandbox/trace"
echo untouched > "$KUBECONFIG"

cat > "$KIND_BIN" <<'STUB'
#!/usr/bin/env bash
set -eu
[[ "$KIND_CLUSTER" != existing && "$KUBECONFIG" == "$TMPDIR/"* ]]
case "$1 $2" in
  'get clusters')
    echo existing
    case "${SCENARIO}" in
      collision) echo "$KIND_CLUSTER" ;;
      reuse-existing) echo "$KIND_CLUSTER" ;;
      list-error) exit 23 ;;
    esac ;;
  'export kubeconfig')
    [[ "$3 $4 $5 $6" == "--name $KIND_CLUSTER --kubeconfig $KUBECONFIG" ]]
    echo export >> "$TRACE"
    echo "kind-$KIND_CLUSTER" > "$KUBECONFIG" ;;
  'create cluster')
    [[ "$3 $4 $5 $6" == "--name $KIND_CLUSTER --kubeconfig $KUBECONFIG" ]]
    if [[ "${SCENARIO}" == certs-dir ]]; then
      cfg=''
      for ((i=1; i<=$#; i++)); do
        if [[ "${!i}" == '--config' ]]; then
          next=$((i+1))
          cfg="${!next}"
        fi
      done
      [[ -n "$cfg" && -r "$cfg" ]]
      grep -q '/etc/containerd/certs.d' "$cfg"
      echo certs-config >> "$TRACE"
    fi
    echo create >> "$TRACE"
    [[ "${SCENARIO}" != partial ]] || exit 24
    echo "kind-$KIND_CLUSTER" > "$KUBECONFIG" ;;
  'delete cluster')
    [[ "$3 $4" == "--name $KIND_CLUSTER" ]]
    echo delete >> "$TRACE"
    case "${SCENARIO}" in cleanup-error|blocked-and-cleanup-error) exit 25;; esac ;;
  *) exit 97 ;;
esac
STUB
cat > "$sandbox/bin/kubectl" <<'STUB'
#!/usr/bin/env bash
set -eu
[[ "$*" == 'config current-context' ]]
if [[ "${SCENARIO}" == wrong-context ]]; then echo kind-existing; else cat "$KUBECONFIG"; fi
STUB
cat > "$sandbox/bin/check" <<'STUB'
#!/usr/bin/env bash
set -eu
[[ $(cat "$KUBECONFIG") == "kind-$KIND_CLUSTER" && "$1" == "two words" ]]
echo check >> "$TRACE"
case "${SCENARIO}" in
    failed) exit 26 ;;
    blocked-and-cleanup-error) exit 76 ;;
    interrupt) kill -TERM "$PPID"; exec sleep 30 ;;
    custom-prefix) [[ "$KIND_CLUSTER" == opensaola-intent-redis-* ]] ;;
    reuse-custom-prefix) [[ "$KIND_CLUSTER" == opensaola-intent-redis-dev ]] ;;
esac
STUB
chmod +x "$sandbox/bin/"*
test_case() {
  local expected_status="$2" expected_trace="$3" rc=0
  export SCENARIO="$1"
  : > "$TRACE"
  bash "$runner" check 'two words' || rc=$?
  if [[ "$rc" != "$expected_status" || $(paste -sd ',' "$TRACE") != "$expected_trace" ]]; then
    echo "Unexpected result for $SCENARIO: status=$rc commands=$(cat "$TRACE")" >&2; exit 1
  fi
  [[ -z $(ls -A "$TMPDIR") && $(cat "$KUBECONFIG") == untouched ]]
  echo "PASS: $SCENARIO"
}
test_case success 0 create,check,delete
test_case list-error 23 ''
test_case collision 1 ''
test_case partial 24 create,delete
test_case wrong-context 1 create,delete
test_case failed 26 create,check,delete
test_case cleanup-error 1 create,check,delete
test_case blocked-and-cleanup-error 1 create,check,delete
test_case interrupt 143 create,check,delete

KIND_REUSE=1 test_case reuse-create 0 create,check
KIND_REUSE=1 test_case reuse-existing 0 export,check
KIND_REUSE=1 KIND_REUSE_CLUSTER=prod-cluster test_case reuse-bad-name 2 ''
KIND_CERTS_DIR="$sandbox/certs.d" test_case certs-dir 0 certs-config,create,check,delete
KIND_CLUSTER_PREFIX=opensaola-intent-redis test_case custom-prefix 0 create,check,delete
KIND_REUSE=1 KIND_CLUSTER_PREFIX=opensaola-intent-redis test_case reuse-custom-prefix 0 create,check
KIND_CLUSTER_PREFIX=prod-cluster test_case bad-prefix 2 ''
KIND_CLUSTER_PREFIX=opensaola-BAD test_case bad-prefix-upper 2 ''
