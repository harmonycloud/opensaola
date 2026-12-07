#!/usr/bin/env bash
# No Kubernetes or container runtime is required for these contract checks.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
script="$repo/hack/test-kind-core.sh"
sandbox=$(mktemp -d)
trap 'rm -rf "$sandbox"' EXIT
mkdir -p "$sandbox/bin"

bash_bin=$(command -v bash)
ln -s "$(command -v dirname)" "$sandbox/bin/dirname"

# 1. Missing required binary exits 77 (BLOCKED) without touching clusters.
cat >"$sandbox/bin/kind" <<'STUB'
#!/bin/sh
exit 0
STUB
chmod +x "$sandbox/bin/kind"

rc=0
PATH="$sandbox/bin" KIND_BIN="$sandbox/bin/kind" "$bash_bin" "$script" >"$sandbox/out" 2>&1 || rc=$?
[[ "$rc" == 77 ]] || { cat "$sandbox/out"; exit 1; }
grep -q 'BLOCKED: Missing' "$sandbox/out"
echo "PASS: missing tool exits 77 (BLOCKED)"

# 2. Invalid CORE_MANAGER_IMAGE exits 2 before checking Docker or Kind.
for tool in kubectl helm docker jq; do
  printf '#!/bin/sh\nexit 0\n' >"$sandbox/bin/$tool"
  chmod +x "$sandbox/bin/$tool"
done
rc=0
PATH="$sandbox/bin" KIND_BIN="$sandbox/bin/kind" CORE_MANAGER_IMAGE="invalid-image-name" "$bash_bin" "$script" >"$sandbox/out" 2>&1 || rc=$?
[[ "$rc" == 2 ]] || { cat "$sandbox/out"; exit 1; }
grep -q 'CORE_MANAGER_IMAGE must match' "$sandbox/out"
echo "PASS: invalid CORE_MANAGER_IMAGE rejected with exit 2"
