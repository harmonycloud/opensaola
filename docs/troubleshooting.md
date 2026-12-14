**English** | [中文](troubleshooting_zh.md)

# Troubleshooting Guide

Use this guide with the controller and CRDs from this branch. Check the cluster, controller image and installation first. The commands use `kubectl` and `jq`. Replace each angle-bracketed placeholder, including the brackets, before running a command. If Helm uses `nameOverride`, identify the Deployment from the release.

```bash
kubectl config current-context
kubectl get deploy -A -l app.kubernetes.io/name=opensaola
CTRL_NS=<operator-namespace>
CTRL=<controller-deployment>
kubectl get deploy "$CTRL" -n "$CTRL_NS" -o json |
  jq -r '.spec.template.spec.containers[] | [.name,.image] | @tsv'
SEL=$(kubectl get deploy "$CTRL" -n "$CTRL_NS" -o json |
  jq -er '.spec.selector.matchLabels | to_entries | map(.key+"="+.value) | join(",")')
CM=$(kubectl get deploy "$CTRL" -n "$CTRL_NS" -o json |
  jq -er '.spec.template.spec.volumes[] | select(.name=="opensaola-config") | .configMap.name')
kubectl get cm "$CM" -n "$CTRL_NS" -o json | jq -r '.data["config.yaml"]'
```

Use the mounted `data_namespace` for `<data-namespace>` below. When Helm's `config.dataNamespace` is empty, it defaults to the release namespace. The middleware Operator and instance can be in other namespaces.

## Table of Contents

- [Resource States](#resource-states)
- [Common Issues](#common-issues)
  - [Middleware stuck in "Unavailable" state](#middleware-stuck-in-unavailable-state)
  - ["no matching MiddlewareOperator found"](#no-matching-middlewareoperator-found)
  - ["package not ready" / "package install failed"](#package-not-ready--package-install-failed)
  - [Troubleshoot MID and MO upgrades](#troubleshoot-mid-and-mo-upgrades)
  - [Finalizer preventing deletion](#finalizer-preventing-deletion)
  - [Pod stuck in CrashLoopBackOff](#pod-stuck-in-crashloopbackoff)
  - [CustomResource automatically recreated after deletion](#customresource-automatically-recreated-after-deletion)
  - [Field updates did not take effect](#field-updates-did-not-take-effect)
  - [Reconciliation suspension and recovery failures](#reconciliation-suspension-and-recovery-failures)
  - [MiddlewareAction not executing](#middlewareaction-not-executing)
- [Debugging Commands](#debugging-commands)
- [Checking Conditions](#checking-conditions)
- [Log Configuration](#log-configuration)
- [Escalate an unresolved incident](#escalate-an-unresolved-incident)
- [Further Reading](#further-reading)

---

## Resource States

Read the controller's publication result and the workload's runtime status separately.

| Observation | Interpretation |
| --- | --- |
| MID/MO `status.state` | For `Unavailable`, read failed conditions for the current generation and `status.reason`. A reconcile error can also set the reason. `Updating` indicates an upgrade in progress. For `Available`, check the workload next. |
| MID `status.customResources` | `phase`, `reason` and `replicas` are projected from the primary resource. For a discrepancy, compare its live status with the selected OperatorBaseline GVK's `statusRules` and controller logs. |
| MO `READY / AVAIL / RUNTIME` | The primary Deployment published from the baseline's `spec.deployment` supplies the summary. Configuration Deployments have their own entries in `status.operators`. Use `-o wide` for RUNTIME. |
| Standalone Action | An Action with execution steps records `Updating` before execution. `Available` and `Unavailable` are terminal. Check step receipts and the target system for the business outcome. |

```bash
kubectl get mid <name> -n <namespace> -o json | jq '
  .metadata.generation as $g | {
    generation:$g,observed:.status.observedGeneration,state:.status.state,reason:.status.reason,
    phase:.status.customResources.phase,runtimeReason:.status.customResources.reason,
    replicas:.status.customResources.replicas,
    failures:[.status.conditions[]? | select(.status=="False" and .observedGeneration==$g)
      | {type,reason,message}]}'
kubectl get mo <operator-name> -n <operator-namespace-of-instance> -o wide
kubectl get mo <operator-name> -n <operator-namespace-of-instance> -o json | jq '.status.operators'
```

A lagging `status.observedGeneration` means the controller has not confirmed processing the new spec. After a repair, verify the current status, primary workload readiness and the original application request.

---

## Common Issues

### Middleware stuck in "Unavailable" state

Read the current failure's `type`, `reason` and `message` with the command above, then follow the failing step.

- `TemplateParseWithBaseline` — Check `middleware.cn/packagename`, the baseline in that package and the reported `spec.necessary` path. A live baseline of the same name can belong to a different package version. Required parameters depend on the selected baseline.
- `BuildExtraResource` — Inspect the failing Configuration, its target and the field or permission error returned by the API.
- `ApplyCluster` — Check the actual GVK, CRD schema, admission result and target ownership. For write or removal failures, see “Field updates did not take effect” below.
- For a failed pre-action, look up the action baseline and step in events and logs. If the diagnostic includes `fieldPath`, `expected`, `actual` or `next`, compare these with the submitted input and observed result.

```bash
kubectl describe mid <name> -n <namespace>
MID_UID=$(kubectl get mid <name> -n <namespace> -o jsonpath='{.metadata.uid}')
kubectl get events -n <namespace> --field-selector "involvedObject.uid=$MID_UID" --sort-by=.lastTimestamp
kubectl logs -n "$CTRL_NS" -l "$SEL" -c manager --since=30m --tail=200 --prefix=true
```

---

### "no matching MiddlewareOperator found"

If a business CR exists but no operator reconciles it, or the diagnostic says `get operatorBaseline error` or `gvkName … not exist`, check the selected baseline and GVK. The controller intentionally skips an MO annotated `middleware.cn/nooperator=true`. A baseline deploying a native resource directly uses `spec.gvk`.

```bash
kubectl get mid <name> -n <namespace> -o json |
  jq '{package:.metadata.labels["middleware.cn/packagename"],baseline:.spec.baseline,operator:.spec.operatorBaseline}'
kubectl get mo -A -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,BASELINE:.spec.baseline,READY:.status.ready'
kubectl get mob <operator-baseline-name> -o json | jq '.spec.gvks[] | {name,group,version,kind}'
```

Match `operatorBaseline.name` on the MID or its MiddlewareBaseline to the MO's `spec.baseline`, and `gvkName` to the MOB's `spec.gvks[].name`. Check the package version, primary Deployment readiness and the middleware Operator's watched namespaces and permissions.

---

### "package not ready" / "package install failed"

Package installation starts from the archive Secret in the data namespace. New packages use lowercase `middleware.cn/project=opensaola`. The controller also recognizes the legacy value `zeus-operator`. Check the actual package name and data namespace before interpreting installation status.

```bash
kubectl get secret -n <data-namespace> -l 'middleware.cn/project in (opensaola,zeus-operator)' \
  -L middleware.cn/component,middleware.cn/packageversion,middleware.cn/enabled
kubectl get mp -L middleware.cn/component,middleware.cn/packageversion
kubectl get secret <package-name> -n <data-namespace> -o json | jq '{
  project:.metadata.labels["middleware.cn/project"],enabled:.metadata.labels["middleware.cn/enabled"],
  install:.metadata.annotations["middleware.cn/install"],error:.metadata.annotations["middleware.cn/installError"],
  digest:.metadata.annotations["middleware.cn/installDigest"],uninstallError:.metadata.annotations["middleware.cn/uninstallError"]}'
kubectl get mb,mob,mcf,mab -l middleware.cn/packagename=<package-name>
```

- If the selector finds nothing, look up the Secret by its known name and inspect its labels. `install` requests installation and can disappear after processing. `enabled=true` identifies an enabled package.
- Read `installError` for archive or publication errors and `installDigest` to identify the content. Fix the package and submit the corrected archive through the normal install path. Resubmitting identical corrupted content cannot resolve a terminal error.
- After an interrupted version switch or failed uninstall, compare enabled labels for the component, `uninstallError` and the `middleware.cn/packagename` on live definitions. The controller uses its switch record for recovery and checks ownership during uninstall. Resolve the logged error and preserve definitions owned by other versions.

---

### Troubleshoot MID and MO upgrades

These commands read status only. Set `ns` and `name` for your instance. Use `kind=mo` and the Operator instance name to check an MO.

```bash
kind=mid
ns=my-ns
name=my-redis
kubectl get "$kind" "$name" -n "$ns" -o json | jq '{
  uid: .metadata.uid, state: .status.state,
  generation: .metadata.generation, observed: .status.observedGeneration,
  component: .metadata.labels["middleware.cn/component"],
  version: .metadata.labels["middleware.cn/packageversion"], baseline: .spec.baseline,
  requested: .metadata.annotations["middleware.cn/update"],
  requestedBaseline: .metadata.annotations["middleware.cn/baseline"],
  publishing: (.metadata.annotations["middleware.cn/pending-upgrade"] != null),
  updating: [.status.conditions[]? | select(.type == "Updating")]}'
```

| Observation | Next step |
|---|---|
| `requested` still has a value | The request is outstanding. For `PackageNotReady`, check for exactly one matching component and version, an enabled target Secret and the requested baseline. MO has its own 50-second window for target package unavailability. |
| Request cleared, `publishing=false`, old version still `Available` | If `UpdatingFailed` refers to your target, the upgrade failed. Read `middleware.cn/installError` on the target package Secret. Correct the installation problem and confirm activation before resubmitting. |
| `publishing=true` and the version changed | Publication is pending. A current-generation `Updating=False` reports a failed attempt. Inspect `message` and the failing step's condition. Fix the cause and let the controller resume. Keep the `pending-upgrade` annotation intact. |
| `UpdatingSuccess` but the application is unavailable | Match the result to your target. Check the MO's `ready`, `runtime` and primary Deployment, or the MID's `customResources.phase`, pods, ready endpoints and application reads. |

Parameter edits can leave an earlier result visible. Older controllers may omit the condition. Clearing annotations cannot undo writes. See [Upgrade results](upgrade-guide.md#upgrade-results).

---

### Finalizer preventing deletion

When a MID or MO has a `deletionTimestamp`, the controller cleans up its dependents before removing its finalizer. The example uses a MID. For an MO, substitute `mo` and its actual name and namespace.

```bash
kubectl get mid <name> -n <namespace> -o json | jq '{
  deleting:.metadata.deletionTimestamp,uid:.metadata.uid,finalizers:.metadata.finalizers,
  pending:.status.pendingConfigurationWrite,
  inventory:[.status.renderedConfigurationResources[]? |
    {configurationName,group,version,kind,namespace,name,resourceUID,disablePolicy}]}'
kubectl logs -n "$CTRL_NS" -l "$SEL" -c manager --since=30m --prefix=true --tail=-1 |
  grep -Ei 'finalizer|cleanup|delete'
```

1. Confirm the controller is ready. Inspect the live objects by inventory GVK, namespace, name and UID, and check the primary CR. For an MO also check its primary Deployment and RBAC. Volumes, ConfigMaps, cluster-scoped objects and custom resources can be absent from `kubectl get all`.
2. `pendingConfigurationWrite` records an in-flight publication. Verify that the MID/MO CRDs were upgraded too. Deletion prefers recorded identities. If a dynamic template has no usable record and its identity cannot be resolved, a complete render yielding zero objects allows cleanup to skip it. If rendering fails or yields an object whose identity is still uncertain, resolve the reported error and let the finalizer retry.
3. The inventory's `disablePolicy` governs a Configuration that stops rendering. For deletion of its MID/MO, inspect `middleware.cn/configurationDeletePolicy` and live owner references. Verify UID, ownership and data for resources expected to survive.
4. Restore the controller, permissions or cleanup inputs first. If manual release is necessary after accounting for dependents, remove only the applicable entry (`middleware.cn/middleware-cleanup` for MID or `middleware.cn/middlewareoperator-cleanup` for MO). Preserve every other controller's finalizer.

---

### Pod stuck in CrashLoopBackOff

Identify the affected Pod first: OpenSaola, a middleware Operator, or the application. Use that Pod's namespace and the specific container name for restart evidence.

```bash
kubectl describe pod <pod> -n <pod-namespace>
kubectl get pod <pod> -n <pod-namespace> -o json |
  jq '[.status.initContainerStatuses[]?,.status.containerStatuses[]? | {name,restartCount,state,lastState}]'
kubectl logs <pod> -n <pod-namespace> -c <container> --previous --tail=100
```

For `OOMKilled`, compare the container's memory limit with observed usage. Inspect Pod events for image pulls or failing probes. For a pending Pod, check scheduling and PVC binding. For an unregistered GVK, verify the matching CRD's `Established` condition and the CRD installation result from the relevant chart or package.

---

### CustomResource automatically recreated after deletion

A primary-CR deletion event requests recovery while the MID is actively managed. A read-only existence check every five minutes provides a fallback. When the primary exists, the controller checks ownership. If it is missing, recovery uses current desired state and valid overrides without republishing Configurations or executing side-effecting pre-actions.

- If the primary stays missing, inspect the MID's UID, deletion/pause state and `ApplyCluster`. `PrimaryResourceCheckFailed` identifies a read, ownership or safe-render failure (for example a CMD/HTTP pre-action). `PrimaryResourceRebuildFailed` identifies a create, history-write or watch-recovery failure. Recovery can retry at the same generation after the cause is fixed.
- For a stateful service, check retained volumes and data. Recreating the API object cannot restore deleted data. One-shot immutable targets such as Jobs do not use this recovery path.
- For direct maintenance of the primary CR, follow the [pause and recovery procedure](#reconciliation-suspension-and-recovery-failures) on its MID first. For permanent decommissioning, check the owning MID and its data-retention policy.

---

### Field updates did not take effect

Start with the failed `ApplyCluster` or `BuildExtraResource` message, events and the actual target. Compare the rendered declaration, target UID and live value at the reported path.

| Signal | Next check |
| --- | --- |
| `causeCategory=Conflict` with `resource intent deletion blocked` | A previously declared field was changed or protected by another writer. Removal blocks the entire write to this target. Identify who owns the field and reconcile the external change or desired configuration. |
| `causeCategory=Validation` with a declaration or deletion not fulfilled | Inspect the CRD schema, admission mutations and the field reported in the dry-run or committed response. Correct the declaration and verify again. |
| `ResourceIntentPreserved` event | Inspect the external field and its live value. This event can accompany a successful write. |

The controller keeps intent history in the owner's namespace. Preserve it for recovery. Verify this target first, then check other objects and the application rollout. [Field intent and recovery (Chinese)](resource-intent_zh.md)

---

### Reconciliation suspension and recovery failures

**Symptoms**: A direct MID primary-CR change is needed during a pause, or the MID stays paused / shows `ReconcileAdoption=False` after a recovery policy is requested.

**Check**:

```bash
kubectl get mid <mid-name> -n <namespace> -o json | jq '{
  pause: .status.reconcilePause,
  conditions: [.status.conditions[]? | select(.type == "ReconcilePaused" or .type == "ReconcileAdoption")]
}'
```

**Resolution**:

- Before modifying the primary CR, confirm `ReconcilePaused=True`, `.status.reconcilePause.snapshotSecret` pointing to a valid Secret in the same namespace, and `ReconcileAdoption` absent or not `False`. The Secret stores the actual primary-CR `spec` at pause start and pre-pause overrides; status holds only the reference, identity, hashes, and related metadata.
- `merge` compares actual specs at pause start and before resume, applying only that interval's additions, modifications, and deletions to current desired state. Changed paths use current CR values even if the MID also changed those paths; unrelated MID desired values remain. Unchanged defaults and pre-existing drift are not adopted.
- For `ReconcileSnapshotFailed`, `ReconcileAdoptionFailed`, or another `ReconcileAdoption=False`, keep the pause active. Follow `message` to fix a missing primary CR, target identity, Secret read/write or validation, schema, desired-state rendering, or Kubernetes size-limit issue before retrying. Missing or invalid Secrets never trigger a new snapshot during resume; see the runbook for legacy `desiredSpec` sessions.
- Pause capture reads the actual CR directly without replaying PreActions. PreActions are replayed on an in-memory copy only when `merge` renders current desired state, and every step must have non-empty CUE. Steps requiring CMD, HTTP, or other non-CUE operations are unsupported by `merge`. Make the action pure CUE, make its result explicit desired state, or use `apply` only when intentionally overwriting changes made during the pause.
- Use `resume-policy=apply` only after explicitly accepting that the paused primary-CR `spec` changes will be overwritten; never remove `suspend-reconcile` directly.
- An MO does not adopt primary-CR changes: update its desired configuration, then remove `suspend-reconcile` to resume ordinary reconciliation. Handle each related MID separately.

See the [Reconciliation Suspension and Recovery Runbook](reconcile-suspension.md) for full commands and boundaries.

---

### MiddlewareAction not executing

```bash
kubectl get ma <name> -n <namespace> -o json | jq '{
  middleware:.spec.middlewareName,baseline:.spec.baseline,package:.metadata.labels["middleware.cn/packagename"],
  state:.status.state,reason:.status.reason,steps:[.status.conditions[]? | {type,status,reason,message}]}'
kubectl get mab <baseline-name> -o json |
  jq '{package:.metadata.labels["middleware.cn/packagename"],type:.spec.baselineType,steps:[.spec.steps[]?.name]}'
```

- **Empty state and a baseline read error** — If the package Secret is temporarily unreadable, the controller returns an error and retries. Check the Action's package label, data namespace and read permissions. A live MAB must belong to the selected package. If there is no matching live definition, the controller can look inside that package.
- **`Unavailable` and `Checked=False`** — If the message says the named action is absent from the specified package, this Action is terminal. Correct the package or baseline and create a new Action if needed. `PreAction` runs in MID/MO reconciliation. An explicitly empty step list is a valid no-op.
- **`Updating` on an Action with steps** — The controller records execution in progress before the first step. If recovery reports `ExecutionOutcomeUnknown`, verify the outcome on the target system. The controller will not replay the Action. Use a new name only if another execution is needed and retain the existing receipt.
- **HTTP step failure** — Read the `STEP-<step-name>` message for the final response code. Only 2xx succeeds. Other responses stop subsequent steps. Verify the requested effect on the target after a successful Action.

---

## Debugging Commands

### Quick reference by CRD

| Resource | Short name | Scope | List all | Describe | Check state |
|----------|-----------|-------|----------|----------|-------------|
| Middleware | `mid` | Namespaced | `kubectl get mid -A` | `kubectl describe mid <name> -n <ns>` | `kubectl get mid <name> -n <ns> -o jsonpath='{.status.state}'` |
| MiddlewareBaseline | `mb` | Cluster | `kubectl get mb` | `kubectl describe mb <name>` | `kubectl get mb <name> -o jsonpath='{.status.state}'` |
| MiddlewareOperator | `mo` | Namespaced | `kubectl get mo -A` | `kubectl describe mo <name> -n <ns>` | `kubectl get mo <name> -n <ns> -o jsonpath='{.status.state}'` |
| MiddlewareOperatorBaseline | `mob` | Cluster | `kubectl get mob` | `kubectl describe mob <name>` | `kubectl get mob <name> -o jsonpath='{.status.state}'` |
| MiddlewarePackage | `mp` | Cluster | `kubectl get mp` | `kubectl describe mp <name>` | `kubectl get mp <name> -o jsonpath='{.status.state}'` |
| MiddlewareAction | `ma` | Namespaced | `kubectl get ma -A` | `kubectl describe ma <name> -n <ns>` | `kubectl get ma <name> -n <ns> -o jsonpath='{.status.state}'` |
| MiddlewareActionBaseline | `mab` | Cluster | `kubectl get mab` | `kubectl describe mab <name>` | `kubectl get mab <name> -o jsonpath='{.status.state}'` |
| MiddlewareConfiguration | `mcf` | Cluster | `kubectl get mcf` | `kubectl describe mcf <name>` | `kubectl get mcf <name> -o jsonpath='{.status.state}'` |

### Operator logs

Use the selector read from the controller Deployment above to collect manager logs across its replicas. Record the incident time and timezone, instance UID, generation, condition message and application check. Redact credentials and application data before sharing.

```bash
kubectl logs -n "$CTRL_NS" -l "$SEL" -c manager --since=30m --prefix=true --tail=-1
kubectl logs -n "$CTRL_NS" -l "$SEL" -c manager -f --prefix=true
```

### Package-related checks

For the data namespace, enabled state and install errors, see [package troubleshooting](#package-not-ready--package-install-failed). List live definitions for the instance's package with:

```bash
kubectl get mb,mob,mab,mcf -l middleware.cn/packagename=<package-name>
```

---

## Checking Conditions

Conditions provide the most detailed diagnostic information for any OpenSaola resource. Each condition represents a step in the reconcile flow.

### Reading conditions

```bash
kubectl get mid <name> -n <namespace> -o json | jq '.status.conditions // []'
kubectl get mid <name> -n <namespace> -o json | jq '
  .metadata.generation as $g | .status.conditions[]? | select(.observedGeneration==$g and .status=="False")'
kubectl get mid <name> -n <namespace> -o json | jq '.status.conditions[]? | select(.type=="Checked")'
```

### Condition types and what they mean

| Condition | Use |
| --- | --- |
| `Checked` | Initial check on the resource or its baseline. Rendering and publication have separate steps. |
| `TemplateParseWithBaseline` / `BuildExtraResource` | Diagnose baseline merge/rendering and publication of Configuration objects, respectively. |
| `ApplyRBAC` / `ApplyOperator` | Application of MO permissions and primary Deployment. |
| `ApplyCluster` | Publication, update or recovery of the MID primary resource. |
| `STEP-<step-name>` / `ExecuteAction` | Standalone Action step receipts. Check the `ExecuteAction` reason when the execution outcome is uncertain. |
| `Updating` | Latest package upgrade progress or outcome for MID or MO. Use the version, request and publication markers to distinguish a rejection from a retry. |
| `ReconcilePaused` / `ReconcileAdoption` | Suspension of writes and the outcome of adopting MID primary-CR changes. Verify the snapshot Secret for a MID. |

### Condition status values

Interpret `True`, `False` and `Unknown` with the condition type, reason and message. For example, `ReconcilePaused=True` indicates a pause, `Updating=Unknown / PackageNotReady` indicates a package wait, and `ExecuteAction=Unknown / ExecutionOutcomeUnknown` calls for verification on the target.

---

## Log Configuration

OpenSaola's logging can be configured via Helm values or by editing the operator's ConfigMap.

### Helm values

```yaml
config:
  # Log level: 0=debug, 1=info, 2=warn, 3=error
  logLevel: 0
  # Log format: "console" (human-readable) or "json" (structured)
  logFormat: "console"
  # Log file path (defaults to logs/opensaola.log; empty string disables file logging)
  logFilePath: "logs/opensaola.log"
```

### Changing log level at runtime

For Helm-managed installations, change `config.logLevel` in the release values. For a temporary adjustment, use the ConfigMap name read from the Deployment's `opensaola-config` volume above. Set `log.level` inside `config.yaml` to `0` and roll the Deployment. Restore the original level after collection and verify that rollout too.

```bash
kubectl get configmap "$CM" -n "$CTRL_NS" -o json | jq -r '.data["config.yaml"]'
kubectl edit configmap "$CM" -n "$CTRL_NS"
kubectl rollout restart deployment/"$CTRL" -n "$CTRL_NS"
kubectl rollout status deployment/"$CTRL" -n "$CTRL_NS"
```

### Recommended log levels for troubleshooting

- **Level 0 (debug)**: Enable temporarily to see additional resource events and debug output during reconciliation.
- **Level 1 (info)**: Default level. Shows reconcile events, state transitions, and key operations.
- **Level 2 (warn)**: Shows only warnings and errors. Use in production when the system is stable.
- **Level 3 (error)**: Shows only errors. Use when you want to filter out noise and focus on failures.

---

## Escalate an unresolved incident

If the earlier checks do not restore service, capture evidence **before** another restart, deletion, Action retry or package switch. If service has recovered, record when and what changed. Use one incident window and one affected instance per case. For a wider outage, give the affected count and, if possible, a comparable healthy instance on the same version. During an outage, open the ticket with the impact, first failure time, object identity and one timestamped error. Attach the rest to the same ticket as it becomes available.

### Incident summary and minimum evidence

Copy this template into the ticket and the case directory's `share/incident.md`. Replace the brackets with observations.

```text
Impact and contact: [environment alias, affected instance count, effect on reads/writes or access, ongoing, workaround, contact]
Timeline with timezone: [last known good → first and latest failure → recovery; collection time and frequency]
Versions: [Kubernetes server, OpenSaola controller image tag and running imageID, install method and release,
           CLI version if used, middleware component, package and application versions]
Objects: [MID, MO, package Secret, primary CR, and Action if involved; namespace, name and UID for each]
Trigger and exact error: [entry point, minimum steps, non-sensitive inputs, expected/actual result, original error/status code]
Application check: [time, source, operation and result, e.g. a timed-out read; check after recovery]
Changes and attempts: [recent changes, guide steps tried and results, time of each retry or restart]
Attachments and gaps: [object status/events, each controller replica’s logs, scenario evidence; keep reasons, field paths
                       and correlation IDs; list unavailable evidence, why, and whether it can be recovered]
```

### Read-only collection

Start a fresh Bash session with `kubectl` and `jq` and run the next three blocks in order. They create a private local case directory. Confirm the cluster with `kubectl config current-context` first. Set `CTRL_NS/CTRL` to the OpenSaola Deployment namespace/name, `NS/MID` to the affected instance, `MO_NS/MO` to its middleware Operator, and `DATA_NS` to the actual `data_namespace`. An empty optional name skips that object; for a package-install incident with no instance, clear `MID`. An empty `PKG` uses the MID's package label when available. For a package-only case, set `PKG` to the package Secret name directly.

Set `START` to an RFC 3339 timestamp about 15 minutes before the first failure (for example `2026-12-02T09:45:00+08:00`; substitute the actual time). An empty value collects the last hour. kubectl reads available logs from the start to collection time; give the incident end separately. Use a fresh directory for a second snapshot after recovery.

```bash
CTRL_NS=middleware-operator
CTRL=opensaola
NS=example-namespace
MID=example-instance
MO_NS="$NS"
MO=''
DATA_NS="$CTRL_NS"
PKG=''
START=''

umask 077
set -o pipefail
CTX=$(kubectl config current-context) || exit 1
CASE=$(mktemp -d "./opensaola-support.XXXXXXXX") || exit 1
RAW="$CASE/raw"
mkdir "$RAW" "$CASE/share" || exit 1
k() { kubectl --context "$CTX" --request-timeout=30s "$@"; }
if [[ -n "$START" ]]; then window=(--since-time="$START"); else window=(--since=1h); fi
printf 'collectedUTC=%s\ncontext=%s\nlogWindow=%s\n' \
  "$(date -u +%FT%TZ)" "$CTX" "${window[0]}" > "$RAW/session.txt"
printf 'Evidence directory: %s\n' "$CASE"

save() {
  local file=$1 rc=0
  shift
  printf '\n[%s]\n' "$file" >> "$RAW/errors.txt"
  "$@" > "$RAW/$file" 2>> "$RAW/errors.txt" || rc=$?
  printf '%s\t%s\n' "$file" "$rc" >> "$RAW/collection.tsv"
}
```

The helpers write selected fields to `raw/`. The four arguments to `obj` are a local file label, Kubernetes resource type, object name and namespace; pass `''` for a cluster-scoped object. Use distinct labels for different objects. `podlogs` collects timestamped logs for the selected container and its previous run when its restart count is positive.

```bash
project_object() {
  k get "$@" -o json | jq '
    def fields($re): (. // {}) | with_entries(select(.key | test($re)));
    {apiVersion,kind,metadata:(.metadata | {name,namespace,uid,resourceVersion,generation,
      creationTimestamp,deletionTimestamp,ownerReferences,finalizers,
      labels:(.labels|fields("^middleware\\.cn/(project|app|component|packagename|packageversion|enabled|configurations)$")),
      annotations:(.annotations|fields("^middleware\\.cn/(install|uninstall|installError|installDigest|uninstallError|update|baseline|suspend-reconcile|resume-policy|configurationDeletePolicy|configurationDisablePolicy|resource-intent)$"))})}
    + (if .apiVersion=="middleware.cn/v1" then {
          refs:(.spec|fields("^(baseline|operatorBaseline|middlewareName|version|permissionScope)$")),
          status:(.status|fields("^(observedGeneration|state|reason|conditions|ready|runtime|operatorAvailable|operators|renderedConfigurationResources|pendingConfigurationWrite)$")),
          primary:(.status.customResources|fields("^(phase|reason|replicas)$")),
          pause:(.status.reconcilePause|fields("^(snapshotSecret|gvk|namespace|name|resourceUID|generation|hash|capturedAt)$"))}
         + (if .kind=="MiddlewareOperatorBaseline" then {gvks:[.spec.gvks[]? | {name,group,version,kind}]}
            elif .kind=="MiddlewareActionBaseline" then {steps:[.spec.steps[]? | {name,type,
              handler:(if (.cue // "")!="" then "CUE" elif (.cmd.command|length)>0 then "CMD"
                elif (.http.url // "")!="" then "HTTP" else null end),method:.http.method}]}
            else {} end)
       elif .kind=="Pod" then {node:.spec.nodeName,serviceAccount:.spec.serviceAccountName,
          images:[.spec.initContainers[]?,.spec.containers[]? | {name,image}],
          phase:.status.phase,conditions:.status.conditions,
          containers:[.status.initContainerStatuses[]?,.status.containerStatuses[]? |
            {name,image,imageID,ready,restartCount,state,lastState}]}
       elif (.kind=="Deployment" or .kind=="StatefulSet" or .kind=="DaemonSet") then {
          selector:.spec.selector.matchLabels,expressions:.spec.selector.matchExpressions,
          desired:.spec.replicas,serviceAccount:.spec.template.spec.serviceAccountName,
          images:[.spec.template.spec.initContainers[]?,.spec.template.spec.containers[]? | {name,image}],
          status:(.status|fields("^(observedGeneration|replicas|updatedReplicas|readyReplicas|availableReplicas|desiredNumberScheduled|numberReady|conditions)$"))}
       elif .kind=="Service" then {type:.spec.type,selector:.spec.selector,
          ports:[.spec.ports[]? | {name,protocol,port,targetPort}]}
       elif .kind=="PersistentVolumeClaim" then {storageClass:.spec.storageClassName,volume:.spec.volumeName,
          requested:.spec.resources.requests.storage,phase:.status.phase,conditions:.status.conditions}
       elif .kind=="Secret" then {type,immutable}
       else {status:(.status|fields("^(phase|state|reason|conditions|replicas|readyReplicas)$"))} end)'
}

events_for_uid() {
  k get events -n "$1" --field-selector "involvedObject.uid=$2" -o json | jq '
    [.items[]? | {object:(.involvedObject|{kind,namespace,name,uid}),type,reason,message,
      reporter:(.reportingComponent // .source.component),firstTimestamp,eventTime,lastTimestamp,
      lastObservedTime:.series.lastObservedTime,count:(.series.count // .count)}]'
}

obj() {
  local key=$1 kind=$2 name=$3 ns=$4 uid
  local scope=()
  [[ -n "$name" ]] || return 0
  [[ -z "$ns" ]] || scope=(-n "$ns")
  save "$key.json" project_object "$kind" "$name" "${scope[@]}"
  if [[ -n "$ns" ]] && uid=$(jq -er '.metadata.uid // empty | select(length>0)' "$RAW/$key.json"); then
    save "$key.events.json" events_for_uid "$ns" "$uid"
  fi
}

podlogs() {
  local ns=$1 pod=$2 container=$3 key
  key="$ns.$pod"
  obj "$key" pod "$pod" "$ns"
  save "$key.$container.log" k logs -n "$ns" "$pod" -c "$container" --timestamps "${window[@]}"
  if jq -e --arg c "$container" '.containers[]? | select(.name==$c and .restartCount>0)' \
      "$RAW/$key.json" >/dev/null; then
    save "$key.$container.previous.log" k logs -n "$ns" "$pod" -c "$container" \
      --previous --timestamps "${window[@]}"
  fi
}
```

Collect the control plane, instance and package. Namespaced objects have events captured by UID with original timestamps. For a chart Deployment with a label selector, the commands fetch each matching manager Pod's logs. For a custom selector with expressions, use `podlogs` on the known manager Pod names.

```bash
save kubernetes.json k version -o json
obj controller deploy "$CTRL" "$CTRL_NS"
obj mid mid "$MID" "$NS"
obj mo mo "$MO" "$MO_NS"
if [[ -z "$PKG" && -s "$RAW/mid.json" ]]; then
  PKG=$(jq -r '.metadata.labels["middleware.cn/packagename"] // empty' "$RAW/mid.json")
fi
obj package mp "$PKG" ''
obj package-secret secret "$PKG" "$DATA_NS"

if selector=$(jq -er 'select((.expressions|length)==0) | (.selector // {}) | to_entries |
    map(.key+"="+.value) | join(",") |
    select(length>0)' "$RAW/controller.json"); then
  save controller-pods.txt k get pods -n "$CTRL_NS" -l "$selector" -o custom-columns=NAME:.metadata.name --no-headers
  if [[ ! -s "$RAW/controller-pods.txt" ]]; then
    printf 'No controller Pod names collected; check errors, namespace and selector.\n' >> "$RAW/errors.txt"
  fi
  while IFS= read -r pod; do
    [[ -z "$pod" ]] || podlogs "$CTRL_NS" "$pod" manager
  done < "$RAW/controller-pods.txt"
else
  printf 'Controller selector unavailable; collect known manager Pods by name.\n' >> "$RAW/errors.txt"
fi
```

Check `raw/collection.tsv` (filename and exit code), `raw/errors.txt`, `raw/controller-pods.txt` and the timestamps at both ends of the logs. An empty file, no retained events or a failed command does not establish that the incident had no errors. If the controller Pod list is empty, call `podlogs "$CTRL_NS" actual-pod-name manager` for a known Pod. For Forbidden, NotFound, rotated logs, replaced Pods or no terminal access, record the missing item, identity and exact error. An operator with existing read access can export the same scope. Retrieve logs for vanished Pods from centralized logging by **old Pod name/UID, container and incident window**. If only a console is available, export equivalent status, events and timestamped error context. Send partial evidence promptly; avoid repeating operations with side effects just to capture them.

### Add evidence for the affected scenario

Run the checks for the observed symptom and replace all angle-bracket placeholders. For field issues the helper below records the path, its presence and the value. Pass a JSON array such as `["spec","replicas"]`. Select only relevant, disclosable fields; provide types or masked examples for sensitive values.

```bash
endpoint_summary() {
  k get endpointslices.discovery.k8s.io -n "$1" -l "kubernetes.io/service-name=$2" -o json | jq '
    [.items[]? | {name:.metadata.name,ports:[.ports[]? | {name,port,protocol}],
      total:(.endpoints|length),ready:([.endpoints[]? | select(.conditions.ready==true)]|length),
      unknown:([.endpoints[]? | select(.conditions.ready==null)]|length)}]'
}

field_evidence() {
  local kind=$1 name=$2 ns=$3 path=$4
  local scope=()
  [[ -z "$ns" ]] || scope=(-n "$ns")
  k get "$kind" "$name" "${scope[@]}" -o json | jq --argjson p "$path" '{
    apiVersion,kind,name:.metadata.name,uid:.metadata.uid,resourceVersion:.metadata.resourceVersion,
    path:$p,present:any(paths; .==$p),value:getpath($p)}'
}
```

| Symptom | Additional evidence to collect in the same Bash session |
| --- | --- |
| OpenSaola controller unavailable | Include the captured controller Deployment and Pod status, events, restarts, requested/running images and current/previous manager logs. Give the actual release, mounted ConfigMap name and `data_namespace`. If no Pod was created, record Deployment and ReplicaSet events (`obj controller-rs rs <replicaset> "$CTRL_NS"` for the owned ReplicaSet, if present). If the API itself is unavailable, record the time, client-side error and any retained platform logs. |
| Package missing, install/upgrade/uninstall failure | Run `obj target-package mp <target-package> ''` and `obj target-secret secret <target-package> "$DATA_NS"` for the target and repeat with distinct labels for the source. Include component, full versions, enabled states, install/uninstall errors, digest and package labels of affected MB/MOB/MCF definitions. Supply the redacted operation and original archive SHA-256 if available; omit package Secret contents. |
| MID/MO failure, unapplied field, GVK or access error | Run `obj baseline mb <baseline> ''`, `obj operator-baseline mob <operator-baseline> ''` and `obj primary <plural.group> <primary-name> "$NS"`. Add the minimal redacted MID/MO declaration or before/after diff, relevant baseline/GVK entry and live field. For example, `save live-field.json field_evidence <plural.group> <primary-name> "$NS" '["spec","replicas"]'`. Save the desired value separately at its actual path. For schema/admission errors include the matching CRD version/schema excerpt and API rejection. For RBAC give the service account, verb, resource and scope. Include the exact `Conflict` / `Validation` field path, event and live value. |
| Workload unready or application unreachable | Run `obj mo-deploy deploy "$MO" "$MO_NS"` when the baseline creates a primary Deployment. Capture the affected application Deployment/StatefulSet as well. Use `podlogs <namespace> <pod> <container>` on relevant middleware Operator and application containers. Include the Pod owner chain, image/image ID, restarts and termination reason. For pending storage include `obj claim pvc <claim> "$NS"`, StorageClass and provisioning/scheduling events. For network issues run `obj service svc <service> "$NS"` and `save endpoints.json endpoint_summary "$NS" <service>`. Add one redacted probe's time, source and error. If MO readiness is disputed, include separate primary and auxiliary Deployment names/statuses. |
| Deletion, failed pause/resume or missing primary CR | Include owner UIDs, generations, finalizers, deletion time, policies, inventory and live target identities across the incident. Run `obj config mcf <configuration> ''`. For a recorded snapshot, `obj pause-secret secret <snapshot> "$NS"` captures ownership and immutability. Give pause/resume times, policy, condition and changed paths. For a missing primary include its old UID, last-seen time and PVC state. Include any `pendingConfigurationWrite` and failed `ApplyCluster` reason/message, noting when no record exists. |
| Action missing or unexpected result | Run `obj action ma <action> "$NS"` and `obj action-baseline mab <baseline> ''`. Include target MID, step names/types/conditions and timestamped outcome on the target system. For HTTP give the method, masked path and final response code. For `ExecutionOutcomeUnknown` state whether the target actually executed the action and what confirms it. |

### Redact, package and submit

1. Keep `raw/` on site. Check identities, UIDs, time coverage and failed captures. Place **reviewed, redacted copies** of the relevant files and the completed `incident.md` in `share/`. Preserve the context around the first failure, timestamps and correlation IDs. Use consistent aliases across files for the same object, host or tenant. Remove unrelated tenant entries. Include the reviewed collection manifest, error excerpts and log window so support can identify failed captures.
2. Review free text in logs, events and errors, command arguments and URL query strings. Remove passwords, tokens, cookies/Authorization headers, private keys, credential-bearing connection strings, real request/response bodies and business data. Omit kubeconfigs, Secret `data/stringData`, package archives, pause/intent Secret contents, complete Helm values, environments and database dumps. Include only relevant sanitized configuration differences and event excerpts.
3. Submit the archive produced below and its SHA-256 through the agreed support ticket or restricted file-transfer channel. Verify that the archive lists only the summary and reviewed attachments under `share/`. Put impact, first failure time and collection gaps in the ticket body so support can start immediately. The example uses GNU tar or bsdtar. If local tools or attachment limits prevent packaging, submit the reviewed files individually in the same ticket and list their names.

```bash
if [[ -s "$CASE/share/incident.md" ]]; then
  COPYFILE_DISABLE=1 tar --no-xattrs --no-acls --exclude='.*' -czf "$CASE.tgz" -C "$CASE" share &&
    tar -tzf "$CASE.tgz" &&
    { if command -v sha256sum >/dev/null; then sha256sum "$CASE.tgz"; else shasum -a 256 "$CASE.tgz"; fi; }
else
  printf 'Complete share/incident.md and review the selected files first.\n' >&2
fi
```

## Further Reading

- [Technical Documentation](opensaola-technical_en.md) -- Architecture, CRD field reference, reconcile flows, state machine details, labels/annotations conventions
- [Package Documentation](opensaola-packaging_en.md) -- Package format, baseline system, action system, configuration templates, Redis case study
- [Reconciliation Suspension and Recovery Runbook](reconcile-suspension.md) -- MID/MO pause, recovery, change adoption, failure handling, and verification commands
