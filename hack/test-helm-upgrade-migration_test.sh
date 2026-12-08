#!/usr/bin/env bash
# No Kubernetes or container runtime is required for these contract checks.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
script="$repo/hack/test-helm-upgrade-migration.sh"
py_script="$repo/hack/test-helm-upgrade-migration.py"
sandbox=$(mktemp -d)
trap 'rm -rf "$sandbox"' EXIT
mkdir -p "$sandbox/bin"

bash_bin=$(command -v bash)
python3_bin=$(command -v python3)
ln -s "$(command -v dirname)" "$sandbox/bin/dirname"
ln -s "$python3_bin" "$sandbox/bin/python3"

# 1. Python runner compiles cleanly.
"$python3_bin" -m py_compile "$py_script"
echo "PASS: test-helm-upgrade-migration.py compiles cleanly"

# 2. Missing required binary exits 77 (BLOCKED) without touching clusters.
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

# 3. Invalid HELM_PREVIOUS_VERSION exits 2 before Docker or Kind access.
for tool in kubectl helm docker git saola; do
  printf '#!/bin/sh\nexit 0\n' >"$sandbox/bin/$tool"
  chmod +x "$sandbox/bin/$tool"
done
rc=0
PATH="$sandbox/bin" KIND_BIN="$sandbox/bin/kind" HELM_PREVIOUS_VERSION="bad-version" "$bash_bin" "$script" >"$sandbox/out" 2>&1 || rc=$?
[[ "$rc" == 2 ]] || { cat "$sandbox/out"; exit 1; }
grep -q 'HELM_PREVIOUS_VERSION must match' "$sandbox/out"
echo "PASS: invalid HELM_PREVIOUS_VERSION rejected with exit 2"

# 4. Invalid HELM_CANDIDATE_IMAGE exits 2 before Docker or Kind access.
rc=0
PATH="$sandbox/bin" KIND_BIN="$sandbox/bin/kind" HELM_PREVIOUS_VERSION="1.4.0" HELM_CANDIDATE_IMAGE="invalid-image-name" "$bash_bin" "$script" >"$sandbox/out" 2>&1 || rc=$?
[[ "$rc" == 2 ]] || { cat "$sandbox/out"; exit 1; }
grep -q 'HELM_CANDIDATE_IMAGE must match' "$sandbox/out"
echo "PASS: invalid HELM_CANDIDATE_IMAGE rejected with exit 2"
