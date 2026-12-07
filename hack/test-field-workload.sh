#!/usr/bin/env bash
# Run only against a private Kind cluster provisioned by hack/with-test-kind.sh, never the caller's context.
set -euo pipefail
umask 077
repo=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo"
mode=${1:?expected redis or kafka}
export KIND_BIN=${KIND_BIN:-kind}
case "$mode" in
    redis) ;;
    kafka)
        : "${KAFKA_PACKAGE_DIR:?set the original Kafka package directory}"
        : "${KAFKA_FIXTURES:?set the directory containing mo.json, mid.json and dependencies.yaml}"
        for path in "$KAFKA_PACKAGE_DIR/metadata.yaml" "$KAFKA_FIXTURES/mo.json" "$KAFKA_FIXTURES/mid.json" "$KAFKA_FIXTURES/dependencies.yaml"; do
            test -s "$path" || { echo "Missing Kafka fixture: $path" >&2; exit 1; }
        done
        command -v "${SAOLA_BIN:-saola}" >/dev/null
        if [[ -n "${KAFKA_PREVIOUS_MANAGER:-}" ]]; then
            [[ "$KAFKA_PREVIOUS_MANAGER" = /* && -x "$KAFKA_PREVIOUS_MANAGER" ]] || { echo "Expected an absolute path to the previous manager" >&2; exit 1; }
        fi
        ;;
    *) echo 'Expected redis or kafka' >&2; exit 2 ;;
esac

export KIND_CLUSTER_PREFIX="opensaola-intent-$mode"
source "$repo/hack/with-test-kind.sh"

run_field_workload() {
    local tmp manager_pid=
    tmp=$(dirname "$KUBECONFIG")
    dump_and_stop_manager() {
        local status=$?
        if [[ -n "$manager_pid" ]]; then
            kill "$manager_pid" 2>/dev/null || true
            wait "$manager_pid" 2>/dev/null || true
        fi
        if [[ "$status" != 0 && -f "$KUBECONFIG" ]]; then
            kubectl --request-timeout=10s get pods -A -o wide >&2 || true
            kubectl --request-timeout=10s get middlewarepackages,mo,mid -A \
                -o 'custom-columns=KIND:.kind,NAME:.metadata.name,STATE:.status.state,REASON:.status.conditions[*].reason' >&2 || true
        fi
        exit "$status"
    }
    trap dump_and_stop_manager EXIT

    kubectl apply --server-side -f config/crd/bases
    kubectl wait --for=condition=Established --timeout=90s -f config/crd/bases

    if [[ "$mode" == redis ]]; then
        local img=redis:7.2.7-alpine
        docker image inspect "$img" >/dev/null 2>&1 || docker pull "$img"
        bash hack/load-test-kind-image.sh "$KIND_CLUSTER" "$img"
        OPENSAOLA_LOCAL_INTENT_KUBECONFIG="$KUBECONFIG" go test -tags integration ./internal/apply -run '^TestLocalIntentReconcile$' -v -count=1 -timeout 20m
    else
        # Optional preloaded OCI/docker archives, one platform per tar. Otherwise
        # kubelet pulls the exact images selected by the package and its manifests.
        local archive
        for archive in "$KAFKA_FIXTURES"/images/*.tar; do
            [[ -f "$archive" ]] || continue
            docker exec -i "$KIND_CLUSTER-control-plane" ctr -n k8s.io images import --local --all-platforms - < "$archive"
        done
        go build -o "$tmp/manager" ./cmd
        # config.Initialize resolves these relative to the manager working directory.
        mkdir -p "$tmp/pkg/config"
        cp pkg/config/config.yaml "$tmp/pkg/config/"
        python3 -c 'import hashlib, sys; print("Candidate manager SHA256", hashlib.sha256(open(sys.argv[1], "rb").read()).hexdigest())' "$tmp/manager"
        start_manager() {
            (cd "$tmp" && unset opensaola_env && exec "$1" --leader-elect=false --metrics-bind-address=0 --health-probe-bind-address=0) >"$tmp/$2.log" 2>&1 &
            manager_pid=$!
            sleep 1
            kill -0 "$manager_pid" || { echo "The $2 manager exited during startup" >&2; exit 1; }
        }
        start_manager "${KAFKA_PREVIOUS_MANAGER:-$tmp/manager}" initial
        python3 hack/test-kafka-fields.py prepare
        if [[ -n "${KAFKA_PREVIOUS_MANAGER:-}" ]]; then
            kill "$manager_pid"
            wait "$manager_pid"
            start_manager "$tmp/manager" candidate
        fi
        python3 hack/test-kafka-fields.py withdraw
    fi
}

with_test_kind run_field_workload
