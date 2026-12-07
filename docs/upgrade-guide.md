**English** | [中文](upgrade-guide_zh.md)

# Upgrade Guide

This guide covers upgrading the OpenSaola operator and middleware packages. For detailed architecture information, see the [Technical Documentation](opensaola-technical.md).

## Table of Contents

- [Pre-upgrade Checklist](#pre-upgrade-checklist)
- [Upgrading the OpenSaola Operator](#upgrading-the-opensaola-operator)
- [Upgrading Middleware Packages](#upgrading-middleware-packages)
- [Post-upgrade Verification](#post-upgrade-verification)
- [Rollback Procedure](#rollback-procedure)
- [CRD Compatibility Notes](#crd-compatibility-notes)
- [Troubleshooting Upgrades](#troubleshooting-upgrades)

---

## Pre-upgrade Checklist

Before upgrading, complete the following steps:

### 1. Back up all Custom Resources

```bash
# Back up all OpenSaola CRs
kubectl get mid -A -o yaml > middleware-backup.yaml
kubectl get mo -A -o yaml > middlewareoperator-backup.yaml
kubectl get mb -o yaml > middlewarebaseline-backup.yaml
kubectl get mob -o yaml > middlewareoperatorbaseline-backup.yaml
kubectl get ma -A -o yaml > middlewareaction-backup.yaml
kubectl get mab -o yaml > middlewareactionbaseline-backup.yaml
kubectl get mp -o yaml > middlewarepackage-backup.yaml
kubectl get mcf -o yaml > middlewareconfiguration-backup.yaml
```

Back up the active `status.reconcilePause.snapshotSecret` reference and its Secret in the MID namespace. Releases v1.4.0 through v1.5.2 keep lasting adoptions in `spec.reconcileOverrides` on the MID. A target controller with adoption-record migration needs its matching CRD and stores the lasting record in a separate Secret named by `status.reconcileOverridesSecret`. Include that reference and Secret in subsequent backups. An active pause from v1.4.0 can continue from its valid observed-spec snapshot. Finish older pauses that contain only `desiredSpec` with their original controller. [Pause and recovery runbook](reconcile-suspension.md)

### 2. Check the current version

The examples use a Helm release named `opensaola`. Set `operator_ns` to its installed namespace.

```bash
# Check the running operator version
helm list -n "$operator_ns"

# Check the operator pod image version
kubectl get deployment opensaola -n "$operator_ns" -o jsonpath='{.spec.template.spec.containers[0].image}'
```

### 3. Review the CHANGELOG for breaking changes

Check the project's release notes at [https://github.com/harmonycloud/opensaola/releases](https://github.com/harmonycloud/opensaola/releases) for:
- CRD field additions, removals, or renames
- Changes to label or annotation conventions
- Changes to the reconcile flow or state machine behavior
- Helm values changes

### 4. Ensure cluster has sufficient resources

```bash
# Check node resources
kubectl top nodes

# Check existing operator pod resource usage
kubectl top pod -l app.kubernetes.io/name=opensaola -n "$operator_ns"
```

### 5. Verify all middleware instances are healthy

```bash
# Check that all Middleware instances are Available
kubectl get mid -A

# Check that all MiddlewareOperators are Available
kubectl get mo -A

# Check that there are no resources in Updating state
kubectl get mid -A -o jsonpath='{range .items[?(@.status.state!="Available")]}{.metadata.namespace}/{.metadata.name}: {.status.state}{"\n"}{end}'
```

---

## Upgrading the OpenSaola Operator

### Step 1: Select the target chart and controller version

Set `chart_version` to the selected release chart version and verify that `appVersion` matches the intended controller. For offline installations, use the verified chart archive for that release.

```bash
helm show chart oci://ghcr.io/harmonycloud/charts/opensaola --version "$chart_version"
```

### Step 2: Review new values

```bash
# View the default values from the selected release chart
helm show values oci://ghcr.io/harmonycloud/charts/opensaola --version "$chart_version"

# Compare with your current values
helm get values opensaola -n "$operator_ns" -o yaml > current-values.yaml
```

### Step 3: Perform the upgrade

Before upgrading, check the repository and any `image.tag` override in `current-values.yaml` against the target image. For an offline archive, replace the OCI reference with the chart file path and omit `--version`.

```bash
helm upgrade opensaola oci://ghcr.io/harmonycloud/charts/opensaola \
  --version "$chart_version" \
  --namespace "$operator_ns" \
  -f current-values.yaml \
  --wait \
  --timeout 5m
```

### Step 4: Verify CRD updates

With default CRD management, a pre-upgrade Helm Job applies CRDs before the controller rollout. Compare the served schema with the target release, for example `pendingConfigurationWrite` on v1.5.2 or `reconcileOverridesSecret` on a build with persistent adoption records.

```bash
kubectl wait --for=condition=Established crd/middlewares.middleware.cn crd/middlewareoperators.middleware.cn --timeout=60s
kubectl get crd middlewares.middleware.cn -o json | jq '.spec.versions[] | select(.served) | {name, storage, statusFields: (.schema.openAPIV3Schema.properties.status.properties | keys)}'
```

---

## Upgrading Middleware Packages

This procedure starts with an enabled source package and an existing MID. Check that the source and target support the application's current version, topology and persisted data. Write and read an identifiable record through the application's Service. Record the UIDs of the original MID, its primary resource and any PVCs to retain, along with the applicable MO and baselines. Read the same record after each stage. For a stateless service, repeat a real request with a known expected result at each stage.

### Step 1: Install the new target version

Set `target_dir` to the target package directory and `pkg_ns` to the platform's package data namespace. The target `metadata.yaml` must use the same component `name` and a new package `version`.

```bash
saola install "$target_dir" --pkg-namespace "$pkg_ns" --wait 5m
```

Omitting `--name` creates the target's own Secret using the lowercase form of `<name>-<version>`. Leave the source package enabled. The controller publishes the target definitions, enables the target, and disables the source. The source archive remains available to instances that reference it. If the target is already active with the expected contents, proceed to verification.

With saola-cli v1.1.0, `saola upgrade <directory>` also creates a missing target Secret. If that name already exists, the command deletes and recreates that Secret. A version switch needs both archives. Keep the source Secret name out of the target's `--name` option.

### Step 2: Verify the new package is published

Set `component` and `target_version` from the target package's `metadata.yaml` fields `name` and `version`. The component label is case-sensitive.

```bash
kubectl get secret -n "$pkg_ns" -l "middleware.cn/component=$component" -L middleware.cn/packageversion,middleware.cn/enabled
kubectl get mp,mb,mob -l "middleware.cn/component=$component,middleware.cn/packageversion=$target_version" -L middleware.cn/packagename
```

Check that the target Secret has its enabled label set to `true`, the source Secret still exists with its enabled label removed, and the selected baselines belong to the target. The existing instance still references the source package at this point. Repeat the original Service check.

### Step 3: Upgrade the matching MO, then the existing MID

Set `ns` to the instance namespace, `mo` to the existing MO name, and `mid` to the existing MID name. For an Operator-backed MID, match its `spec.operatorBaseline.name` to the MO's `spec.baseline`. If a baseline changes, add `--baseline` and the target baseline name to the corresponding command.

```bash
# Operator-backed packages only
saola upgrade operator "$mo" -n "$ns" --to-version "$target_version" --wait 5m
```

Verify that the original MO selects the target package and baseline, its primary Deployment has rolled out the target image, and the source-version MID still serves the expected result. An MO upgrade preserves `globe` and `preActions` and rebuilds the other fields from the target baseline. Record the Deployment, permission and Configuration overrides you need before the switch, then re-declare and verify them as needed.

```bash
saola upgrade middleware "$mid" -n "$ns" --to-version "$target_version" --wait 5m
kubectl get mid "$mid" -n "$ns" -o json | jq '{
  uid: .metadata.uid, package: .metadata.labels["middleware.cn/packagename"],
  version: .metadata.labels["middleware.cn/packageversion"], baseline: .spec.baseline,
  generation: .metadata.generation, observed: .status.observedGeneration,
  state: .status.state, conditions: .status.conditions}'
```

For a direct-GVK instance, start the instance upgrade at this MID step. Verify the target version and baseline, current-generation status and actual target fields. Check the UIDs of the original MID, primary resource and retained volumes. Read the initial data through the Service and relevant backends. Keeping the same baseline name can also keep the same generation. If an image pull blocks publication or the MO rollout, record the event and which later stages were not run.

### Step 4: Diagnose failures before and after the package switch

A failed target installation can leave the old MID Available. In that case saola-cli v1.1.0 can report a successful `--wait`. Check the installation error on the target Secret, the MID's selected version and the running workload to determine the outcome.

On v1.5.2 a same-baseline upgrade can stop retrying a failed primary-resource write after the temporary fault clears. The December 2026 development implementation (`0729252`) records the selected package, baseline and publication progress in `middleware.cn/pending-upgrade`. A transient write failure leaves the MID `Unavailable` with its progress intact. The controller resumes at the same generation and clears the record after confirming publication.

On versions with this progress record, the controller saves command results and CUE output in a Secret in the MID namespace. Each MID keeps the most recent upgrade with recorded PreActions. If the controller stops between executing a command and recording its result, the MID reports an `unconfirmed` outcome. Check the command’s effect on the external system before requesting another upgrade.

---

## Post-upgrade Verification

After upgrading the operator or middleware packages, verify the system is healthy.

### Check operator pod status

```bash
# Verify the operator pod is running
kubectl get pods -l app.kubernetes.io/name=opensaola -n "$operator_ns"

# Check for any restarts
kubectl describe pod -l app.kubernetes.io/name=opensaola -n "$operator_ns" | grep -A2 "Restart Count"

# Verify the manager image and running image ID on every release Pod
kubectl get pods -n "$operator_ns" -l app.kubernetes.io/instance=opensaola,app.kubernetes.io/name=opensaola -o json |
  jq -r '.items[] | .metadata.name as $pod | .status.containerStatuses[]? | select(.name == "manager") | [$pod, .image, .imageID, .ready] | @tsv'
```

### Verify CRD versions

```bash
# List all OpenSaola CRDs
kubectl get crds | grep middleware.cn

# Check stored versions
kubectl get crd middlewares.middleware.cn -o jsonpath='{.status.storedVersions}'
```

### Check middleware instance health

```bash
# Verify all Middleware instances are Available
kubectl get mid -A -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,STATE:.status.state,REASON:.status.reason'

# Verify all MiddlewareOperators are Available
kubectl get mo -A -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,STATE:.status.state,REASON:.status.reason'

# Check MiddlewareOperator deployment availability
kubectl get mo -A -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,AVAILABLE:.status.operatorAvailable'

# Verify all packages are Available
kubectl get mp -o custom-columns='NAME:.metadata.name,STATE:.status.state'
```

### Check operator logs for errors

```bash
kubectl logs -l app.kubernetes.io/name=opensaola -n "$operator_ns" --tail=200 | grep -i "error\|fail\|panic"
```

---

## Rollback Procedure

### Rolling back the operator

Check the CRD and write-history limits below before rolling back. Select the compatible revision from `helm history` and set `revision` to its number.

```bash
# View Helm release history
helm history opensaola -n "$operator_ns"

# Rollback to a previous revision
helm rollback opensaola "$revision" -n "$operator_ns"

# Verify the rollback
helm list -n "$operator_ns"
kubectl get pods -l app.kubernetes.io/name=opensaola -n "$operator_ns"
```

### CRD rollback considerations

The default chart enables `kubectl.installCRDs`. Its `pre-rollback` Job applies the CRDs bundled with the target revision. Installations with separately managed CRDs or a disabled hook must use their configured CRD deployment process.

Before returning to v1.4.0, finish any in-flight resume and confirm the latest adoption or withdrawal has reached `spec.reconcileOverrides`. The old controller reads this compatibility field. Run one active writer version at a time. Ordinary managed-resource history has a separate rollback boundary. Starting with v1.5.0, a normal update can migrate that history to v2. The v1.4.0 controller then refuses writes to the affected resource. Rolling back the chart and CRDs does not convert its history. See the [v1.5.0 upgrade notes](../CHANGELOG.md#150---2026-11-18).

### Rolling back middleware packages

Confirm that the package, vendor Operator and data format support returning to the chosen version. Activate the verified previous archive, switch the matching MO, then switch the existing MID. Check versions, resources and business data at each stage. If the previous archive still exists and is disabled, verify its namespace, name and version before requesting activation.

```bash
kubectl annotate secret "$previous_archive" -n "$pkg_ns" middleware.cn/install=true --overwrite
```

Confirm activation and baseline ownership before switching an instance. For an in-flight upgrade, inspect the selected package, completed writes and PreActions first. Removing a request annotation cannot undo completed steps or restore old data.

---

## CRD Compatibility Notes

### How CRDs are managed

- CRDs are installed and upgraded via a pre-install/pre-upgrade Helm hook
- The hook uses a `kubectl apply` Job to apply CRD manifests from the chart
- CRDs are **not deleted** when the Helm release is uninstalled (standard Helm behavior for CRDs)

### Backward compatibility rules

The table describes Kubernetes API compatibility. For resources with existing write history, also test the controller's next write against the new schema. On v1.5.2 a changed schema fingerprint can block an update the API itself accepts. Verify an actual write and data readback on the target platform with an existing instance.

| Change type | Backward compatible? | Notes |
|------------|---------------------|-------|
| Adding new optional fields | Yes | Existing resources are unaffected |
| Adding new required fields | No | Existing resources will fail validation |
| Removing fields | No | Existing resources referencing removed fields will lose data |
| Renaming fields | No | Equivalent to removing + adding, requires migration |
| Changing field types | No | Existing data may become invalid |
| Adding new enum values | Yes | Existing resources are unaffected |
| Removing enum values | No | Existing resources using removed values will fail validation |

### Migration for breaking CRD changes

If a new version introduces breaking CRD changes, follow these steps:

1. Back up all affected resources (see [Pre-upgrade Checklist](#1-back-up-all-custom-resources))
2. Read the release notes for specific migration instructions
3. Apply the new CRDs
4. Migrate existing resources using `kubectl edit` or scripted `kubectl patch` commands
5. Upgrade the operator
6. Verify all resources reconcile successfully

---

## Troubleshooting Upgrades

For general troubleshooting, see the [Troubleshooting Guide](troubleshooting.md).

### Operator upgrade issues

| Symptom | Likely cause | Solution |
|---------|-------------|----------|
| New pod stuck in `CrashLoopBackOff` | Missing CRDs or incompatible config | Check pod logs with `--previous` flag |
| CRD hook Job failed | RBAC or network issues | Check Job logs: `kubectl logs job/opensaola-install-crds -n "$operator_ns"` |
| Existing resources become `Unavailable` after upgrade | Breaking CRD changes or reconcile logic changes | Check conditions, review release notes |

### Package upgrade issues

| Symptom | Likely cause | Solution |
|---------|-------------|----------|
| Middleware stuck in `Updating` | New baseline not found or template error | Check `Updating` condition message |
| Upgrade annotation ignored | Resource already in `Updating` state from a previous attempt | Check and resolve the current state first |
| New baseline not created | Package Secret missing labels or corrupted | Check the installation error on the target Secret and inspect its package definitions. Publish corrections under a new package version. |

### Further reading

- [Troubleshooting Guide](troubleshooting.md) -- Detailed debugging for common issues
- [Technical Documentation](opensaola-technical.md) -- Upgrade trigger mechanism (Section 8), deletion flow (Section 9)
- [Package Documentation](opensaola-packaging.md) -- Package format and baseline system
