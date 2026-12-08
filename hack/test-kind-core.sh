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
      kubectl delete middlewarebaseline/core-redis middlewareoperatorbaseline/core-op-baseline \
        middlewareconfiguration/core-config middlewareconfiguration/core-orphan \
        middlewareactionbaseline/core-action-pass middlewareactionbaseline/core-action-fail \
        --ignore-not-found --wait=false >/dev/null 2>&1 || true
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
    kubectl delete middlewarebaseline/core-redis middlewareoperatorbaseline/core-op-baseline \
      middlewareconfiguration/core-config middlewareconfiguration/core-orphan \
      middlewareactionbaseline/core-action-pass middlewareactionbaseline/core-action-fail \
      --ignore-not-found --wait=true --timeout=60s >/dev/null 2>&1 || true
  fi

  helm upgrade --install "$release" "$repo/chart/opensaola" \
    --namespace "$sys_ns" --create-namespace \
    --set replicas=2 \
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

  # 1. HA Manager readiness, CRD registration hook, leader election Lease, and protected data namespace.
  kubectl -n "$sys_ns" rollout status deploy/opensaola-core --timeout=120s
  [[ $(kubectl -n "$sys_ns" get deploy opensaola-core -o jsonpath='{.status.readyReplicas}') == "2" ]]
  kubectl wait --for=condition=Established --timeout=60s crd/middlewares.middleware.cn crd/middlewareoperators.middleware.cn crd/middlewarebaselines.middleware.cn crd/middlewareconfigurations.middleware.cn crd/middlewareactions.middleware.cn crd/middlewareactionbaselines.middleware.cn crd/middlewareoperatorbaselines.middleware.cn
  local initial_holder leader_pod new_holder
  initial_holder=$(kubectl -n "$sys_ns" get lease 5056ac73.middleware.cn -o jsonpath='{.spec.holderIdentity}')
  [[ -n "$initial_holder" ]]
  leader_pod=${initial_holder%_*}
  kubectl -n "$sys_ns" get pod "$leader_pod" >/dev/null
  [[ $(kubectl get ns "$data_ns" -o 'go-template={{index .metadata.annotations "helm.sh/resource-policy"}}') == "keep" ]]
  echo "PASS: HA Helm deploy (2/2), CRDs, leader election Lease ($leader_pod) and data namespace keep policy"

  await_obj() {
    local until_time=$((SECONDS + 180)) kind=$1 name=$2 filter=$3 current
    while (( SECONDS < until_time )); do
      current=$(kubectl -n "$app_ns" get "$kind" "$name" -o json)
      if jq -e "$filter" <<<"$current" >/dev/null; then return 0; fi
      sleep 2
    done
    jq '.status' <<<"$current" >&2
    echo "Timed out waiting for $kind/$name: $filter" >&2
    return 1
  }

  await_mid() { await_obj mid core-redis "$1"; }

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

  await_mid '.status.state == "Available" and .status.observedGeneration == .metadata.generation'
  kubectl -n "$app_ns" rollout status deploy/core-redis --timeout=120s
  local pvc_uid token
  pvc_uid=$(kubectl -n "$app_ns" get pvc core-redis-data -o jsonpath='{.metadata.uid}')
  token="core-$pvc_uid"
  [[ $(kubectl -n "$app_ns" exec deploy/core-redis -- redis-cli --raw SET core-key "$token") == "OK" ]]
  [[ $(kubectl -n "$app_ns" exec deploy/core-redis -- redis-cli --raw SAVE) == "OK" ]]
  echo "PASS: core-redis MID Available and persistent data written"

  # 3. HA Leader failover: delete active leader pod and verify standby acquires Lease and resumes.
  kubectl -n "$sys_ns" delete pod "$leader_pod" --wait=false >/dev/null
  local failover_deadline=$((SECONDS + 90))
  while (( SECONDS < failover_deadline )); do
    new_holder=$(kubectl -n "$sys_ns" get lease 5056ac73.middleware.cn -o jsonpath='{.spec.holderIdentity}')
    if [[ -n "$new_holder" && "$new_holder" != "$initial_holder" ]]; then
      break
    fi
    sleep 2
  done
  [[ -n "${new_holder:-}" && "$new_holder" != "$initial_holder" ]]
  kubectl -n "$sys_ns" rollout status deploy/opensaola-core --timeout=120s
  [[ $(kubectl -n "$app_ns" exec deploy/core-redis -- redis-cli --raw GET core-key) == "$token" ]]
  echo "PASS: HA leader failover transferred Lease from $initial_holder to $new_holder"

  # 4. Configuration publish, dynamic disable pruning (delete vs orphan), and suspend-reconcile/resume.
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
---
apiVersion: middleware.cn/v1
kind: MiddlewareConfiguration
metadata:
  name: core-orphan
  labels:
    middleware.cn/packagename: core-pkg
spec:
  template: |
    apiVersion: v1
    kind: ConfigMap
    metadata:
      name: core-orphan
      annotations:
        middleware.cn/configurationDisablePolicy: orphan
    data: {value: orphaned}
EOF
  kubectl -n "$app_ns" patch mid core-redis --type merge -p '{"spec":{"configurations":[{"name":"core-config"},{"name":"core-orphan"}]}}'
  await_mid '.status.state == "Available" and .status.observedGeneration == .metadata.generation and ([.status.renderedConfigurationResources[].name] | sort == ["core-config","core-orphan"])'
  kubectl -n "$app_ns" get cm core-config core-orphan >/dev/null
  kubectl -n "$app_ns" get cm core-orphan -o json | jq -e '(.metadata.ownerReferences // [] | any(.controller == true)) | not' >/dev/null

  kubectl -n "$app_ns" patch mid core-redis --type merge -p '{"spec":{"configurations":[{"name":"core-orphan"}]}}'
  await_mid '.status.state == "Available" and .status.observedGeneration == .metadata.generation and ([.status.renderedConfigurationResources[].name] == ["core-orphan"])'
  if kubectl -n "$app_ns" get cm core-config >/dev/null 2>&1; then
    kubectl -n "$app_ns" wait --for=delete cm/core-config --timeout=60s
  fi
  kubectl -n "$app_ns" get cm core-orphan >/dev/null
  echo "PASS: configuration mounted, dynamic disable pruned core-config and preserved orphan ConfigMap"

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
  echo "PASS: suspend-reconcile/resume preserved external annotation"

  # 5. MiddlewareOperator unready 10s polling diagnostic & recovery + sidecar/selector drift retention.
  kubectl apply -f - <<EOF
apiVersion: middleware.cn/v1
kind: MiddlewareOperatorBaseline
metadata:
  name: core-op-baseline
  labels:
    middleware.cn/packagename: core-pkg
spec:
  gvks:
  - name: v1
    group: core.opensaola.test
    version: v1
    kind: CoreDummy
  globe:
    repository: broken
    project: rev1
  permissionScope: Namespace
  deployment:
    spec:
      replicas: 1
      selector:
        matchLabels:
          app: core-op
      template:
        metadata:
          labels:
            app: core-op
        spec:
          serviceAccountName: default
          containers:
          - name: operator
            image: '{{ if eq .Globe.repository "valid" }}redis:7.2.7-alpine{{ else }}invalid.local/opensaola-missing:bad{{ end }}'
            imagePullPolicy: IfNotPresent
            command: ["sh", "-c", "sleep 3600"]
            env:
            - name: OP_REV
              value: '{{ .Globe.project }}'
---
apiVersion: middleware.cn/v1
kind: MiddlewareOperator
metadata:
  name: core-op
  namespace: $app_ns
  labels:
    middleware.cn/packagename: core-pkg
spec:
  baseline: core-op-baseline
  globe:
    repository: broken
    project: rev1
EOF
  await_obj mo core-op '.status.state == "Available" and .status.observedGeneration == .metadata.generation and ((.status.ready // false) == false) and ((.status.runtime // "") | test("ErrImagePull|ImagePullBackOff"))'
  echo "PASS: single-namespace 10s polling reported unready image-pull diagnostic"

  kubectl -n "$app_ns" patch mo core-op --type merge -p '{"spec":{"globe":{"repository":"valid","project":"rev1"}}}'
  await_obj mo core-op '.status.state == "Available" and .status.observedGeneration == .metadata.generation and .status.ready == true and .status.runtime == "Ready"'
  kubectl -n "$app_ns" rollout status deploy/core-op --timeout=120s
  local op_deploy_uid op_selector
  op_deploy_uid=$(kubectl -n "$app_ns" get deploy core-op -o jsonpath='{.metadata.uid}')
  op_selector=$(kubectl -n "$app_ns" get deploy core-op -o json | jq -c '.spec.selector')
  kubectl -n "$app_ns" patch deploy core-op --type strategic -p '{
    "spec": {
      "replicas": 2,
      "template": {
        "metadata": {
          "labels": {"sidecar.example/injected": "true"}
        },
        "spec": {
          "containers": [
            {"name": "operator", "env": [{"name": "OP_REV", "value": "drifted"}]},
            {"name": "injected-sidecar", "image": "redis:7.2.7-alpine", "imagePullPolicy": "IfNotPresent", "command": ["sh", "-c", "sleep 3600"]}
          ]
        }
      }
    }
  }'
  local drift_deadline=$((SECONDS + 90)) op_reconciled=0
  while (( SECONDS < drift_deadline )); do
    if kubectl -n "$app_ns" get deploy core-op -o json | jq -e '
      .spec.replicas == 1 and
      ([.spec.template.spec.containers[] | select(.name == "operator")][0].env // [] | any(.name == "OP_REV" and .value == "rev1"))
    ' >/dev/null; then
      op_reconciled=1
      break
    fi
    sleep 2
  done
  [[ "$op_reconciled" == "1" ]]
  kubectl -n "$app_ns" get deploy core-op -o json | jq -e --arg uid "$op_deploy_uid" --argjson sel "$op_selector" '
    .metadata.uid == $uid and
    .spec.selector == $sel and
    .spec.template.metadata.labels["sidecar.example/injected"] == "true" and
    ([.spec.template.spec.containers[].name] | index("injected-sidecar") != null)
  ' >/dev/null
  kubectl -n "$app_ns" delete mo core-op --timeout=90s
  kubectl -n "$app_ns" wait --for=delete deploy/core-op --timeout=60s || true
  echo "PASS: MO recovered to Ready and CompareDeployment preserved selector, template label and injected sidecar"

  # 6. MiddlewareAction CMD + HTTP success & non-2xx failure verification.
  kubectl apply -f - <<EOF
apiVersion: middleware.cn/v1
kind: MiddlewareActionBaseline
metadata:
  name: core-action-pass
  labels:
    middleware.cn/packagename: core-pkg
spec:
  baselineType: NormalAction
  actionType: verify
  steps:
  - name: cmd-ok
    output:
      expose: true
      type: string
    cmd:
      command: ["echo core-action-ok"]
  - name: http-ok
    http:
      method: GET
      url: "http://127.0.0.1:8080/healthz"
---
apiVersion: middleware.cn/v1
kind: MiddlewareAction
metadata:
  name: core-action-pass
  namespace: $app_ns
  labels:
    middleware.cn/packagename: core-pkg
spec:
  baseline: core-action-pass
  middlewareName: core-redis
---
apiVersion: middleware.cn/v1
kind: MiddlewareActionBaseline
metadata:
  name: core-action-fail
  labels:
    middleware.cn/packagename: core-pkg
spec:
  baselineType: NormalAction
  actionType: verify-fail
  steps:
  - name: http-404
    http:
      method: GET
      url: "http://127.0.0.1:8080/nonexistent-action-check"
---
apiVersion: middleware.cn/v1
kind: MiddlewareAction
metadata:
  name: core-action-fail
  namespace: $app_ns
  labels:
    middleware.cn/packagename: core-pkg
spec:
  baseline: core-action-fail
  middlewareName: core-redis
EOF
  await_obj middlewareaction core-action-pass '.status.state == "Available" and .status.observedGeneration == .metadata.generation and ([.status.conditions[] | select(.type == "STEP-cmd-ok" or .type == "STEP-http-ok") | .status] | sort == ["True","True"])'
  await_obj middlewareaction core-action-fail '.status.state == "Unavailable" and .status.observedGeneration == .metadata.generation and (.status.conditions[] | select(.type == "STEP-http-404") | .status == "False")'
  echo "PASS: MiddlewareAction CMD + HTTP 200 succeeded and HTTP 404 failed cleanly"

  # 7. Phase 3C CRD OpenAPI v3 admission rejections against live API server.
  local crd_err
  crd_err=$(kubectl create --dry-run=server -f - <<EOF 2>&1 || true
apiVersion: middleware.cn/v1
kind: MiddlewareAction
metadata:
  name: invalid-ma
  namespace: $app_ns
spec:
  baseline: ""
  middlewareName: core-redis
EOF
)
  [[ "$crd_err" == *"spec.baseline"* && "$crd_err" == *"at least 1 chars long"* ]]
  crd_err=$(kubectl create --dry-run=server -f - <<'EOF' 2>&1 || true
apiVersion: middleware.cn/v1
kind: MiddlewareActionBaseline
metadata:
  name: invalid-mab
spec:
  baselineType: BadType
  actionType: verify
EOF
)
  [[ "$crd_err" == *"spec.baselineType"* && "$crd_err" == *"Unsupported value"* ]]
  crd_err=$(kubectl create --dry-run=server -f - <<EOF 2>&1 || true
apiVersion: middleware.cn/v1
kind: MiddlewareOperator
metadata:
  name: invalid-mo
  namespace: $app_ns
spec:
  baseline: core-op-baseline
  permissionScope: Global
EOF
)
  [[ "$crd_err" == *"spec.permissionScope"* && "$crd_err" == *"Unsupported value"* ]]
  echo "PASS: Phase 3C OpenAPI v3 CRD admission guards rejected invalid specs"

  # 8. Delete MID cleans managed resources while preserving orphan ConfigMap and PVC.
  kubectl -n "$app_ns" delete mid core-redis --timeout=120s
  if kubectl -n "$app_ns" get deploy core-redis >/dev/null 2>&1; then
    kubectl -n "$app_ns" wait --for=delete deploy/core-redis --timeout=60s
  fi
  kubectl -n "$app_ns" get cm core-orphan >/dev/null
  [[ $(kubectl -n "$app_ns" get pvc core-redis-data -o jsonpath='{.metadata.uid}') == "$pvc_uid" ]]
  [[ $(kubectl -n "$app_ns" get ns "$app_ns" >/dev/null 2>&1; echo $?) == 0 ]]
  echo "PASS: deleted MID cleaned Deployment and retained orphan ConfigMap and PVC"
}

with_test_kind run_core_e2e
