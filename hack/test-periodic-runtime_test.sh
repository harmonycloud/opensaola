#!/usr/bin/env bash
# Offline contract tests for hack/test-periodic-runtime.sh, Python modules, and Kind configs.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
script="$repo/hack/test-periodic-runtime.sh"
py_runner="$repo/hack/test-periodic-runtime.py"
py_cases="$repo/hack/periodic_runtime_cases.py"
sandbox=$(mktemp -d)
trap 'rm -rf "$sandbox"' EXIT
mkdir -p "$sandbox/bin"

bash_bin=$(command -v bash)
python3_bin=$(command -v python3)
"$bash_bin" -n "$script"
echo "PASS: test-periodic-runtime.sh bash syntax ok"

# 1. Python modules compile cleanly and zookeeper_digest matches expected SHA-1 Base64.
"$python3_bin" -m py_compile "$py_runner" "$py_cases"
"$python3_bin" - "$py_runner" <<'PY'
import base64, hashlib, importlib.util, sys
from pathlib import Path

runner_path = Path(sys.argv[1])
sys.path.insert(0, str(runner_path.parent))
spec = importlib.util.spec_from_file_location("test_periodic_runtime", runner_path)
mod = importlib.util.module_from_spec(spec)
sys.modules["test_periodic_runtime"] = mod
spec.loader.exec_module(mod)

import periodic_runtime_cases  # noqa: F401

expected = base64.b64encode(hashlib.sha1(b"kafkaacl:PeriodicZk42").digest()).decode("ascii")
actual = mod.zookeeper_digest("kafkaacl", "PeriodicZk42")
assert actual == expected, f"digest mismatch: {actual} != {expected}"
PY
echo "PASS: Python runner modules compile cleanly and zookeeper_digest is exact"

# 2. Multi-node Kind fixtures define expected nodes and zone labels.
"$python3_bin" - "$repo" <<'PY'
from pathlib import Path
import sys

root = Path(sys.argv[1]) / "hack" / "fixtures" / "periodic"
zk = (root / "kind-3workers.yaml").read_text()
assert zk.count("role: control-plane") == 1
assert zk.count("role: worker") == 3
for zone in ("zone-a", "zone-b", "zone-c"):
    assert f"topology.kubernetes.io/zone={zone}" in zk

minio = (root / "kind-4workers-2zones.yaml").read_text()
assert minio.count("role: control-plane") == 1
assert minio.count("role: worker") == 4
assert minio.count("topology.kubernetes.io/zone=zone-a") == 2
assert minio.count("topology.kubernetes.io/zone=zone-b") == 2
PY
echo "PASS: Multi-node Kind fixtures validated"

ln -s "$(command -v dirname)" "$sandbox/bin/dirname"
ln -s "$python3_bin" "$sandbox/bin/python3"
ln -s "$(command -v mktemp)" "$sandbox/bin/mktemp"
ln -s "$(command -v rm)" "$sandbox/bin/rm"

# 3. Invalid --case rejects cleanly with exit 2.
rc=0
PATH="$sandbox/bin" "$bash_bin" "$script" --case bogus >"$sandbox/out" 2>&1 || rc=$?
[[ "$rc" == 2 ]] || { cat "$sandbox/out"; exit 1; }
grep -q "Invalid case" "$sandbox/out"
echo "PASS: invalid --case rejected with exit 2"

# 4. Invalid HELM_CANDIDATE_IMAGE rejects cleanly with exit 2.
rc=0
PATH="$sandbox/bin" HELM_CANDIDATE_IMAGE="bad-image" "$bash_bin" "$script" --case pending-upgrade >"$sandbox/out" 2>&1 || rc=$?
[[ "$rc" == 2 ]] || { cat "$sandbox/out"; exit 1; }
grep -q "HELM_CANDIDATE_IMAGE must match" "$sandbox/out"
echo "PASS: invalid HELM_CANDIDATE_IMAGE rejected with exit 2"

# 5. Missing required binary exits 77 (BLOCKED) without touching clusters.
cat >"$sandbox/bin/kind" <<'STUB'
#!/bin/sh
exit 0
STUB
chmod +x "$sandbox/bin/kind"

rc=0
PATH="$sandbox/bin" KIND_BIN="$sandbox/bin/kind" "$bash_bin" "$script" --case pending-upgrade >"$sandbox/out" 2>&1 || rc=$?
[[ "$rc" == 77 ]] || { cat "$sandbox/out"; exit 1; }
grep -q 'BLOCKED: Missing' "$sandbox/out"
echo "PASS: missing tool exits 77 (BLOCKED)"

# 6. Missing package repo for package-backed case exits 77 (BLOCKED).
for tool in kubectl helm docker git saola; do
  printf '#!/bin/sh\nexit 0\n' >"$sandbox/bin/$tool"
  chmod +x "$sandbox/bin/$tool"
done
cat >"$sandbox/bin/git" <<'STUB'
#!/bin/sh
case "$*" in
  *"rev-parse --is-inside-work-tree"*) exit 128 ;;
  *"rev-parse HEAD"*) echo "d0167e7000000000000000000000000000000000" ;;
  *"status --porcelain"*) exit 0 ;;
esac
exit 0
STUB
chmod +x "$sandbox/bin/git"

rc=0
PATH="$sandbox/bin" KIND_BIN="$sandbox/bin/kind" SAOLA_BIN="$sandbox/bin/saola" \
  HELM_CANDIDATE_IMAGE="opensaola-local/opensaola:test-tag" \
  PERIODIC_PACKAGES_ROOT="$sandbox/missing-packages" \
  "$bash_bin" "$script" --case zookeeper >"$sandbox/out" 2>&1 || rc=$?
[[ "$rc" == 77 ]] || { cat "$sandbox/out"; exit 1; }
grep -q 'BLOCKED: Missing package repository' "$sandbox/out"
echo "PASS: missing package repository exits 77 (BLOCKED)"

# 7. Subshell exit propagation preserves non-zero failure codes (e.g. 1 and 77).
mock_repo="$sandbox/mock-repo"
mkdir -p "$mock_repo/hack"
cp "$repo/hack/test-periodic-runtime.sh" "$mock_repo/hack/"
cat >"$mock_repo/hack/with-test-kind.sh" <<'STUB'
with_test_kind() {
  set -euo pipefail
  local child=
  cleanup_kind() {
    local status=$?
    trap - EXIT
    exit "$status"
  }
  trap cleanup_kind EXIT
  "$@" &
  child=$!
  wait "$child"
  exit 0
}
STUB
cat >"$mock_repo/hack/test-periodic-runtime.py" <<'STUB'
import sys
sys.exit(int(__import__("os").environ.get("MOCK_EXIT", "1")))
STUB
cat >"$sandbox/bin/git" <<'STUB'
#!/bin/sh
case "$*" in
  *"rev-parse HEAD"*) echo "d0167e7000000000000000000000000000000000" ;;
  *) exit 0 ;;
esac
STUB
chmod +x "$sandbox/bin/git"

rc=0
PATH="$sandbox/bin" KIND_BIN="$sandbox/bin/kind" SAOLA_BIN="$sandbox/bin/saola" \
  HELM_CANDIDATE_IMAGE="opensaola-local/opensaola:test-tag" MOCK_EXIT=1 \
  "$bash_bin" "$mock_repo/hack/test-periodic-runtime.sh" --case pending-upgrade >"$sandbox/out" 2>&1 || rc=$?
[[ "$rc" == 1 ]] || { cat "$sandbox/out"; exit 1; }

rc=0
PATH="$sandbox/bin" KIND_BIN="$sandbox/bin/kind" SAOLA_BIN="$sandbox/bin/saola" \
  HELM_CANDIDATE_IMAGE="opensaola-local/opensaola:test-tag" MOCK_EXIT=77 \
  "$bash_bin" "$mock_repo/hack/test-periodic-runtime.sh" --case pending-upgrade >"$sandbox/out" 2>&1 || rc=$?
[[ "$rc" == 77 ]] || { cat "$sandbox/out"; exit 1; }
echo "PASS: subshell exit codes (1 and 77) propagate through with_test_kind"
