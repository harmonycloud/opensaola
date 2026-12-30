**English** | [中文](opensaola-technical.md)

# OpenSaola Technical Documentation

## Table of Contents

- [1. Architecture Overview](#1-architecture-overview)
  - [1.1 Design Philosophy](#11-design-philosophy)
  - [1.2 Overall Architecture Diagram (Text Description)](#12-overall-architecture-diagram-text-description)
  - [1.3 CRD Resource Relationships](#13-crd-resource-relationships)
  - [1.4 Interaction Boundaries with dataservice-baseline / saola-cli](#14-interaction-boundaries-with-dataservice-baseline--saola-cli)
- [2. CRD Complete Field Reference](#2-crd-complete-field-reference)
  - [2.1 Common Types](#21-common-types)
  - [2.2 Middleware](#22-middleware)
  - [2.3 MiddlewareBaseline](#23-middlewarebaseline)
  - [2.4 MiddlewareOperator](#24-middlewareoperator)
  - [2.5 MiddlewareOperatorBaseline](#25-middlewareoperatorbaseline)
  - [2.6 MiddlewarePackage](#26-middlewarepackage)
  - [2.7 MiddlewareAction](#27-middlewareaction)
  - [2.8 MiddlewareActionBaseline](#28-middlewareactionbaseline)
  - [2.9 MiddlewareConfiguration](#29-middlewareconfiguration)
- [3. State Machine and State Transitions](#3-state-machine-and-state-transitions)
  - [3.1 Phase/State Enum Values](#31-phasestate-enum-values)
  - [3.2 State Transition Diagrams](#32-state-transition-diagrams)
  - [3.3 Condition Types](#33-condition-types)
  - [3.4 State Change Triggers](#34-state-change-triggers)
- [4. Labels and Annotations Conventions](#4-labels-and-annotations-conventions)
- [5. Controller Reconcile Flow](#5-controller-reconcile-flow)
  - [5.1 Middleware Controller](#51-middleware-controller)
  - [5.2 MiddlewareBaseline Controller](#52-middlewarebaseline-controller)
  - [5.3 MiddlewareOperator Controller](#53-middlewareoperator-controller)
  - [5.4 MiddlewareOperatorBaseline Controller](#54-middlewareoperatorbaseline-controller)
  - [5.5 MiddlewarePackage Controller](#55-middlewarepackage-controller)
  - [5.6 MiddlewareAction Controller](#56-middlewareaction-controller)
  - [5.7 MiddlewareActionBaseline Controller](#57-middlewareactionbaseline-controller)
  - [5.8 MiddlewareConfiguration Controller](#58-middlewareconfiguration-controller)
- [6. Service Layer Details](#6-service-layer-details)
  - [6.1 Service Responsibilities and Core Methods](#61-service-responsibilities-and-core-methods)
- [7. Watcher / Syncer Mechanism](#7-watcher--syncer-mechanism)
  - [7.1 CR Watcher](#71-cr-watcher-internalservicewatchercustomresourcego)
  - [7.2 Synchronizer](#72-synchronizer)
- [8. Upgrade Trigger Mechanism](#8-upgrade-trigger-mechanism)
  - [8.1 Trigger Methods](#81-trigger-methods)
  - [8.2 Upgrade Flow (Using Middleware as an Example)](#82-upgrade-flow-using-middleware-as-an-example)
  - [8.3 MiddlewareOperator Upgrade Special Handling](#83-middlewareoperator-upgrade-special-handling)
- [9. Deletion Flow and Finalizer](#9-deletion-flow-and-finalizer)
  - [9.1 Middleware Deletion](#91-middleware-deletion)
  - [9.2 MiddlewareOperator Deletion](#92-middlewareoperator-deletion)
  - [9.3 MiddlewarePackage Uninstallation](#93-middlewarepackage-uninstallation)
  - [9.4 Secret Deletion](#94-secret-deletion)
  - [9.5 Accidental CR Deletion](#95-accidental-cr-deletion)
  - [9.6 Finalizer](#96-finalizer)
- [10. Utility Packages (pkg/tools)](#10-utility-packages-pkgtools)
  - [10.1 Template Rendering (template.go)](#101-template-rendering-templatego)
  - [10.2 CUE Processing (cue.go)](#102-cue-processing-cuego)
  - [10.3 TAR Operations (tar.go)](#103-tar-operations-targo)
  - [10.4 JSON/Map Utilities (json.go)](#104-jsonmap-utilities-jsongo)
  - [10.5 Other Utilities](#105-other-utilities)
- [11. K8s Operations Wrapper (internal/k8s)](#11-k8s-operations-wrapper-internalk8s)
  - [11.1 Client Factory (kubeclient/client.go)](#111-client-factory-kubeclientclientgo)
  - [11.2 CRD Resource CRUD](#112-crd-resource-crud)
  - [11.3 Native Resource Operations](#113-native-resource-operations)
  - [11.4 Informer (informer.go)](#114-informer-informergo)
  - [11.5 Patch Utilities (patch.go)](#115-patch-utilities-patchgo)
  - [11.6 Pod Exec (execute_cue.go)](#116-pod-exec-execute_cuego)
- [12. Key Design Decisions](#12-key-design-decisions)

---

## 1. Architecture Overview

### 1.1 Design Philosophy

OpenSaola is a middleware full-lifecycle management platform built on the Kubernetes Operator pattern. Its core design principles include:

- **Declarative Management**: Middleware desired state is declared through CRDs, and the Operator drives the actual state to converge toward the desired state
- **Package-Driven Publishing**: Middleware capabilities are packaged and distributed as Packages, which contain Baselines (baseline templates), Configurations (configuration templates), Actions (operation definitions), etc.
- **Templating and Merging**: Supports Go Template rendering and structured deep merging (StructMerge) to overlay baselines with user-defined parameters
- **CUE Orchestration**: Integrates the CUE language for field mapping and resource orchestration, supporting complex declarative operations
- **Multi-Layer Abstraction**: Baseline (cluster-level template) -> Operator/Middleware (namespace-level instance), achieving separation of concerns

API Group: `middleware.cn`, Version: `v1`

### 1.2 Overall Architecture Diagram (Text Description)

```
                     +-----------------+
                     |   saola-cli     |   (CLI tool: packaging, uploading packages to Secret)
                     +--------+--------+
                              |
                              v
                 +------------+------------+
                 |   K8s Secret (Package)  |   (zstd compression + tar archive)
                 +------------+------------+
                              |
                              v
              +---------------+---------------+
              |  MiddlewarePackage Controller  |  (watches Secrets, parses packages, publishes Baseline/Configuration etc.)
              +---------------+---------------+
                              |
         +--------------------+--------------------+
         |                    |                    |
         v                    v                    v
+--------+--------+  +-------+--------+  +--------+--------+
| MiddlewareBaseline|  |MiddlewareOperator|  |MiddlewareAction |
|   Controller      |  |Baseline Controller|  |Baseline Controller|
+---------+---------+  +--------+--------+  +--------+--------+
          |                     |                     |
          v                     v                     v
+---------+---------+  +--------+--------+  +--------+--------+
|  Middleware        |  | MiddlewareOperator |  | MiddlewareAction  |
|  Controller        |  |   Controller       |  |   Controller      |
+---------+---------+  +--------+--------+  +--------+--------+
          |                     |                     |
          v                     v                     v
   +------+------+      +------+------+      +-------+-------+
   | CustomResource|      | Deployment   |      | CUE/CMD/HTTP |
   | (CR instance) |      | + RBAC       |      | Exec Engine  |
   +------+------+      +------+------+      +-------+-------+
          |                     |
          v                     v
   +------+------+      +------+------+
   | CR Watcher   |      | Deployment   |
   | (Informer)  |      |   Watcher    |
   +------+------+      +------+------+
          |
          v
   +------+------+
   | Synchronizer |  (syncs CR status to Middleware.Status.CustomResources on events)
   +-------------+
```

### 1.3 CRD Resource Relationships

```
MiddlewarePackage (Cluster)  -- owns -->  MiddlewareBaseline (Cluster)
                             -- owns -->  MiddlewareOperatorBaseline (Cluster)
                             -- owns -->  MiddlewareActionBaseline (Cluster)
                             -- owns -->  MiddlewareConfiguration (Cluster)

MiddlewareOperator (Namespaced) -- references --> MiddlewareOperatorBaseline
                                -- generates --> Deployment, ServiceAccount, Role/ClusterRole, RoleBinding/ClusterRoleBinding

Middleware (Namespaced) -- references --> MiddlewareBaseline
                        -- references --> MiddlewareOperatorBaseline (indirectly through the OperatorBaseline field)
                        -- generates --> CustomResource (CR managed by the Operator)
                        -- triggers --> MiddlewareAction (PreActions)

MiddlewareAction (Namespaced) -- references --> MiddlewareActionBaseline
```

### 1.4 Interaction Boundaries with dataservice-baseline / saola-cli

- **saola-cli**: Responsible for packaging middleware capabilities into tar + zstd format and uploading them to K8s Secrets (stored in `data_namespace`, which defaults to `default` in code but can be overridden via the `data_namespace` field in the `config.yaml` configuration file in actual deployments; saola-cli defaults to the `middleware-operator` namespace). Secrets must include the `middleware.cn/project: OpenSaola` label
- **dataservice-baseline**: Provides CUE/Go templates, baseline definitions, and Action definitions for 40+ middleware types. These contents are packaged and uploaded by saola-cli
- **OpenSaola**: Watches Secrets with the `middleware.cn/project: OpenSaola` label, automatically parses package contents, and publishes CRD resource instances (Baselines, Configurations, etc.)

---

## 2. CRD Complete Field Reference

### 2.1 Common Types

#### Permission

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| serviceAccountName | string | No | `""` | ServiceAccount name | Also used as the name for Role/ClusterRole and RoleBinding/ClusterRoleBinding |
| rules | []rbacv1.PolicyRule | No | nil | RBAC rule list | Standard K8s PolicyRule format |

#### OperatorBaseline (Associated Operator Template)

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| name | string | No | `""` | Name of the MiddlewareOperatorBaseline | Used to associate the Operator template |
| gvkName | string | No | `""` | GVK name, used to locate the CR type to publish | Must have a matching entry in OperatorBaseline.Spec.GVKs |

#### Configuration (Configuration Reference)

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| name | string | No | `""` | Name of the MiddlewareConfiguration | A corresponding Configuration must exist in the package |
| values | runtime.RawExtension | No | nil | Configuration values in JSON format | Supports Go Template rendering |

#### PreAction

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| name | string | No | `""` | Action name, corresponds to a MiddlewareActionBaseline name | Must be an ActionBaseline with BaselineType=PreAction |
| fixed | bool | No | false | Whether fixed (cannot be overridden) | When true, merging is skipped (see boundary notes below) |

> **fixed=true PreAction merge boundary notes**: A baseline PreAction with fixed=true does not accept user overrides; its parameters always use the values defined in the baseline. Same-named entries defined by the user in `Middleware.spec.preActions` will be ignored. Users cannot add PreActions not declared in the baseline.
| exposed | bool | No | false | Whether exposed | - |
| parameters | runtime.RawExtension | No | nil | PreAction parameters | JSON format |

#### Globe (Global Configuration)

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| repository | string | No | `""` | Image repository address | - |

#### State Enum

| Value | Description |
|-------|-------------|
| `Available` | Available |
| `Unavailable` | Unavailable |
| `Updating` | Updating |

#### Phase Enum

| Value | Description |
|-------|-------------|
| `""` (empty) | Unknown/Initial |
| `Checking` | Checking |
| `Checked` | Check completed |
| `Running` | Running |
| `Failed` | Failed |
| `UpdatingCustomResources` | Updating CRs |
| `BuildingRBAC` | Building RBAC |
| `BuildingDeployment` | Building Deployment |
| `Finished` | Finished |
| `MappingFields` | Mapping fields |
| `Executing` | Executing |

#### PermissionScope Enum

| Value | Description |
|-------|-------------|
| `Unknown` | Unknown |
| `Cluster` | Cluster-level (generates ClusterRole + ClusterRoleBinding) |
| `Namespace` | Namespace-level (generates Role + RoleBinding) |

#### ConfigurationType Enum

| Value | Description |
|-------|-------------|
| `""` (empty) | Unknown |
| `configmap` | ConfigMap |
| `serviceAccount` | ServiceAccount |
| `role` | Role |
| `roleBinding` | RoleBinding |
| `clusterRole` | ClusterRole |
| `clusterRoleBinding` | ClusterRoleBinding |
| `customResource` | Custom Resource |
| `customResourceBaseline` | Custom Resource Baseline |

#### BaselineType Enum

| Value | Description |
|-------|-------------|
| `PreAction` | Pre-action (executed before resource publishing) |
| `NormalAction` | Normal action (triggered manually by the user) |

> **About OpsAction**: `OpsAction` is not an explicitly defined `BaselineType` constant in the source code (the source only defines `WorkflowPreAction = "PreAction"` and `WorkflowNormalAction = "NormalAction"`), but this value is widely used in actual YAML files (e.g., `baselineType: "OpsAction"` in `restart.yaml`). The controller uses exclusion logic (`BaselineType != PreAction`) to determine whether to execute, so `OpsAction` behaves identically to `NormalAction` and works correctly.

#### Condition Type Constants

| Constant | Description |
|----------|-------------|
| `Checked` | Check condition |
| `BuildPreResource` | Build pre-resource |
| `BuildExtraResource` | Build extra resource |
| `ApplyRBAC` | Apply RBAC |
| `ApplyOperator` | Apply Operator (Deployment) |
| `ApplyCluster` | Apply CR |
| `MapCueFields` | Map CUE fields |
| `ExecuteAction` | Execute Action |
| `ExecuteCue` | Execute CUE |
| `ExecuteCmd` | Execute command |
| `ExecuteHttp` | Execute HTTP request |
| `Running` | Running |
| `TemplateParseWithBaseline` | Template parsing and baseline merging |
| `Updating` | Latest MID or MO package upgrade outcome |
| `ReconcilePaused` | Child-resource writes are paused (MID/MO) |
| `ReconcileAdoption` | Result of adopting changes made to a MID primary CR during a reconciliation pause |

#### Condition Reason Constants Reference

> Source location: `api/v1/common.go`

| Constant Name | Value | Corresponding CondType | Description |
|---------------|-------|----------------------|-------------|
| `CondReasonUnknown` | `"Unknown"` | General | Unknown state |
| `CondReasonIniting` | `"Initing"` | General | Default Reason during Condition initialization |
| `CondReasonCheckedFailed` | `"CheckedFailed"` | `Checked` | Check failed |
| `CondReasonCheckedSuccess` | `"CheckedSuccess"` | `Checked` | Check succeeded |
| `CondReasonBuildExtraResourceSuccess` | `"BuildExtraResourceSuccess"` | `BuildExtraResource` | Build extra resource succeeded |
| `CondReasonBuildExtraResourceFailed` | `"BuildExtraResourceFailed"` | `BuildExtraResource` | Build extra resource failed |
| `CondReasonApplyRBACSuccess` | `"ApplyRBACSuccess"` | `ApplyRBAC` | Apply RBAC succeeded |
| `CondReasonApplyRBACFailed` | `"ApplyRBACFailed"` | `ApplyRBAC` | Apply RBAC failed |
| `CondReasonApplyOperatorSuccess` | `"ApplyOperatorSuccess"` | `ApplyOperator` | Apply Operator (Deployment) succeeded |
| `CondReasonApplyOperatorFailed` | `"ApplyOperatorFailed"` | `ApplyOperator` | Apply Operator (Deployment) failed |
| `CondReasonApplyClusterSuccess` | `"ApplyClusterSuccess"` | `ApplyCluster` | Apply CR succeeded |
| `CondReasonApplyClusterFailed` | `"ApplyClusterFailed"` | `ApplyCluster` | Apply CR failed |
| `CondReasonMapCueFieldsSuccess` | `"MapCueFieldsSuccess"` | `MapCueFields` | Map CUE fields succeeded |
| `CondReasonMapCueFieldsFailed` | `"MapCueFieldsFailed"` | `MapCueFields` | Map CUE fields failed |
| `CondReasonExecuteActionSuccess` | `"ExecuteActionSuccess"` | `ExecuteAction` | Execute Action succeeded |
| `CondReasonExecuteActionFailed` | `"ExecuteActionFailed"` | `ExecuteAction` | Execute Action failed |
| `CondReasonExecuteCueSuccess` | `"ExecuteCueSuccess"` | `ExecuteCue` | Execute CUE succeeded |
| `CondReasonExecuteCueFailed` | `"ExecuteCueFailed"` | `ExecuteCue` | Execute CUE failed |
| `CondReasonExecuteCmdSuccess` | `"ExecuteCmdSuccess"` | `ExecuteCmd` | Execute command succeeded |
| `CondReasonExecuteCmdFailed` | `"ExecuteCmdFailed"` | `ExecuteCmd` | Execute command failed |
| `CondReasonRunningSuccess` | `"RunningSuccess"` | `Running` | Running succeeded |
| `CondReasonRunningFailed` | `"RunningFailed"` | `Running` | Running failed |
| `CondReasonUpdatingSuccess` | `"UpdatingSuccess"` | `Updating` | Upgrade succeeded |
| `CondReasonUpdatingFailed` | `"UpdatingFailed"` | `Updating` | Upgrade failed |
| `CondReasonTemplateParseWithBaselineSuccess` | `"TemplateParseWithBaselineSuccess"` | `TemplateParseWithBaseline` | Template parsing and baseline merging succeeded |
| `CondReasonTemplateParseWithBaselineFailed` | `"TemplateParseWithBaselineFailed"` | `TemplateParseWithBaseline` | Template parsing and baseline merging failed |
| `CondReasonReconcilePaused` | `"ReconcilePaused"` | `ReconcilePaused` | Ordinary child-resource writes for this MID/MO are closed; a valid MID snapshot must also be confirmed through `status.reconcilePause.snapshotSecret` |
| `CondReasonReconcileSnapshotFailed` | `"ReconcileSnapshotFailed"` | `ReconcileAdoption` | The pause snapshot could not be captured safely; write protection remains active |
| `CondReasonReconcileAdoptionSucceeded` | `"ReconcileAdoptionSucceeded"` | `ReconcileAdoption` | Changes between pause-time and current actual specs were adopted as an override |
| `CondReasonReconcileAdoptionFailed` | `"ReconcileAdoptionFailed"` | `ReconcileAdoption` | An invalid recovery policy, snapshot/target mismatch, or adoption failure keeps the pause active |

---

### 2.2 Middleware

**Scope**: Namespaced  
**Short Name**: `mid`  
**Print Columns**: Type, Package, Baseline, Status, Age

#### 2.2.1 Spec Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| operatorBaseline | OperatorBaseline | No | zero value | Associated Operator baseline | If empty, the value from MiddlewareBaseline is used |
| baseline | string | No | `""` | Associated MiddlewareBaseline name | Must exist in the package |
| necessary | runtime.RawExtension | No | nil | Submitted instance parameters | Validated against the selected baseline's JSON Schema or legacy required keys |
| preActions | []PreAction | No | nil | Pre-action list | Merged with baseline's preActions; entries with fixed=true are not merged |
| parameters | runtime.RawExtension | No | nil | Custom parameters | kubebuilder:pruning:PreserveUnknownFields; deep-merged with baseline |
| reconcileOverrides | *ReconcileOverrides | No | nil | Controller-managed live-state difference patch for the primary CR `spec` | Generated only by `resume-policy=merge`; users normally must not edit it |
| configurations | []Configuration | No | nil | Configuration list | Merged with baseline's configurations array |

**Interface Methods**:
- `GetConfigurations()` - Returns Spec.Configurations
- `GetUnified()` - Returns &Spec.Necessary
- `GetPreActions()` - Returns Spec.PreActions
- `GetMiddlewareName()` - Returns Name

#### 2.2.2 Status Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| observedGeneration | int64 | No | 0 | Observed Generation | Used to determine whether an update is needed |
| conditions | []metav1.Condition | No | nil | Condition list | patchMergeKey=type, patchStrategy=merge |
| customResources | CustomResources | No | zero value | Status snapshot of associated CRs | Updated by the Synchronizer on resource events |
| state | State | No | `""` | Overall state | Current publication state, independent of past upgrade results |
| reason | string | No | `""` | State reason | Reports a reconcile error or a failed current-generation publication step. Retained upgrade results are ignored. |
| renderedConfigurationResources | []RenderedConfigurationResource | No | nil | Lifecycle-managed Configuration resource inventory | Used for kind-aware cleanup after a template becomes empty or a reference is removed; controller-managed |
| pendingConfigurationWrite | PendingConfigurationWrite | No | nil | Target, source, policy and operation ID for one Configuration publication | Used for recovery across restarts and uncertain responses. Contains no resource spec. |
| renderedConfigurationResourcesGeneration | int64 | No | 0 | Last MID generation whose Configuration batch and withdrawal cleanup completed | Individual successes record the resource UID immediately. A later failure leaves this generation unchanged. |
| reconcilePause | *ReconcilePauseStatus | No | nil | Durable snapshot for a reconciliation-pause session | Cleared automatically after a successful resume; users must not edit it |

#### ReconcileOverrides Sub-structure

| Field | Type | Description |
|-------|------|-------------|
| specPatch | runtime.RawExtension | RFC 7396 JSON Merge Patch rooted at the primary CR `spec` |
| baseSpec | runtime.RawExtension | Normal rendered `spec` used to create the patch; a later explicit MID/Baseline change at the same path wins |
| gvk | GVK | Primary CR type to which the override is bound |
| namespace | string | Primary CR namespace to which the override is bound |
| name | string | Primary CR name to which the override is bound |

#### ReconcilePauseStatus Sub-structure

| Field | Type | Description |
|-------|------|-------------|
| snapshotSecret | string | Immutable Secret name in the MID namespace; actual spec and pre-pause overrides reside only in that Secret, using fast zstd compression |
| gvk / namespace / name | GVK / string / string | Identity of the primary CR bound to the pause session; a mismatch fails closed |
| resourceUID | string | Prevents adoption of a same-name primary CR recreated during the pause |
| generation | int64 | MID Generation when the snapshot was captured |
| hash | string | SHA-256 of the complete Secret record, used as the session identity and for concurrency checks |
| capturedAt | metav1.Time | Snapshot capture time |
| adoptedLiveSpecHash | string | Hash of the actual spec from the most recent adoption, verified again before the primary-CR write |

#### RenderedConfigurationResource Sub-structure

This inventory is shared by Middleware and MiddlewareOperator status and records only resources proven to be managed by the current owner and Configuration.

| Field | Type | Description |
|-------|------|-------------|
| configurationName / configurationUID | string / types.UID | Identity of the Configuration that rendered the resource |
| group / version / kind / namespace / name | string | Complete GVK and name identity of the resource |
| ownerUID / resourceUID | types.UID | Current MID/MO and rendered-resource UIDs; they prevent deletion of an externally recreated same-name object |
| namespaced | bool | Whether the resource was namespaced at render time |
| disablePolicy | string | Resolved handling after feature disable: PVC/PV default to `orphan`, CRDs always use `orphan`, and other Kinds default to `delete`; an explicit policy can override the PVC/PV default |

#### CustomResources Sub-structure

| Field | Type | Description |
|-------|------|-------------|
| creationTimestamp | metav1.Time | CR creation time |
| phase | Phase | CR Phase/State |
| resources | v1.ResourceRequirements | Resource requirements |
| replicas | int | Replica count |
| reason | string | Reason |
| type | string | Type |
| include | Include | Associated resource list |
| disaster | *Disaster | Disaster recovery info (pointer, can be nil) |

#### Include Sub-structure

| Field | Type | Description |
|-------|------|-------------|
| pods | []IncludeModel | Associated Pod list |
| pvcs | []IncludeModel | Associated PVC list |
| services | []IncludeModel | Associated Service list |
| statefulsets | []IncludeModel | Associated StatefulSet list |
| deployments | []IncludeModel | Associated Deployment list |
| daemonsets | []IncludeModel | Associated DaemonSet list |

#### IncludeModel Sub-structure

| Field | Type | Description |
|-------|------|-------------|
| name | string | Resource name |
| type | string | Type (obtained from conditions) |
| source | string | Source label |
| sourceName | string | Source name label |

#### Disaster Sub-structure

| Field | Type | Description |
|-------|------|-------------|
| gossip | *Gossip | Gossip disaster recovery info |
| data | *Data | Data synchronization info |

#### Gossip Sub-structure

| Field | Type | Description |
|-------|------|-------------|
| advertiseAddress | string | Advertise address |
| advertisePort | int64 | Advertise port |
| phase | string | Gossip phase |
| clusterRole | string | Cluster role |
| clusterPhase | string | Cluster phase |
| role | string | Role |
| gossipPhase | string | Gossip phase |

#### Data Sub-structure

| Field | Type | JSON Tag | Description |
|-------|------|----------|-------------|
| phase | string | `phase` | Phase |
| address | string | `targetAddress` | Target address |
| oppositeAddress | string | `oppositeAddress` | Opposite-end address |
| oppositeClusterId | string | `oppositeClusterId` | Opposite-end cluster ID |
| oppositeClusterName | string | `oppositeClusterName` | Opposite-end cluster name |
| oppositeClusterNamespace | string | `oppositeClusterNamespace` | Opposite-end cluster namespace |

---

### 2.3 MiddlewareBaseline

**Scope**: Cluster  
**Short Name**: `mb`  
**Print Columns**: Type, Package, Status, Age

#### 2.3.1 Spec Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| operatorBaseline | OperatorBaseline | No | zero value | Associated Operator baseline | - |
| necessary | runtime.RawExtension | No | nil | Instance parameter definitions | Supports nested RJSF forms and legacy field trees |
| preActions | []PreAction | No | nil | Pre-action definitions | - |
| parameters | runtime.RawExtension | No | nil | Default parameter template | kubebuilder:pruning:PreserveUnknownFields |
| configurations | []Configuration | No | nil | Default configuration list | - |

#### 2.3.2 Status Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| observedGeneration | int64 | No | 0 | Observed Generation | - |
| conditions | []metav1.Condition | No | nil | Condition list | - |
| state | State | No | `""` | State | - |

**Interface Methods**:
- `GetConfigurations()` - Returns Spec.Configurations
- `GetUnified()` - Returns nil (Baseline does not provide Unified/Necessary values)

---

### 2.4 MiddlewareOperator

**Scope**: Namespaced  
**Short Name**: `mo`  
**Print Columns**: Type, Package, Baseline, Status, Age

#### 2.4.1 Spec Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| baseline | string | Yes | `""` | Associated MiddlewareOperatorBaseline name | Checked=False is set during validation if empty |
| globe | *runtime.RawExtension | No | nil | Global variables (pointer) | Used for template rendering, equivalent to Middleware's necessary |
| preActions | []PreAction | No | nil | Pre-action list | - |
| permissionScope | PermissionScope | No | `""` | Permission scope | Determines whether Role or ClusterRole is generated |
| permissions | []Permission | No | nil | Permission list | Each Permission generates SA + Role/CR + RB/CRB |
| deployment | *runtime.RawExtension | No | nil | Deployment definition (pointer) | JSON-format appsv1.Deployment; skipped if nil or containers are empty |
| configurations | []Configuration | No | nil | Configuration list | - |

#### 2.4.2 Status Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| observedGeneration | int64 | No | 0 | Observed Generation | - |
| conditions | []metav1.Condition | No | nil | Condition list | - |
| state | State | No | `""` | State | - |
| operators | map[string]appsv1.DeploymentStatus | No | nil | Associated Deployment status | Key is the Deployment name |
| operatorAvailable | string | No | `""` | Available/total replicas of the primary operator Deployment | e.g., "1/1" |
| reason | string | No | `""` | Reason | - |
| ready | bool | No | false | Whether the primary Deployment created from spec.deployment is ready | Used for kubectl display and runtime assessment |
| runtime | string | No | `""` | Runtime diagnostics for the primary operator Deployment | Reports DeploymentMissing after deletion and updates after recreation |
| renderedConfigurationResources | []RenderedConfigurationResource | No | nil | Lifecycle-managed Configuration resource inventory | Used for kind-aware cleanup after a template becomes empty or a reference is removed; controller-managed |
| pendingConfigurationWrite | PendingConfigurationWrite | No | nil | Target, source, policy and operation ID for one Configuration publication | Used for recovery across restarts and uncertain responses. Contains no resource spec. |
| renderedConfigurationResourcesGeneration | int64 | No | 0 | Last MO generation whose Configuration batch and withdrawal cleanup completed | Individual successes record the resource UID immediately. A later failure leaves this generation unchanged. |

**Interface Methods**:
- `GetConfigurations()` - Returns Spec.Configurations
- `GetUnified()` - Returns Spec.Globe
- `GetPreActions()` - Returns Spec.PreActions
- `GetMiddlewareName()` - Returns empty string

---

### 2.5 MiddlewareOperatorBaseline

**Scope**: Cluster  
**Short Name**: `mob`  
**Print Columns**: Type, Package, Status, Age

#### 2.5.1 Spec Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| gvks | []GVK | No | nil | Supported GVK list | Must not be empty during validation; each GVK's name/group/version/kind must not be empty |
| globe | *runtime.RawExtension | No | nil | Global variable template | - |
| preActions | []PreAction | No | nil | Pre-action definitions | - |
| permissionScope | PermissionScope | No | `""` | Permission scope | - |
| permissions | []Permission | No | nil | Permission definitions | - |
| deployment | *runtime.RawExtension | No | nil | Deployment template | - |
| configurations | []Configuration | No | nil | Configuration list | - |

#### GVK Sub-structure

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| name | string | Yes | `""` | GVK name identifier | Must not be empty during validation |
| group | string | Yes | `""` | API Group | Must not be empty during validation |
| version | string | Yes | `""` | API Version | Must not be empty during validation |
| kind | string | Yes | `""` | Kind | Must not be empty during validation |

#### 2.5.2 Status Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| observedGeneration | int64 | No | 0 | Observed Generation | - |
| conditions | []metav1.Condition | No | nil | Condition list | - |
| state | State | No | `""` | State | Unavailable if GVK validation fails |

**Interface Methods**:
- `GetConfigurations()` - Returns Spec.Configurations
- `GetUnified()` - Returns Spec.Globe

---

### 2.6 MiddlewarePackage

**Scope**: Cluster  
**Short Name**: `mp`  
**Print Columns**: Type, Age

#### 2.6.1 Spec Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| name | string | No | `""` | Package name | From metadata.yaml |
| catalog | Catalog | No | zero value | Package catalog | - |
| version | string | No | `""` | Version number | - |
| owner | string | No | `""` | Owner | - |
| type | string | No | `""` | Type | - |
| description | string | No | `""` | Description | - |

#### Catalog Sub-structure

| Field | Type | JSON Tag | Description |
|-------|------|----------|-------------|
| crds | []string | `crds` | CRD file name list |
| baselines | []string | `definitions` | Baseline file name list (note: JSON tag is definitions) |
| configurations | []string | `configurations` | Configuration file name list |
| actions | []string | `actions` | Action file name list |

#### 2.6.2 Status Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| observedGeneration | int64 | No | 0 | - | - |
| conditions | []metav1.Condition | No | nil | - | - |
| state | State | No | `""` | - | - |

---

### 2.7 MiddlewareAction

**Scope**: Namespaced  
**Short Name**: `ma`  
**Print Columns**: Status, Age, Reason

#### 2.7.1 Spec Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| baseline | string | Yes | - | Associated MiddlewareActionBaseline name | JSON tag has no omitempty |
| necessary | runtime.RawExtension | No | nil | Required parameters | - |
| middlewareName | string | Yes | - | Associated Middleware name | JSON tag has no omitempty |

#### 2.7.2 Status Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| observedGeneration | int64 | No | 0 | - | - |
| conditions | []metav1.Condition | No | nil | One Condition per Step (type is "STEP-{stepName}") | - |
| state | State | No | `""` | - | Updating during execution, Available or Unavailable at completion |
| reason | metav1.StatusReason | No | `""` | Failure reason | Format is "conditionType,message" |

**Interface Methods**:
- `GetConfigurations()` - Returns nil
- `GetUnified()` - Returns &Spec.Necessary
- `GetPreActions()` - Returns empty slice
- `GetMiddlewareName()` - Returns Spec.MiddlewareName

---

### 2.8 MiddlewareActionBaseline

**Scope**: Cluster  
**Short Name**: `mab`  
**Print Columns**: Type, Package, Status, Age

#### 2.8.1 Spec Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| baselineType | BaselineType | Yes | - | Baseline type | PreAction or NormalAction |
| actionType | string | Yes | - | Action type | - |
| supportedBaselines | []string | No | nil | Supported baseline list | - |
| necessary | runtime.RawExtension | No | nil | Required parameter definitions | - |
| steps | []Step | Yes | - | Execution step list | Must not be empty during validation; each step.name must not be empty |

#### Step Sub-structure

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| name | string | Yes | - | Step name | Must not be empty during validation |
| type | string | No | `""` | Step type | `KubectlGet` / `KubectlExec` / `KubectlEdit` |
| output | Output | No | zero value | Output configuration | - |
| cue | string | No | `""` | CUE expression | Compile-validated |
| cmd | CMD | No | zero value | Command configuration | - |
| http | Http | No | zero value | HTTP request configuration | - |

#### Output Sub-structure

| Field | Type | Description |
|-------|------|-------------|
| expose | bool | Whether to expose output to Context (for subsequent steps to reference) |
| type | string | Output type: `json` / `yaml` / `string` |

#### CMD Sub-structure

| Field | Type | Description |
|-------|------|-------------|
| command | []string | Command argument list (executed via `sh -c`, joined into a single-line command) |

#### Http Sub-structure

| Field | Type | Description |
|-------|------|-------------|
| method | string | HTTP method |
| url | string | Request URL |
| header | map[string]string | Request headers |
| body | string | Request body |

#### 2.8.2 Status Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| observedGeneration | int64 | No | 0 | - | - |
| conditions | []metav1.Condition | No | nil | - | - |
| state | State | No | `""` | - | Unavailable if Steps validation fails |

---

### 2.9 MiddlewareConfiguration

**Scope**: Cluster  
**Short Name**: `mcf`  
**Print Columns**: Type, Package, Status, Age

#### 2.9.1 Spec Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| template | string | Yes | - | YAML template in Go Template format | kubebuilder:pruning:PreserveUnknownFields; after rendering, yaml.Unmarshal into unstructured.Unstructured |

#### 2.9.2 Status Fields

| Field | Type | Required | Default | Description | Boundary Conditions |
|-------|------|----------|---------|-------------|-------------------|
| observedGeneration | int64 | No | 0 | - | - |
| conditions | []metav1.Condition | No | nil | - | - |
| gvks | []metav1.GroupVersionKind | No | nil | Consumer GVK list | JSON tag is `gvks` |
| state | State | No | `""` | - | - |

---

## 3. State Machine and State Transitions

### 3.1 Phase/State Enum Values

**State** (used for Status.State across all CRDs):
- `Available` - All Conditions are True
- `Unavailable` - Unavailable (trigger conditions vary by CRD type, see below)
- `Updating` - In upgrade process

**Unavailable determination rule differences**:
- **Middleware / MiddlewareOperator**: A reconcile error or a failed current-generation publication step can set `Unavailable`. A retained `Updating=False` alone leaves the current publication state unchanged.
- **MiddlewareAction**: Marked as Unavailable when any Condition is **False or Unknown**

**Phase** (used for CustomResources.Phase, synced from the underlying CR's status):
- `""`, `Checking`, `Checked`, `Running`, `Failed`, `UpdatingCustomResources`, `BuildingRBAC`, `BuildingDeployment`, `Finished`, `MappingFields`, `Executing`

### 3.2 State Transition Diagrams

#### Middleware/MiddlewareOperator State Transitions

```
Create/Update
    |
    v
[Check] -- failure --> Unavailable (Checked=False)
    |
    | success
    v
[Has LabelUpdate annotation?]
    |
    |-- yes --> [ReplacePackage] -- failure --> Updating=False
    |              |
    |              | success
    |              v
    |          Updating=Unknown --> [Publish resources] --> Updating=True on success
    |
    |-- no --> [Compare Generation vs ObservedGeneration]
                   |
                   |-- observedGeneration == 0
                   |       --> [HandleResource(Publish)]
                   |
                   |-- generation > observedGeneration || state == Updating
                   |       --> [HandleResource(Update)]
                   |
                   |-- other (generation == observedGeneration && state != Updating)
                   |       --> sync state only (defer computes State based on Conditions)
                   |       Note: this is the primary path during steady-state operation
                   
HandleResource flow:
    Checked=True?
        |-- no --> skip
        |-- yes -->
            [TemplateParseWithBaseline] -- failure --> TemplateParseWithBaseline=False
                |
                v
            [HandlePreActions] -- failure --> return error
                |
                v
            [HandleExtraResource] -- failure --> BuildExtraResource=False
                |
                v
            [BuildCustomResource / HandleRBAC + BuildDeployment] -- failure --> corresponding Condition=False
                |
                v
            All Conditions=True --> State=Available
```

#### MiddlewareAction State Transitions

```
Read Action
  ├─ Available or Unavailable → finished
  ├─ Interrupted execution → Unavailable, ExecutionOutcomeUnknown, verify target
  └─ Pending → read ActionBaseline (retry transient errors)
                 ├─ PreAction baseline or invalid step names → Unavailable
                 ├─ Empty step list → Available
                 └─ Record Updating and execute steps in order
                      ├─ Step fails → Unavailable, stop
                      ├─ HTTP request outcome is uncertain → Unavailable, ExecutionOutcomeUnknown
                      └─ Last step succeeds → Available
```

### 3.3 Condition Types

Each Condition contains the following fields:
- `Type`: Condition type (see the constants table in Section 2.1)
- `Status`: `True` / `False` / `Unknown`
- `Reason`: Corresponding CondReason constant
- `Message`: Detailed information ("success" on success, error message on failure)
- `LastTransitionTime`: Last transition time
- `ObservedGeneration`: Observed Generation

Condition initialization: Status=Unknown, Reason=Initing, Message="initializing"

### 3.4 State Change Triggers

| Trigger Event | Affected CRDs | Behavior |
|---------------|---------------|----------|
| Spec change (Generation increases) | All CRDs | Re-Reconcile |
| Status change | Middleware, MiddlewareOperator | **Ignored** (filtered by Predicate) |
| Adding `middleware.cn/update` annotation | Middleware, MiddlewareOperator | Triggers upgrade flow |
| Adding `middleware.cn/install` annotation to Secret | MiddlewarePackage | Triggers package installation |
| Adding `middleware.cn/uninstall` annotation to Secret | MiddlewarePackage | Triggers compatible soft uninstall: clean package resources and set `enabled=false` |
| Deleting a Secret with the `middleware.cn/package-secret-cleanup` finalizer | MiddlewarePackage | Triggers real package uninstall: clean package resources, delete MiddlewarePackage, remove finalizer, then let the Secret be deleted |
| Deployment change | MiddlewareOperator (Owns Deployment) | Syncs Deployment status and compares differences |
| Secret create/update/delete (with project label) | MiddlewarePackage (Watches Secret) | Creates/updates/deletes MiddlewarePackage |
| CR object deletion | Middleware (via Watcher) | Automatically rebuilds the CR unless the owning Middleware is suspended |

---

## 4. Labels and Annotations Conventions

### Labels

| Key | Purpose | When Set | Example Value |
|-----|---------|----------|---------------|
| `middleware.cn/component` | Middleware component type | Set during Package publishing | `redis`, `mysql` |
| `middleware.cn/packageversion` | Package version number | Set during Package publishing | `1.0.0` |
| `middleware.cn/packagename` | Package name (Secret name) | Set during Package publishing | `redis-7.0.0-abc123` |
| `middleware.cn/project` | Owning project | Set during Secret creation | `OpenSaola` |
| `middleware.cn/app` | Application name | Set during Configuration publishing | `my-redis` |
| `middleware.cn/enabled` | Whether enabled | Set during install/uninstall | `true` / `false` |
| `middleware.cn/source` | Source identifier | During resource creation | - |
| `middleware.cn/sourcename` | Source name | During resource creation | - |
| `middleware.cn/definition` | Identifies the baseline name used by the CR (creation source) | Set by saola-cli during resource creation | `redis-master-slave` |

### Annotations

| Key | Purpose | When Set | Example Value |
|-----|---------|----------|---------------|
| `middleware.cn/update` | Upgrade target version | Set when user triggers an upgrade | `2.0.0` |
| `middleware.cn/baseline` | Upgrade target baseline name | Set when user triggers an upgrade | `redis-baseline-v2` |
| `middleware.cn/pending-upgrade` | Durable upgrade publication progress and receipt for MID/MO | Set by the controller on package switch and cleared after convergence | JSON payload |
| `middleware.cn/install` | Install marker | Set when user triggers installation | Presence triggers installation |
| `middleware.cn/uninstall` | Compatible soft-uninstall marker | Set by older clients when triggering uninstallation | Presence triggers soft uninstall |
| `middleware.cn/uninstallError` | Uninstall failure reason | Set by the operator when uninstall is blocked by in-use resources | Error message |
| `middleware.cn/suspend-reconcile` | Temporarily suspends child-resource writes | Set by the user when temporarily preventing MID/MO child-resource writes | `true` |
| `middleware.cn/resume-policy` | Recovery policy after a MID pause | Set by the user while `suspend-reconcile` remains present | `merge` / `apply` |
| `middleware.cn/configurationOwnershipPolicy` | Ownership policy when a Configuration resource already has a controller owner | Set on `MiddlewareConfiguration.metadata.annotations` or a resource manifest's `metadata.annotations` within `spec.template` | `managed` (refuse to take ownership) |
| `middleware.cn/configurationDeletePolicy` | Existing Configuration cleanup policy when a MID/MO is deleted | Set on `MiddlewareConfiguration.metadata.annotations` or a resource manifest's `metadata.annotations` within `spec.template` | `delete` / `orphan` |
| `middleware.cn/configurationDisablePolicy` | Cleanup policy after a Configuration no longer renders a resource | Set on `MiddlewareConfiguration.metadata.annotations` or a resource manifest's `metadata.annotations` within `spec.template` | `delete` / `orphan`; without one PVC/PV default to `orphan`, CRDs always use `orphan`, and other Kinds default to `delete` |
| `middleware.cn/configurationOwnerUID` | Owner UID identity marker for lifecycle-managed resources | Written by the controller | - |
| `middleware.cn/configurationUID` | Source Configuration UID identity marker for lifecycle-managed resources | Written by the controller | - |
| `middleware.cn/configurations` | Associated Configuration names | Set during Configuration publishing | `redis-configmap` |
| `middleware.cn/disasterSyncer` | Disaster recovery syncer GVK/Name | Configured by user | `group/version/kind/name` |
| `middleware.cn/dataSyncer` | Data syncer GVK/Name | Configured by user | `group/version/kind/name` |
| `middleware.cn/oppositeClusterId` | Opposite-end cluster ID | Configured by user | - |

> `middleware.cn/suspend-reconcile: "true"` pauses only child-resource writes for that MID/MO: the MID primary CR, Configuration resources, and CR delete self-healing; and the MO Configuration, RBAC, Deployment, and Deployment drift repair. Finalizer cleanup and runtime status synchronization continue. Before changing a MID's actual CR, confirm `.status.conditions[type=ReconcilePaused]=True`, a `.status.reconcilePause.snapshotSecret` reference to a valid Secret in the same namespace, and `ReconcileAdoption` absent or not `False`; do not modify the live primary CR when snapshot capture failed. An MO has no primary-CR snapshot, so confirming `ReconcilePaused=True` is sufficient. Disaster recovery is only one example use case for this general capability.
>
> A MID must explicitly choose `merge` or `apply`; deleting the pause annotation alone keeps protection active. `merge` compares the actual pause-start snapshot referenced by `.status.reconcilePause.snapshotSecret` with the current actual spec, applies only that interval’s changes to current desired state, and persists the result in the Secret named by `.status.reconcileOverridesSecret` with a v1.4.0 mirror in `.spec.reconcileOverrides`. Unchanged defaults, nulls and pre-existing drift are excluded. Observed changed paths use current CR values; unrelated desired inputs remain. Associative lists use API schema keys and atomic values are handled as a whole. Live spec is checked again before writing; further changes trigger recomputation from `previousOverrides`, retaining pre-pause overrides without stale intermediate adoption. Successful writes clear the one-shot pause reference and recovery annotations, then delete the pause Secret. Failed cleanup is retried by the existing collector; MID deletion garbage-collects the owned Secret. Status holds no full spec or previous overrides, and no application snapshot size ceiling is imposed. `apply` explicitly discards paused changes. Identity, schema or snapshot failures keep protection active. Legacy `desiredSpec` snapshots are never treated as actual observations; finish old paused sessions before upgrading.
>
> An adopted live-state difference continues to protect the same field, but a later explicit MID/Baseline desired change at that path takes precedence while unrelated differences from the pause remain. If an upgrade changes the primary CR GVK, name, or namespace, the old override is rejected instead of being applied to a new target; before switching targets, pause the original target, restore adopted fields to their declared MID/Baseline values, then resume with `merge`. Confirm that both `.status.reconcileOverridesSecret` and the legacy mirror have cleared. Clearing only the mirror triggers repair.
>
> Automatic adoption currently covers only the primary live CR `spec` owned by a MID. CUE-only PreActions are replayed only as in-memory render input; direct changes to PreAction definitions, Configuration resources, CR metadata, or MiddlewareOperator resources are not adopted and must be put back into desired configuration separately. `resume-policy` applies only to a MID; resume an MO by removing `suspend-reconcile`, after which ordinary desired-state reconciliation resumes. Any related MID must be paused and resumed separately.
>
> **PreAction boundary:** pause capture reads the actual CR without rendering or executing PreActions. The resume desired-state renderer replays CUE-only PreActions on an in-memory MID copy, so their primary-CR `spec` effects match ordinary primary-CR writes without executing commands, HTTP actions, or Kubernetes writes. Every PreAction step must have nonempty CUE; a step without CUE that requires CMD, HTTP, or another non-CUE operation makes that MID's `resume-policy=merge` fail closed. Make the action pure CUE, make its result explicit MID/Baseline desired state, or choose `apply` only when intentionally overwriting a change made during the pause.
>
> Controller upgrades also remove obsolete instance references from retained Configuration resources of paused instances. The migration updates only ownership metadata.
>
> **Configuration disable lifecycle**: When the owner's next reconcile observes that a Configuration template is empty or its reference was removed, it prunes resources using the resolved policy recorded during a successful render. A resource manifest's `metadata.annotations` within `spec.template` takes precedence over `MiddlewareConfiguration.metadata.annotations`; do not manually put this policy annotation on an existing live resource because the controller does not read it.
> Without an explicit policy, PVC/PV use `orphan`, CRDs use `orphan` regardless of annotation, and every other Kind—including unknown/custom and cluster-scoped resources—uses `delete`. Explicit `delete` / `orphan` can override the PVC/PV default; CRDs are hard-protected during both policy resolution and deletion.
> The controller removes only an inventory entry recorded as `delete` whose resource UID, instance UID and Configuration source markers still match. A same-namespace target must also match the controller owner unless its inventory explicitly records `controllerReferenceRequired: false`. OpenSaola retains resources that have been recreated or transferred to another controller. An older `orphan` entry is not retroactively deleted after upgrade: it must successfully reconcile while still rendering before a later disable can use the new default.
> Editing `MiddlewareConfiguration.spec.template` alone does not trigger MID/MO reconciliation; a MID/MO reference change or another owner event must do so. “No longer referenced” means only that OpenSaola no longer renders the Configuration, not that the controller has analyzed other cluster consumers. This feature-disable path differs from cleanup during MID/MO deletion, which follows `configurationDeletePolicy` / OwnerReference behavior.
> Identity validation rejects writes when a same-name resource has another controller owner; `configurationOwnershipPolicy=managed` remains compatible. A legacy Configuration with a missing owner UID, or a deleted previous owner, can be adopted only when its app/Configuration source matches and there is no ownership conflict. A recreated MCF with the same name remains the same logical source. Current-owner cleanup inventory is established only after a successful adoption; CRDs are always retained. See the [resource intent rules](resource-intent_zh.md).

> When deleting a MID or MO, the controller identifies resources by rendering the identity fields (`apiVersion`, `kind`, `metadata.name`, and `metadata.namespace`). Namespaced resources default to the instance namespace when the field is absent. An explicit namespace that fails to render keeps the finalizer pending for retry. Published inventory identifies the original resource by UID and source, protecting same-name replacements. Without published inventory, cleanup first tries the rendered name. If the name cannot be resolved or the object is absent, it looks for instance and Configuration markers within the resolved scope. A trusted publication record is required when a template generates the entire resource or mutates the inputs to an identity field before that field is rendered and its value cannot be resolved independently. If that record is missing, the controller evaluates the Configuration reference’s `values` and then renders the resource template, in publication order. It skips the Configuration when every YAML document is empty (including whitespace, comments, and empty document separators). If the output contains content or rendering fails, it reports the affected Configuration and keeps the finalizer for retry. A manifest containing only statically identified Kubernetes CRDs is retained.

---

## 5. Controller Reconcile Flow

### 5.1 Middleware Controller

**Watch Resource**: `v1.Middleware` (itself)  
**Predicate Filter**: Ignores Update events where only Status fields changed  

**Pause and resume gate**: The finalizer deletion branch continues to run. With
`middleware.cn/suspend-reconcile: "true"`, a MID reads the primary CR actual `spec`, stores it with
pre-pause overrides in an immutable Secret in the same namespace, and records the reference in
`.status.reconcilePause.snapshotSecret`. While paused, it skips pre-actions, Configuration resources,
primary-CR writes, and Watcher self-healing. Failed capture also keeps `ReconcilePaused=True` and records
`ReconcileAdoption=False`, so the pause condition alone does not mean the snapshot is ready.
Recovery must retain the pause annotation and set `resume-policy=merge` or `apply`; directly deleting the pause
annotation without a valid policy leaves write protection in place.

**Reconcile Main Logic**:

1. **Get Middleware**: Retrieved via `k8s.GetMiddleware`
   - If NotFound: Ignore and exit
   - If other error: Return error

2. **Deferred status update**:
   - Derive State from active publication errors and current-generation step conditions. Ignore the retained `Updating` result. Pending publication can keep State at `Updating`.
   - Call `k8s.UpdateMiddlewareStatus` to update status

3. **Check validation**: Call `middleware.Check`
   - Set Checked Condition to True

4. **ReplacePackage upgrade check**: Call `middleware.ReplacePackage`
   - Check whether `middleware.cn/update` annotation exists
   - Validate the current instance values against the target RJSF form before switching. On rejection, persist `Updating=False`, consume the upgrade request and keep the source package and baseline. Submit a new request after correcting the values.

5. **Generation comparison**:
   - `observedGeneration == 0`: Call `HandleResource(Publish)`
   - `generation > observedGeneration` or a pending upgrade triggers `HandleResource(Update)` even if the baseline name is unchanged.

**HandleResource Call Chain**:
```
HandleResource(Publish/Update/Delete)
    -> TemplateParseWithBaseline  (get Baseline -> deep-merge parameters/configurations/labels/annotations/PreActions -> template rendering)
    -> HandlePreActions           (iterate PreActions, execute PreAction-type ActionBaselines)
    -> handleExtraResource        (get and render MiddlewareConfigurations -> maintain lifecycle inventory and prune disabled resources by policy)
    -> buildCustomResource        (locate CR type via GVK -> conditionally apply a live-state adoption override -> create/update/delete CR -> start Watcher + Synchronizer)
```

### 5.2 MiddlewareBaseline Controller

**Watch Resource**: `v1.MiddlewareBaseline`  
**Predicate**: `GenerationChangedPredicate` (triggers only on Generation changes)

**Reconcile Main Logic**:
1. Get MiddlewareBaseline
2. Call `middlewarebaseline.Check` - Set Checked=True, State=Available, update status

### 5.3 MiddlewareOperator Controller

**Watch Resource**: `v1.MiddlewareOperator` (itself), `appsv1.Deployment` (Owns)  
**Predicate Filter**: Ignores MiddlewareOperator Update events where only Status fields changed; Deployment ownership uses `GenerationChangedPredicate`

> **Note**: MiddlewareOperator keeps annotation and metadata changes in the event stream, so `middleware.cn/update` can still trigger upgrades even though status-only updates are filtered.

**Reconcile Main Logic** (two phases):

**Phase 1 - handleMiddlewareOperator**:
1. Get MiddlewareOperator
   - NotFound: Ignore and exit
2. Deferred status update (same logic as Middleware)
3. Check validation: Verify baseline is not empty
4. ReplacePackage upgrade check
5. Generation comparison -> HandleResource(Publish/Update)

**Phase 2 - handleDeployment**:
1. Get MiddlewareOperator, check for `LabelUpdate` annotation (skip if updating)
2. Get Deployment
   - Success: Call `CompareDeployment` to compare actual vs expected differences, restore if inconsistent
   - Success: Associate to MO via OwnerReference, sync Deployment Status to MO.Status
   - NotFound but ApplyOperator=True: Re-run HandleResource(Publish) to rebuild

**HandleResource Call Chain**:
```
HandleResource(Publish/Update)
    -> TemplateParseWithBaseline  (get OperatorBaseline -> deep-merge Spec -> template-render entire Spec)
    -> HandlePreActions           (execute pre-actions)
    -> handleExtraResource        (publish extra resources - same as Middleware)
    -> handleRBAC                 (generate SA + Role/ClusterRole + RB/CRB)
    -> buildDeployment            (create or update Deployment, set ControllerReference)
HandleResource(Delete)
    -> hydrateDeleteContext -> handleExtraResource -> handleRBAC -> k8s.DeleteDeployment
```

### 5.4 MiddlewareOperatorBaseline Controller

**Watch Resource**: `v1.MiddlewareOperatorBaseline`  
**Predicate**: `GenerationChangedPredicate`

**Reconcile Main Logic**:
1. Get MiddlewareOperatorBaseline
2. Call `middlewareoperatorbaseline.Check`
   - Validate GVKs is not empty
   - Validate each GVK's name/group/version/kind is not empty
   - Validation failure -> State=Unavailable, Checked=False

### 5.5 MiddlewarePackage Controller

**Watch Resource**: `v1.MiddlewarePackage` (itself), `corev1.Secret` (Watches)  
**Secret Filter**: Only processes Secrets with the `middleware.cn/project: OpenSaola` label

**Reconcile Main Logic**:

**HandlePackage**:
1. Get MiddlewarePackage
2. Call `middlewarepackage.Check` - Set Checked=True

### Finalizers

| Key | Purpose | When Set |
|-----|---------|----------|
| `middleware.cn/package-secret-cleanup` | Protects package Secret deletion so the operator can still read Secret.Data while cleaning package resources | Set by `saola uninstall` before deleting the Secret |

**HandleSecret** (triggered by Secret Watch):
1. Get Secret
   - **Exists**:
     - Secret is being deleted and has the `package-secret-cleanup` finalizer: check references -> HandleResource(Delete) -> delete MiddlewarePackage -> remove finalizer
     - Parse package -> create/update MiddlewarePackage
     - Has `install` annotation: Call `activatePackage` to publish definitions, then enable the target and retire older packages after commit
     - Has `uninstall` annotation: compatible soft-uninstall path, check references -> HandleResource(Delete) -> set enabled=false
   - **Does not exist** (delete event):
     - Delete the corresponding MiddlewarePackage

**Package definition publication**

`HandleResource(Publish)` marks the package Secret for installation and delegates to `HandleSecret` and `activatePackage`. All four definition types (MB, MOB, MAB and MCF) use the same write path in `internal/service/middlewarepackage/switch_definitions.go`.

1. `prepareDefinitions` checks ownership, dry-runs creates and updates on the API server, and prepares the undo log.
2. After persisting the journal, the controller calls `writeDefinition` for each object and verifies each UID and content hash.
3. Write and verification failures before commit trigger rollback from the journal. After commit, the controller enables the target and retires old definitions. Cleanup can resume after a restart.

### 5.6 MiddlewareAction Controller

**Watch Resource**: `v1.MiddlewareAction`  
**Predicate**: `GenerationChangedPredicate`

**Reconcile Main Logic**:
1. Read the MiddlewareAction and return if it has reached a terminal state.
2. Read the ActionBaseline and validate step names. An explicit empty list completes successfully.
3. Persist `Updating` before dispatching CUE, CMD or HTTP steps. Record each `STEP-{name}` condition and write the final step together with the terminal Action state.
4. HTTP steps require a final 2xx response. An interrupted execution or unconfirmed HTTP outcome yields `ExecutionOutcomeUnknown` for the operator to verify against the target.

### 5.7 MiddlewareActionBaseline Controller

**Watch Resource**: `v1.MiddlewareActionBaseline`  
**Predicate**: `GenerationChangedPredicate`

**Reconcile Main Logic**:
1. Get MiddlewareActionBaseline
2. Call `middlewareactionbaseline.Check`
   - Require the steps field and accept an empty list
   - Require unique, non-empty step names
   - Optional compile validation for CUE steps

### 5.8 MiddlewareConfiguration Controller

**Watch Resource**: `v1.MiddlewareConfiguration`  
**Predicate**: `GenerationChangedPredicate`

**Reconcile Main Logic**:
1. Get MiddlewareConfiguration
2. Call `middlewareconfiguration.Check` - Set Checked=True, State=Available

---

## 6. Service Layer Details

### 6.1 Service Responsibilities and Core Methods

#### middleware (internal/service/middleware/middleware.go)

| Method | Responsibility |
|--------|---------------|
| `Check` | Validate Middleware, set Checked Condition |
| `ReplacePackage` | Confirm activation and resolve the target baseline before switching labels, baseline and publication record |
| `TemplateParseWithBaseline` | Get Baseline -> deep-merge parameters/configurations/labels/annotations/PreActions -> template-render Parameters, Configurations, ObjectMeta |
| `HandleResource` | Orchestrator: template parsing -> PreActions -> extra resources -> CR |
| `handleExtraResource` | Get and render MiddlewareConfigurations -> maintain rendered-resource inventory; prune only entries whose resolved `configurationDisablePolicy=delete` was previously recorded (CRDs are hard-protected) |
| `buildCustomResource` | Locate CR type via GVK -> conditionally apply `reconcileOverrides` -> create/update CR -> start Watcher + Synchronizer |

Legacy validation checks required keys recursively. Its `NecessaryIgnore` list contains only `repository`. For [RJSF forms](opensaola-packaging_en.md#defining-an-instance-form-with-rjsf), the original `required` lists serve only the frontend. The controller works on a separate schema copy and requires every declared business field at each level, including a hidden `repository`. Only the `schema` and `uiSchema` descriptors are exempt. Upgrade preflight uses the same rules.

The controller reports JSON Schema errors during `config-validation` before rendering. Input errors point to a value such as `spec.necessary.resource.master.volumes[0].storageClass`. Definition errors identify the `MiddlewareBaseline` and the affected field. Deletion skips validation and keeps form definitions out of the instance values used for cleanup.

#### middlewarebaseline (internal/service/middlewarebaseline/)

| Method | Responsibility |
|--------|---------------|
| `Check` | Validate and update status |
| `Get` | Get from cluster, or get from package and cache (`sync.Map`) |

#### middlewareoperator (internal/service/middlewareoperator/)

| Method | Responsibility |
|--------|---------------|
| `Check` | Validate baseline is not empty |
| `ReplacePackage` | Select the target Operator baseline, keep `globe` and `preActions`, and clear deployment, permission and configuration overrides |
| `TemplateParseWithBaseline` | Get OperatorBaseline -> merge entire Spec -> render -> HandlePreActions |
| `HandleResource` | Orchestrator: template parsing -> PreActions -> extra resources -> RBAC -> Deployment |
| `handleRBAC` | Iterate permissions -> generate SA + Role/ClusterRole + RoleBinding/ClusterRoleBinding |
| `buildDeployment` | Deserialize Deployment -> set name/namespace/labels/ownerRef -> create or update |
| `CompareDeployment` | Compare actual Deployment with expected, restore if inconsistent |

#### middlewarepackage (internal/service/middlewarepackage/)

| Method | Responsibility |
|--------|---------------|
| `Check` | Validate and update status |
| `HandleSecret` | Handle Secret events: create MiddlewarePackage -> execute install/uninstall based on annotations |
| `HandleResource` | Request package activation or clean up definitions owned by the package |

#### middlewareaction (internal/service/middlewareaction/)

| Method | Responsibility |
|--------|---------------|
| `Check` | Validate |
| `Execute` | Get ActionBaseline -> execute CUE/CMD/HTTP steps sequentially |
| `HandlePreActions` | Iterate pre-actions -> get ActionBaseline (must be PreAction type) -> ExecutePreAction |
| `ExecutePreAction` | Execute CUE step mapping and apply (modifies the passed-in unstructured object) |
| `executeCue` | Execute CUE steps (KubectlGet/KubectlExec/KubectlEdit) |
| `executeCmd` | Execute CMD steps (runs commands via `sh -c`) |
| `executeHTTP` | Execute HTTP steps (supports custom method/url/header/body) |
| `TemplateParseWithBaseline` | Template-render the CUE/CMD/HTTP fields of Steps |

**Step Type Constants**:
- `KubectlGet` - Get K8s resource
- `KubectlExec` - Execute command in a Pod container
- `KubectlEdit` - Edit/create K8s resource
  For a missing target, an explicit resource field in `output`, such as `data`, `stringData`, or `spec`, triggers a create request. Empty output with no other changes is a no-op. Edits limited to labels, annotations, or status require an existing target.

#### middlewareconfiguration (internal/service/middlewareconfiguration/)

| Method | Responsibility |
|--------|---------------|
| `Check` | Validate and update status |
| `Get` | Get from cluster, or get from package and cache |
| `GetTemplateParsedMiddlewareConfigurations` | Get and render all Configuration templates |
| `Handle` | Parse rendered template into unstructured -> determine if Namespaced -> set labels/annotations/ownerRef -> create/update/delete |

#### packages (internal/service/packages/)

| Method | Responsibility |
|--------|---------------|
| `Get` | Read from Secret -> zstd decompress -> tar parse -> read metadata.yaml |
| `List` | List all packages (filter Secrets by labels) |
| `GetMetadata` | Get package metadata |
| `GetConfigurations` | Get all MiddlewareConfigurations from package |
| `GetMiddlewareBaselines` | Get all MiddlewareBaselines from package |
| `GetMiddlewareOperatorBaselines` | Get all MiddlewareOperatorBaselines from package |
| `GetMiddlewareActionBaselines` | Get all MiddlewareActionBaselines from package |
| `Compress` | zstd compression |
| `DeCompress` | zstd decompression |

**Package Format**: Secret.Data["package"] -> zstd compressed -> tar archive
- `metadata.yaml` - Package metadata
- `crds/` - CRD definition files
- `baselines/` - Baseline YAML files
- `configurations/` - Configuration YAML files
- `actions/` - Action YAML files

#### customresource (internal/service/customresource/)

| Method | Responsibility |
|--------|---------------|
| `HandleGvk` | Get GVK from Middleware -> Baseline -> OperatorBaseline |
| `GetNeedPublishCustomResource` | Build the CR (unstructured) to be published |
| `RestoreIfIllegalUpdate` | Check for kubectl modifications and revert (determined via managedFields) |

#### status (internal/service/status/)

`condition.go` provides general condition helpers. In `upgrade.go`, `BeginUpgrade`, `SetUpdating` and `FailUpgrade` maintain the target version, progress and cause of failure in `Updating` for both MID and MO.

| Method | Responsibility |
|--------|---------------|
| `GetCondition` | Get a Condition of the specified type from the Conditions list; initialize if not present |
| `Condition.Failed` | Set Condition to False + corresponding failure Reason |
| `Condition.Success` | Set Condition to True + corresponding success Reason, Message=`Succeeded` |
| `Condition.SuccessWithMsg` | Set Condition to True + custom Message |
| `ConditionInit` | Create initial Condition (Status=Unknown, Reason=Initing) |

#### consts (internal/service/consts/)

Defines all constants:
- `HandleAction`: `publish` / `delete` / `update`
- Label and Annotation key constants
- Error variables: `SameTypeMiddlewareExists`, `SameTypeMiddlewareOperatorExists`

---

## 7. Watcher / Syncer Mechanism

### 7.1 CR Watcher (internal/service/watcher/customresource.go)

**CustomResourceWatcher Structure**:
- `GVK` - Resource type being watched
- `Namespace` - Namespace
- `StopChan` - Stop channel
- `Counter` - Reference count (number of Middleware instances with the same GVK+Namespace)

**Workflow**:

1. **At startup**: `StartCRWatcher` is started as a goroutine in main.go
   - Wait for cache sync
   - List all Middleware instances
   - For each Middleware, resolve GVK -> start Informer + Synchronizer
   - Reuse Watcher for the same GVK+Namespace (Counter++)

2. **At runtime**: Started in `buildCustomResource` each time a Middleware publishes a CR
   - If Watcher does not exist: Create new Watcher -> start Informer
   - If Watcher already exists: Calibrate Counter

3. **Event Handling** (`NewResourceEventHandlerFuncs`):
   - **AddFunc**: Log
   - **UpdateFunc**: Log, compare ResourceVersion
   - **DeleteFunc**: Check whether the OwnerReference's Middleware exists
     - Does not exist: Close Watcher + Synchronizer
     - Exists and the MID is not under write protection: Automatically rebuild the CR (clear ResourceVersion and Create)
     - Exists but the MID is paused, or was directly unpaused without a valid recovery policy: Do not rebuild

4. **Shutdown**: `CloseCRWatcher`
   - Counter == 1: close(StopChan) -> remove from Map
   - Counter > 1: Counter--

### 7.2 Synchronizer

`SyncCustomResourceV2` computes `Middleware.status.customResources` on startup. Seven informers share a namespace cache. Each MID groups subsequent notifications into a debounce window (200 ms by default).

- Pod, Deployment and ReplicaSet events notify the affected MIDs when their dependencies can be resolved. The resource may itself be a primary CR or may belong to a MID or its primary CR. Pod and Deployment labels can also identify MIDs. ReplicaSets are matched through the owner UID of their Deployment, and Pods can follow the same chain.
- MIDs that name the resource in a disaster or data sync annotation are notified too. Updates notify the union of the old and new recipients. Deletes use the object carried by the event. Routing uses the local cache. Unresolved ownership, a conflicting UID, or an unavailable cache or registration causes a namespace-wide notification.
- StatefulSet, DaemonSet, Service and PVC events also notify the entire namespace, as does the initial cache sync. Each notified MID runs its normal status calculation.

**Sync Contents**:
1. Get CR status -> deserialize into CustomResources
2. Extract Phase (from `phase` or `state` field)
3. Extract Replicas (from `replicas` or `size` field)
4. Extract Reason
5. Collect associated resources (via OwnerReference and Label matching):
   - StatefulSet, Deployment, DaemonSet, Pod, Service, PVC
6. Sync disaster recovery info (if `disasterSyncer` / `dataSyncer` annotations exist)
7. Process Conditions (extracted from CR status using multiple keys: conditions, sentinelConditions, proxyConditions, etc.)
8. Sort all Include lists (by Name)
9. Compare using DeepEqual to detect changes; update only when changes are found

**Label Matching Logic**: Uses the `GeneralLabelKeys` list to match associated resources:
- `cluster-name`, `app`, `middleware.cn/app`, `esname`, `middleware_expose_middlewarename`, `app.kubernetes.io/instance`

**Stop Mechanism**: Managed via `SyncCustomResourceStopChanMap`; the corresponding stop channel is closed when the CR is deleted

---

## 8. Upgrade Trigger Mechanism

### 8.1 Trigger Methods

Add the following to the **Annotations** of a Middleware or MiddlewareOperator:
- `middleware.cn/update: <target package version>` takes the `version` in the package’s `metadata.yaml`.
- `middleware.cn/baseline: <target baseline name>` is optional and defaults to the current `spec.baseline`.

### 8.2 Upgrade Flow (Using Middleware as an Example)

1. A fresh request starts with `Unknown / Initing`. A package still being installed yields `Unknown / PackageNotReady`. If installation is rejected, the controller persists `False / UpdatingFailed` before clearing the request. The previous version can remain available.
2. Once the package is ready, the controller writes the `middleware.cn/packagename` and `middleware.cn/packageversion` labels and `spec.baseline` together. It replaces the request annotations with `middleware.cn/pending-upgrade`. This record includes the source version and selected target. Older records can lack the source version.
3. Publication normally shows `Unknown / PublishingResources`. MID runs PreActions and publishes Configuration resources and the primary resource. MO publishes the required Configuration resources, RBAC and Deployment. Only confirmed publication produces `True / UpdatingSuccess`. Check application readiness separately.
4. Publication failure sets `False / UpdatingFailed` with the target and cause in `message`. With a publication record, work can resume in the same generation, including after a controller restart. The error can remain visible during retries. Success updates the same condition.

**MID fields.** The switch patches only `spec.baseline` within `spec`. It preserves the declared `necessary`, `parameters`, `operatorBaseline`, `preActions` and `configurations`. Rendering against the target baseline can change effective settings. The controller manages `spec.reconcileOverrides` under the [pause and resume rules](reconcile-suspension.md).

**Reading the result.** Ordinary reconciliation and parameter changes preserve the latest outcome. The condition’s `observedGeneration` records the generation observed at that point. An annotation-only update can keep the same generation. `lastTransitionTime` changes only when the condition status changes. Neither uniquely identifies an upgrade. See [Upgrade results](upgrade-guide.md#upgrade-results).

### 8.3 MiddlewareOperator Upgrade Special Handling

The MO switches to the target `spec.baseline` and carries over only `globe` and `preActions`. It clears instance overrides for `permissionScope`, `permissions`, `deployment` and `configurations`. Subsequent rendering uses the target baseline. For example, removing `deployment` also removes an explicit `spec.deployment.spec.minReadySeconds`. Record required overrides before upgrading, review the target baseline and reapply them as needed.

---

## 9. Deletion Flow and Finalizer

### 9.1 Middleware Deletion

When a MID has a deletion timestamp, the controller reads its package and baseline references from the live object. It consults the cache only for missing legacy fields.

1. Clean up Configuration resources using the publication inventory or legacy resource markers. Verify ownership before deleting the primary CR.
2. Keep the finalizer and retry if reading or cleaning up resources fails. Missing success conditions alone do not prove that no children exist. Cleanup can be skipped only when required identity fields or the baseline are missing before cleanup begins and there is no evidence of attempted publication or writes.
3. Remove the finalizer and evict the cache entry after cleanup.

### 9.2 MiddlewareOperator Deletion

1. Verify RBAC ownership against the current MO. Mark verified legacy ClusterRoles and ClusterRoleBindings with `middleware.cn/operator-uid` before cleanup so a retry can identify them after a partial deletion.
2. Clean up Configuration resources, then delete owned roles, bindings and service accounts using UID and resource version preconditions. Delete the primary Deployment last. An absent target counts as already removed.
3. RBAC read, marking or deletion failures emit `RBACCleanupFailed`. These and other cleanup failures retain the finalizer for retry. Preserve foreign objects with an `RBACResourcePreserved` event and objects with insufficient ownership evidence with an `RBACOwnershipUnknown` warning.
4. Remove the finalizer and evict the cache entry after cleanup. The completion event is `DeletedWithPreservedRBAC` if any RBAC objects were intentionally preserved.

### 9.3 MiddlewarePackage Uninstallation

Triggered by deleting a Secret that has the `middleware.cn/package-secret-cleanup` finalizer:
1. Check whether any Middleware / MiddlewareOperator still references the package via `middleware.cn/packagename`
   - If references exist: write `middleware.cn/uninstallError`, keep the finalizer, and do not clean resources; after references are deleted, a later retry continues cleanup
2. Call `HandleResource(Delete)`
   - Delete all MiddlewareBaselines
   - Delete all MiddlewareOperatorBaselines
   - Delete all MiddlewareActionBaselines
   - Delete all MiddlewareConfigurations
3. Delete the corresponding MiddlewarePackage
4. Remove the `middleware.cn/package-secret-cleanup` finalizer from the Secret so Kubernetes completes Secret deletion

### 9.4 Secret Deletion

When a Secret is deleted:
1. Delete the corresponding MiddlewarePackage

### 9.5 Accidental CR Deletion

When a CR watched by a Watcher is deleted:
1. Check whether the OwnerReference's Middleware exists
2. If it exists and the MID is not under write protection: Automatically rebuild the CR (clear ResourceVersion and re-Create)
3. If the MID is paused, or was directly unpaused without a valid recovery policy: Leave the CR deleted until an explicit recovery
4. If it does not exist: Close the Watcher and Synchronizer

### 9.6 Finalizer

The current codebase uses these Finalizers:
- `middleware.cn/middleware-cleanup`: before deleting a Middleware, resolve deletion context, clean managed Configuration resources and the primary CR, then remove the Finalizer.
- `middleware.cn/middlewareoperator-cleanup`: before deleting a MiddlewareOperator, clean managed Configuration resources, RBAC, and Deployment, then remove the Finalizer.
- `middleware.cn/package-secret-cleanup`: complete real package uninstallation before removing the Finalizer from a Package Secret.

A reconciliation pause only stops ordinary child-resource writes; it does not block these deletion-cleanup flows.

---

## 10. Utility Packages (pkg/tools)

### 10.1 Template Rendering (template.go)

#### Quoter Interface

All CRDs that require template rendering implement this interface:

```go
type Quoter interface {
    GetName() string
    GetNamespace() string
    GetLabels() map[string]string
    GetConfigurations() []v1.Configuration
    GetAnnotations() map[string]string
    GetUnified() *runtime.RawExtension
    GetPreActions() []v1.PreAction
    GetMiddlewareName() string
}
```

#### TemplateValues (Template Variables)

| Field | Source | Description |
|-------|--------|-------------|
| `.Globe` | Quoter.GetUnified() + required fields | Global variables (Name, Namespace, Labels, Annotations, PackageName, MiddlewareName) |
| `.Necessary` | Quoter.GetUnified() | Required parameters |
| `.Values` | Configuration.Values | Configuration values |
| `.Step` | Context("step") | Step output (for data passing between Action steps) |
| `.Capabilities.KubeVersion` | K8s ServerVersion | K8s version info (Version, Major, Minor, GitVersion) |
| `.Parameters` | Rendered Parameters | Parameters (set during TemplateParseWithBaseline) |

#### Template Functions (funcs.go)

Based on the Sprig function library, with additional functions:
- `toToml` - Convert to TOML
- `toYaml` / `fromYaml` / `fromYamlArray` - YAML conversion
- `toJson` / `fromJson` / `fromJsonArray` - JSON conversion
- `toCue` - Convert to CUE format (supports recursive conversion of map/slice/string/bool/int/float/null)

Security-sensitive functions removed: `env`, `expandenv`

#### YAML Go Template Processing (yaml.go - ProcessYAMLGoTemp)

Handles the issue of Go Template syntax being wrapped in quotes after YAML serialization:
- `key: '{{...}}'` -> `key: {{...}}` (remove single quotes)
- `key: "{{...}}"` -> `key: {{...}}` (remove double quotes)
- `key: '"{{...}}"'` -> `key: '{{...}}'` (remove outer single quotes and inner double quotes)
- `key: "'{{...}}'"` -> `key: "{{...}}"` (remove outer double quotes and inner single quotes)

### 10.2 CUE Processing (cue.go)

`ParseAndAddCueFile(bi, fieldName, content)` - Parse CUE content and add to build.Instance

### 10.3 TAR Operations (tar.go)

```go
type TarInfo struct {
    Name  string
    Files map[string][]byte  // key: file path (top-level directory stripped), value: file content
}
```

- `ReadTarInfo(data)` - Read all files in a tar archive
- `TarInfo.ReadFile(name)` - Find file by name (fuzzy matching using strings.Contains)

### 10.4 JSON/Map Utilities (json.go)

#### StructMerge (Deep Merge)

Supports two modes:
- `StructMergeMapType` - Map deep merge
- `StructMergeArrayType` - Array merge

**Map Merge Rules**:
- Recursively merge nested maps
- Recursively merge nested arrays
- Other types: new overwrites old

**Array Merge Rules**:
- If elements are maps: Match by `ArrayStructKey` (`["name", "serviceAccountName"]`)
  - Matching element found: Recursively merge
  - No matching element found: Append
  - No structured key: Merge by index
- Other types: Directly replace old with new

#### CompareJson

Compares only keys that exist in old; supports sorting struct arrays by name before comparison

#### ExtractJsonKey

Flattens nested JSON into a flat map with `key.subkey.index` format

### 10.5 Other Utilities

- **gvk.go**: GVK <-> String conversion (format `group/version/kind`)
- **array.go**: `IsExistInStringSlice` - String slice search
- **map.go**: `JsonToMap` - JSON bytes -> map

---

## 11. K8s Operations Wrapper (internal/k8s)

### 11.1 Client Factory (kubeclient/client.go)

| Method | Return Type | Purpose |
|--------|------------|---------|
| `GetDynClient` | `*dynamic.DynamicClient` | Dynamic client (used by Informer) |
| `GetApiextensionsv1Client` | `*apiextclientset.Clientset` | CRD operations client |
| `GetClientSet` | `*kubernetes.Clientset` | Standard clientset (used for Pod exec) |
| `GetDiscoveryClient` | `*discovery.DiscoveryClient` | Resource discovery client |

### 11.2 CRD Resource CRUD

The four cluster-scoped definitions share reads and validation status writes in `definition.go`. The first read uses the client. After an update conflict, retries prefer the API reader for a fresh resource version. Each service retains its own validation rules.

| Resource | File | Scope | Cache | Status Update |
|----------|------|-------|-------|---------------|
| Middleware | middleware.go | Namespaced | `MiddlewareCache` (sync.Map) | RetryOnConflict + DeepEqual skip |
| MiddlewareOperator | middlewareoperator.go | Namespaced | `MiddlewareOperatorCache` | RetryOnConflict + DeepEqual skip |
| MiddlewareBaseline | definition.go | Cluster | None | RetryOnConflict |
| MiddlewareOperatorBaseline | definition.go | Cluster | None | RetryOnConflict |
| MiddlewarePackage | middlewarepackage.go | Cluster | `MiddlewarePackageCache` | RetryOnConflict |
| MiddlewareAction | middlewareaction.go | Namespaced | None | RetryOnConflict |
| MiddlewareActionBaseline | definition.go | Cluster | None | RetryOnConflict |
| MiddlewareConfiguration | definition.go | Cluster | None | RetryOnConflict |

### 11.3 Native Resource Operations

| File | Resource | Operations |
|------|----------|-----------|
| deployment.go | Deployment | Create, CreateOrPatch, Patch, Get, Delete, ReconcileDeploymentSpec |
| secret.go | Secret | Update, Get, GetList |
| rbac.go | ServiceAccount, Role, ClusterRole, RoleBinding, ClusterRoleBinding | Create, CreateOrUpdate, Update, Get, Delete |
| customresource.go | Unstructured | Get, List, Delete |
| sts.go | StatefulSet | DeriveStatefulSetPhase |
| daemonsets.go | DaemonSet | DeriveDaemonSetPhase |

The synchronizer lists workloads, Pods, Services and PVCs from the namespace cache in `internal/service/synchronizer/resource_cache_informer.go`.

### 11.4 Informer (informer.go)

`NewInformerOptUnit` - Create and run an Informer:
- Uses DynamicClient's ListWatch
- 30-second resync
- Custom Indexer: apiVersion, kind
- Automatic panic recovery and restart
- Converts GVK to GVR via `GetGroupVersionResource`

### 11.5 Patch Utilities (patch.go)

Supports three Patch types:
- `JSONPatchType` - JSON Patch
- `MergePatchType` - JSON Merge Patch
- `StrategicMergePatchType` - Strategic Merge Patch

Provides `CreatePatch`, `ApplyPatch`, `ValidatePatch` methods

### 11.6 Pod Exec (execute_cue.go)

`execCueCommand` in `internal/service/middlewareaction/execute_cue.go` runs commands in a Pod container over SPDY.

---

## 12. Key Design Decisions

| Decision | Rationale |
|----------|-----------|
| Use sync.Map to cache Baseline/Configuration/OperatorBaseline/ActionBaseline | Avoid frequent decompression reads from Secrets; paired with periodic cleanup (cache_cleanup_interval, default 1800 seconds) |
| Get object from Cache when Middleware is deleted | Deleted objects cannot be retrieved from the API Server; cache is needed for resource cleanup |
| Middleware and MiddlewareOperator controllers use Predicate to filter Status updates | Prevents Status updates from triggering infinite Reconcile loops while preserving spec, metadata, and annotation changes |
| One-time execution semantics for MiddlewareAction (terminal Actions are never replayed) | Actions are operations, not declarative state; they should not be re-executed after completion |
| Automatically rebuild CR when deleted | Protects middleware instances from accidental deletion; implemented via Watcher DeleteFunc |
| MiddlewareOperator compares Deployment differences and restores | Prevents Deployments from being externally modified (e.g., kubectl edit); ensures consistency with the declared Spec |
| Use sync.Mutex locking during upgrades | Prevents race conditions from concurrent upgrades |
| Disable other enabled packages of the same component during MiddlewarePackage installation | Ensures only one active version per middleware type |
| Delete Configuration resources in reverse order | Avoids dependency issues (earlier resources may be depended on by later ones) |
| Roll back already-published resources on HandleResource Publish failure | Maintains transactional consistency, prevents partial resource remnants |
| Use Go Template + Sprig + custom functions | Compatible with Helm template syntax, reducing learning curve |
| Use CUE language for field mapping and resource orchestration | CUE provides stronger type constraints and data validation capabilities |
| Secret as package storage medium | Leverages K8s native storage without additional storage components; zstd compression reduces size |
| OwnerReference cascading deletion | Leverages K8s GC for automatic child resource cleanup, reducing manual cleanup code |
| Status updates use RetryOnConflict | Handles concurrent update conflicts, ensures eventual consistency |
| Middleware/MO status updates use DeepEqual skip | Reduces unnecessary API calls |
| MiddlewareAction periodic cleanup (checked every 600 seconds) | Cleans up expired Actions older than cache_cleanup_interval |
