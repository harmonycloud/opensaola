# OpenSaola Testing Guide

Use `make test-middleware-lifecycle` for Redis, PostgreSQL, MySQL, Kafka and Nacos (and optionally `python3 scripts/test-middleware-lifecycle.py --case qdrant` for a Direct-StatefulSet package without an Operator). The [package-by-workflow matrix](middleware-lifecycle_zh.md) lists the package revisions, prerequisites, protocol checks, supported recovery and cleanup assertions.

> Chinese version: [testing-guide_zh.md](testing-guide_zh.md)

This guide covers how to run every level of tests in the OpenSaola project, from fast unit tests to full end-to-end validation on a Kind cluster.

## Choose a validation profile

| Profile | Command | Coverage |
|---|---|---|
| PR | `bash scripts/test_all_gates.sh pr` | Units, race, lint, envtest, build, Helm, core Kind loop (`test-kind-core`), controller smoke, Redis fields and catalog retention |
| Release | `make test-release` | PR checks with race-enabled envtest, an in-place Helm upgrade, six original-package cases and active fuzzing |
| Performance | `make test-performance` | Go benchmarks and alternating baseline/candidate field writes against fresh API servers |
| Full | `make test-full` | Release, five-package lifecycles and performance, sequentially |

Run from the repository root with Go, Python 3, Docker, Kind, kubectl and Helm. Point `MIDDLEWARE_FIXTURES` to the [original-package fixtures](middleware-matrix.md) for release runs. Every attempt writes a fresh directory under `TEST_REPORT_DIR` (default: system temp) containing a per-gate log and `summary.tsv`. Direct script exit codes are 0 for all passed, 1 if any gate failed and 77 if blocked with no other failures. Make reports its own nonzero exit code; consult the summary for individual results.

Helm upgrades use the latest stable local tag and the default CRD hook. Set `HELM_PREVIOUS_VERSION=1.5.1` to cross the Configuration checkpoint schema change, or run `make test-helm-upgrade-migration` (default `HELM_PREVIOUS_VERSION=1.4.0`) to exercise data-namespace keep-policy guards, `reconcileOverridesSecret` / active-pause migrations, v1→v2 intent ledgers, Operator updates, and Phase 3C CRD validations. Use `HELM_PREVIOUS_CHART` for an offline chart and `HELM_CANDIDATE_IMAGE` for a manager built from working-tree changes. To verify `kubeVersion >= 1.21` compatibility against an older Kubernetes API server, run `KIND_NODE_IMAGE=kindest/node:v1.24.17 make test-kind-core`.

Performance inputs are `PERF_BASE_REF`, `PERF_PAIRS` and `KUBEBUILDER_ASSETS`. The same probe runs on both revisions, alternating order. Compare throughput and P95 for 1 KiB at 8 workers and 64 KiB at 32 workers on an idle host. Incorrect data, failed withdrawal and any write on unchanged input fail the test.

`make test-envtest` also requires PASS events for named historical behavior checks, including both accepted API defaults on a 5Gi claim and rejected rewrites to 1Gi. Update the [behavior mapping](../hack/check-regression-events.py) alongside intentional changes to those tests.

For topology-specific checks (in-flight `pending-upgrade` interruption & restart recovery, MinIO node loss and dual storage classes, ZooKeeper election and restart, and Kafka strict ZK ACLs + post-rollout exporter metrics), run `make test-periodic-runtime` (`hack/test-periodic-runtime.sh --case pending-upgrade|zookeeper|minio|kafka|all`) alongside the [periodic runtime checklist](periodic-runtime-checks_zh.md) and record their outcomes separately. Official Redis Sentinel / PostgreSQL / MySQL runs under `make test-middleware-lifecycle` require private Harbor images and report `BLOCKED` (exit `77`) when unavailable locally.

## Test Tiers Overview

| Tier | Command | Scope | Dependencies |
|------|---------|-------|--------------|
| L1 Unit | `make test` | Default tests (with kubeconfig isolation, predicates, synctest virtual clock) and coverage floor check | None |
| L1 Race | `make test-race` | Same as unit, with `-race` detector | None |
| L2 Envtest | `make test-envtest` | API server integration tests (supports `ENVTEST_FLAGS="-race"`, real Manager wiring & historical behavior receipts) | envtest binaries |
| L3 Local Kind Core | `make test-kind-core` | Single Kind cluster running production Helm Chart (2-replica HA Lease failover, 10s unready polling diagnostic, sidecar/selector drift preservation, Configuration prune & `orphan`, `MiddlewareAction` CMD/HTTP, Phase 3C CRD admission, Redis + pause/resume; supports `KIND_NODE_IMAGE`) | Kind + Docker + Helm |
| L3 Upgrade Migration | `make test-helm-upgrade-migration` | Cross-version upgrade migration rehearsal (default `HELM_PREVIOUS_VERSION=1.4.0` to working tree) covering guards, state migrations, and PVC preservation | Kind + Docker + Helm + CLI + packages |
| L3/L4 Periodic Runtime | `make test-periodic-runtime` | Sequential multi-node/fault-injection checks: `pending-upgrade` interruption & restart recovery, ZooKeeper 3-worker leader failover + `restart` Action, MinIO 4-member degraded R/W + dual-AZ/dual-SC, Kafka strict ZK SASL/digest ACL + post-rollout exporter metrics | Kind + Docker + Helm + CLI + packages/images |
| L3 E2E Smoke | `make test-e2e-smoke` | Basic manager deployment on Kind | Kind cluster + Docker |
| L4 Full Packages | `make test-middleware-lifecycle` / `make test-release` | Five real middleware package lifecycles (plus optional `--case qdrant` Direct-StatefulSet mode) and full release gates | Kind + package fixtures |
| Bench | `make bench` | Performance benchmarks | None |

## Running Unit Tests

```bash
make test
```

This runs packages with default-tagged tests and writes `cover.out`. Run `make test-envtest` for API server integration cases.

To run a specific package:

```bash
go test ./internal/cache/... -v
go test ./pkg/tools/... -v -run TestReadTarInfo
```

## Running Integration Tests (envtest)

Controller tests use the `envtest` framework, which provides a local API server and etcd without needing a full cluster.

```bash
# First time only: download Kubernetes binaries for envtest
make setup-envtest

# Run controller envtest tests
make test-envtest
```

## Building and Deploying for Manual Testing

```bash
# Build Docker image
make docker-build IMG=opensaola:v0.1.0

# Install CRDs into the current cluster
make install

# Deploy operator
make deploy IMG=opensaola:v0.1.0

# Verify
kubectl get pods -n opensaola-system
kubectl logs -n opensaola-system deploy/opensaola-controller-manager --tail=20

# Undeploy when done
make undeploy
make uninstall
```

## Isolated and Reusable Local Kind Clusters

`make test-e2e-smoke`, `make test-e2e`, `make test-kind-core`, and `make test-fields-redis` all use `hack/with-test-kind.sh` with a private temporary `KUBECONFIG` so your active kubectl context is never modified:

- **Default disposable mode (CI recommended)**: creates a fresh cluster and deletes it on exit.
- **Reusable local dev mode**: set `KIND_REUSE=1` to reuse an `opensaola-*` dev cluster (default `opensaola-dev-test`):

```bash
# Prepare and reuse a persistent local Kind dev cluster
make kind-dev-up
KIND_REUSE=1 make test-kind-core
KIND_REUSE=1 make test-fields-redis

# Optional local registry mirrors / certs.d host directory
KIND_REUSE=1 KIND_CERTS_DIR="$HOME/.config/containerd/certs.d" make test-kind-core

# Clean up the reusable dev cluster when finished
make kind-dev-down
```

## Writing Unit Tests and Envtest Suites

- Reuse [internal/testutil](../internal/testutil) when adding tests:
  - Call `testutil.IsolateKubeconfig()` in `TestMain` so unit tests never accidentally connect to `~/.kube/config`;
  - Use `testutil.CaptureGoroutines()` and `testutil.VerifyNoGoroutineLeaks(t, before)` for goroutine lifecycle tests;
  - Prefer Go's `testing/synctest` instead of real `time.Sleep`;
  - Share envtest instances lazily per package via `testutil.StartEnvtest` for read-only CRD tests, keeping tests that dynamically mutate the same CRD/OpenAPI schema isolated.

## Code Coverage

```bash
# Run tests and open HTML coverage report in browser
make coverage
```

This runs `make test` first, then opens `cover.out` as an interactive HTML report.

## Benchmarks

```bash
make bench
```

To compare two benchmark runs:

```bash
make bench > /tmp/old.txt
# ... make changes ...
make bench > /tmp/new.txt
make benchstat BENCH_OLD=/tmp/old.txt BENCH_NEW=/tmp/new.txt
```

## Using saola-cli for E2E Validation

Use `make test-e2e` from the matching [saola-cli](https://github.com/harmonycloud/saola-cli) development branch. It installs a package and creates instances on the current cluster. Use a disposable cluster.

### Prerequisites
- Deploy the OpenSaola build under test. Prepare Bash, kubectl, jq, Go, Make and a ClickHouse package directory.
- The default samples need the `standard` storage class, a ZooKeeper service at `zookeeper.zoo1ns` and ClickHouse and Operator images accessible to the nodes.

### Running saola-cli E2E
The script builds the CLI and uses the running controller. Set `OPENSAOLA_DIR` only when you want to build and deploy the controller again.

```bash
cd ../saola-cli
kubectl config current-context
PKG_DIR=../dataservice-baseline/clickhouse make test-e2e
```

The default ClickHouse samples live in `saola-cli/docs/e2e-samples/`. Check the log for skipped instance steps. The script checks the package, baselines, instances, temporary table reads and writes, and **same-version republication** of the MO and MID. Cleanup deletes the MID, waits for its ClickHouseInstallation to disappear, then removes the MO and uninstalls the test package. Namespaces, CRDs and external dependencies remain.

## Lifecycle Test Scenarios

These manual test scenarios verify the operator's behavior across the full resource lifecycle. Run them after deploying the operator (see "Build and Deploy for Testing").

### Delete Lifecycle
1. Create a Middleware: `kubectl apply -f <middleware.yaml>`
2. Wait for Available: `kubectl get mid -n <ns> -w`
3. Delete: `kubectl delete mid <name> -n <ns>`
4. Verify finalizer runs: `kubectl get mid <name> -n <ns>` (should show Terminating briefly)
5. Verify pods terminate: `kubectl get pods -n <ns>` (middleware pods should disappear)
6. Verify child CRs removed: `kubectl get chi -n <ns>` (ClickHouseInstallation should be gone)

### Upgrade Lifecycle

1. Use two compatible package versions. Record instance and PVC UIDs and write a value for later verification. Pass the package version to `--to-version`. ClickHouse `24.8` is the application version.
2. Follow the [upgrade guide](upgrade-guide.md#upgrading-middleware-packages). Publish the target, upgrade the matching MO, verify its Deployment rollout, then upgrade the original MID. Skip the MO for direct-GVK instances.
3. For each object, verify the target package and baseline, cleared request and publication markers, and current-generation `Updating=True / UpdatingSuccess`. Inspect the actual resources and workload and read back the original value. Observing `Available` alone is insufficient.
4. Test failures separately. A rejected target installation should record `UpdatingFailed` even when the old version stays `Available`. For a transient write failure after switching, verify that `middleware.cn/pending-upgrade` remains and publication resumes after fixing the cause.

### Error Recovery
1. Create Middleware with non-existent baseline: `spec.baseline: "nonexistent-baseline"`
2. Verify Unavailable state with error condition: `kubectl get mid <name> -n <ns> -o jsonpath='{.status}'`
3. Fix the baseline reference: `kubectl edit mid <name> -n <ns>`
4. Verify auto-recovery to Available

### Operator Restart Recovery
1. Create Middleware, wait for Available
2. Kill operator pod: `kubectl delete pod -n opensaola-system -l control-plane=controller-manager`
3. Wait for new pod: `kubectl get pods -n opensaola-system -w`
4. Verify Middleware state unchanged: `kubectl get mid -n <ns>`

## CI Checks (run locally before pushing)

```bash
make lint                                      # golangci-lint
make test                                      # unit tests
make manifests generate && git diff --exit-code # CRD drift check
```
