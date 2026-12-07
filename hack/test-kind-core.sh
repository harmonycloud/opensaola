#!/usr/bin/env bash
# Consolidated core Helm + Manager + Workload E2E gate in a single local Kind cluster.
# Respects KIND_REUSE=1 / KIND_REUSE_CLUSTER / KIND_CERTS_DIR via hack/with-test-kind.sh.
set -euo pipefail
umask 077
repo=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo"

if [[ -z ${KIND_BIN:-} ]] && ! command -v kind >/dev/null 2>&1 && [[ -x bin/kind ]]; then
  export KIND_BIN="$repo/bin/kind"
fi
blocked() { echo "BLOCKED: $*" >&2; exit 77; }
for tool in "${KIND_BIN:-kind}" kubectl helm docker jq; do
  command -v "$tool" >/dev/null 2>&1 || blocked "Missing $tool"
done

candidate=${CORE_MANAGER_IMAGE:-opensaola-local/opensaola:dev-test}
if ! [[ $candidate =~ ^(.+)/opensaola:([a-zA-Z0-9_.-]+)$ ]]; then
  echo 'CORE_MANAGER_IMAGE must match <registry[/repo]>/opensaola:<tag>' >&2
  exit 2
fi
candidate_prefix=${BASH_REMATCH[1]}
candidate_tag=${BASH_REMATCH[2]}
hook_image=${CORE_KUBECTL_IMAGE:-ghcr.io/harmonycloud/kubectl:v1.30.14}
redis_image=${CORE_REDIS_IMAGE:-redis:7.2.7-alpine}

docker info >/dev/null 2>&1 || blocked "Docker daemon is not running"

host_platform() {
  case "$(uname -m)" in
    arm64|aarch64) echo "linux/arm64" ;;
    *) echo "linux/amd64" ;;
  esac
}

if [[ -z "${CORE_MANAGER_IMAGE:-}" ]] && ! docker image inspect "$candidate" >/dev/null 2>&1; then
  make docker-build IMG="$candidate" DOCKER_PLATFORM="$(host_platform)" || blocked "Failed to build manager image $candidate"
elif ! docker image inspect "$candidate" >/dev/null 2>&1; then
  blocked "CORE_MANAGER_IMAGE not found locally: $candidate"
fi

for img in "$hook_image" "$redis_image"; do
  docker image inspect "$img" >/dev/null 2>&1 || docker pull "$img" || blocked "Image is unavailable: $img"
done

source "$repo/hack/with-test-kind.sh"

run_core_e2e() {
  local sys_ns=opensaola-core-sys data_ns=opensaola-core-data app_ns=opensaola-core-app release=opensaola-core
  cleanup_core_release() {
    local status=$?
    if [[ "$status" != 0 && -f "$KUBECONFIG" ]]; then
      kubectl --request-timeout=10s -n "$sys_ns" get pods,jobs,leases -o wide >&2 || true
      kubectl --request-timeout=10s -n "$sys_ns" logs deploy/opensaola-core --tail=80 >&2 || true
      kubectl --request-timeout=10s get middleware,middlewareconfiguration,pvc,cm -A >&2 || true
    fi
    if [[ "${KIND_REUSE:-0}" == "1" && -f "$KUBECONFIG" ]]; then
      kubectl delete ns "$app_ns" --ignore-not-found --wait=false >/dev/null 2>&1 || true
      helm uninstall "$release" -n "$sys_ns" >/dev/null 2>&1 || true
      kubectl delete ns "$sys_ns" "$data_ns" --ignore-not-found --wait=false >/dev/null 2>&1 || true
    fi
    exit "$status"
  }
  trap cleanup_core_release EXIT

  for img in "$candidate" "$hook_image" "$redis_image"; do
    bash "$repo/hack/load-test-kind-image.sh" "$KIND_CLUSTER" "$img"
  done

  if [[ "${KIND_REUSE:-0}" == "1" ]]; then
    helm uninstall "$release" -n "$sys_ns" >/dev/null 2>&1 || true
    kubectl delete ns "$app_ns" "$sys_ns" --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1 || true
  fi

  helm upgrade --install "$release" "$repo/chart/opensaola" \
    --namespace "$sys_ns" --create-namespace \
    --set replicas=1 \
    --set-string fullnameOverride=opensaola-core \
    --set-string config.dataNamespace="$data_ns" \
    --set config.createDataNamespace=true \
    --set-string image.registry="$candidate_prefix" \
    --set-string global.repository= \
    --set-string image.tag="$candidate_tag" \
    --set-string image.pullPolicy=IfNotPresent \
    --set-string kubectl.image.registry=ghcr.io \
    --set-string kubectl.image.repository=harmonycloud \
    --wait --timeout 3m

  # 1. Manager readiness, CRD registration hook, leader election Lease, and protected data namespace.
  kubectl -n "$sys_ns" rollout status deploy/opensaola-core --timeout=120s
  kubectl wait --for=condition=Established --timeout=60s crd/middlewares.middleware.cn crd/middlewareoperators.middleware.cn crd/middlewarebaselines.middleware.cn crd/middlewareconfigurations.middleware.cn
  kubectl -n "$sys_ns" get lease 5056ac73.middleware.cn >/dev/null
  [[ $(kubectl get ns "$data_ns" -o 'go-template={{index .metadata.annotations "helm.sh/resource-policy"}}') == "keep" ]]
  echo "PASS: production Helm deploy, CRDs, leader election Lease and data namespace keep policy"

  # 2. Offline Redis workload + PersistentVolumeClaim creation & data persistence.
  kubectl create namespace "$app_ns"
  kubectl apply -f - <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: core-redis-data
  namespace: $app_ns
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests:
      storage: 64Mi
---
apiVersion: middleware.cn/v1
kind: MiddlewareBaseline
metadata:
  name: core-redis
  labels:
    middleware.cn/packagename: core-pkg
spec:
  gvk: {group: apps, version: v1, kind: Deployment}
  parameters:
    replicas: 1
    strategy: {type: Recreate}
    selector: {matchLabels: {app: core-redis}}
    template:
      metadata: {labels: {app: core-redis}}
      spec:
        containers:
        - name: redis
          image: $redis_image
          imagePullPolicy: IfNotPresent
          readinessProbe:
            exec: {command: [redis-cli, PING]}
            periodSeconds: 2
          volumeMounts: [{name: data, mountPath: /data}]
        volumes:
        - name: data
          persistentVolumeClaim: {claimName: core-redis-data}
---
apiVersion: middleware.cn/v1
kind: Middleware
metadata:
  name: core-redis
  namespace: $app_ns
  labels:
    middleware.cn/packagename: core-pkg
spec:
  baseline: core-redis
  necessary: {}
  parameters: {}
EOF

  await_mid() {
    local until_time=$((SECONDS + 180)) filter=$1 current
    while (( SECONDS < until_time )); do
      current=$(kubectl -n "$app_ns" get mid core-redis -o json)
      if jq -e "$filter" <<<"$current" >/dev/null; then return 0; fi
      sleep 2
    done
    jq '.status' <<<"$current" >&2
    echo "Timed out waiting for core-redis MID: $filter" >&2
    return 1
  }

  await_mid '.status.state == "Available" and .status.observedGeneration == .metadata.generation'
  kubectl -n "$app_ns" rollout status deploy/core-redis --timeout=120s
  local pvc_uid token
  pvc_uid=$(kubectl -n "$app_ns" get pvc core-redis-data -o jsonpath='{.metadata.uid}')
  token="core-$pvc_uid"
  [[ $(kubectl -n "$app_ns" exec deploy/core-redis -- redis-cli --raw SET core-key "$token") == "OK" ]]
  [[ $(kubectl -n "$app_ns" exec deploy/core-redis -- redis-cli --raw SAVE) == "OK" ]]
  echo "PASS: core-redis MID Available and persistent data written"

  # 3. Configuration publish, suspend-reconcile pause/resume, and delete cleanup.
  kubectl apply -f - <<'EOF'
apiVersion: middleware.cn/v1
kind: MiddlewareConfiguration
metadata:
  name: core-config
  labels:
    middleware.cn/packagename: core-pkg
spec:
  template: |
    apiVersion: v1
    kind: ConfigMap
    metadata: {name: core-config}
    data: {value: managed}
EOF
  kubectl -n "$app_ns" patch mid core-redis --type merge -p '{"spec":{"configurations":[{"name":"core-config"}]}}'
  await_mid '.status.state == "Available" and .status.observedGeneration == .metadata.generation and ([.status.renderedConfigurationResources[].name] == ["core-config"])'
  kubectl -n "$app_ns" get cm core-config >/dev/null

  kubectl -n "$app_ns" annotate mid core-redis middleware.cn/suspend-reconcile=true --overwrite
  await_mid '.metadata.generation as $gen | (.status.conditions // [] | any(.type == "ReconcilePaused" and .status == "True" and .observedGeneration == $gen)) and ((.status.reconcilePause.snapshotSecret // "") != "")'
  local snapshot_secret
  snapshot_secret=$(kubectl -n "$app_ns" get mid core-redis -o jsonpath='{.status.reconcilePause.snapshotSecret}')
  kubectl -n "$app_ns" get secret "$snapshot_secret" >/dev/null
  kubectl -n "$app_ns" patch deploy core-redis --type json -p '[{"op":"add","path":"/metadata/annotations/external.example~1note","value":"kept"}]'
  kubectl -n "$app_ns" annotate mid core-redis middleware.cn/resume-policy=apply --overwrite
  await_mid '.status.state == "Available" and .status.observedGeneration == .metadata.generation and ((.status.conditions // [] | any(.type == "ReconcilePaused")) | not) and (.status.reconcilePause == null) and ((.metadata.annotations["middleware.cn/suspend-reconcile"] // "") == "") and ((.metadata.annotations["middleware.cn/resume-policy"] // "") == "")'
  if kubectl -n "$app_ns" get secret "$snapshot_secret" >/dev/null 2>&1; then
    kubectl -n "$app_ns" wait --for=delete "secret/$snapshot_secret" --timeout=30s
  fi
  kubectl -n "$app_ns" get deploy core-redis -o json | jq -e '.metadata.annotations["external.example/note"] == "kept"' >/dev/null
  echo "PASS: configuration mounted and suspend-reconcile/resume preserved external annotation"

  # 4. Delete MID cleans managed resources while preserving PVC.
  kubectl -n "$app_ns" delete mid core-redis --timeout=120s
  if kubectl -n "$app_ns" get cm core-config >/dev/null 2>&1; then
    kubectl -n "$app_ns" wait --for=delete cm/core-config --timeout=60s
  fi
  [[ $(kubectl -n "$app_ns" get pvc core-redis-data -o jsonpath='{.metadata.uid}') == "$pvc_uid" ]]
  [[ $(kubectl -n "$app_ns" get ns "$app_ns" >/dev/null 2>&1; echo $?) == 0 ]]
  echo "PASS: deleted MID cleaned ConfigMap and retained PVC"
}

with_test_kind run_core_e2e
