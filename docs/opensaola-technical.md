[English](opensaola-technical_en.md) | **中文**

# OpenSaola 技术文档

## 目录

- [1. 架构概览](#1-架构概览)
  - [1.1 设计理念](#11-设计理念)
  - [1.2 整体架构图（文字描述）](#12-整体架构图文字描述)
  - [1.3 CRD 资源关系](#13-crd-资源关系)
  - [1.4 与 dataservice-baseline / saola-cli 的交互边界](#14-与-dataservice-baseline--saola-cli-的交互边界)
- [2. CRD 完整字段参考](#2-crd-完整字段参考)
  - [2.1 公共类型（Common Types）](#21-公共类型common-types)
  - [2.2 Middleware](#22-middleware)
  - [2.3 MiddlewareBaseline](#23-middlewarebaseline)
  - [2.4 MiddlewareOperator](#24-middlewareoperator)
  - [2.5 MiddlewareOperatorBaseline](#25-middlewareoperatorbaseline)
  - [2.6 MiddlewarePackage](#26-middlewarepackage)
  - [2.7 MiddlewareAction](#27-middlewareaction)
  - [2.8 MiddlewareActionBaseline](#28-middlewareactionbaseline)
  - [2.9 MiddlewareConfiguration](#29-middlewareconfiguration)
- [3. 状态机与状态流转](#3-状态机与状态流转)
  - [3.1 Phase/State 枚举值](#31-phasestate-枚举值)
  - [3.2 状态流转图](#32-状态流转图)
  - [3.3 Condition 类型](#33-condition-类型)
  - [3.4 状态变更触发条件](#34-状态变更触发条件)
- [4. Labels 与 Annotations 约定](#4-labels-与-annotations-约定)
- [5. 控制器 Reconcile 流程](#5-控制器-reconcile-流程)
  - [5.1 Middleware Controller](#51-middleware-controller)
  - [5.2 MiddlewareBaseline Controller](#52-middlewarebaseline-controller)
  - [5.3 MiddlewareOperator Controller](#53-middlewareoperator-controller)
  - [5.4 MiddlewareOperatorBaseline Controller](#54-middlewareoperatorbaseline-controller)
  - [5.5 MiddlewarePackage Controller](#55-middlewarepackage-controller)
  - [5.6 MiddlewareAction Controller](#56-middlewareaction-controller)
  - [5.7 MiddlewareActionBaseline Controller](#57-middlewareactionbaseline-controller)
  - [5.8 MiddlewareConfiguration Controller](#58-middlewareconfiguration-controller)
- [6. 服务层详解](#6-服务层详解)
  - [6.1 各 service 的职责和核心方法](#61-各-service-的职责和核心方法)
- [7. Watcher / Syncer 机制](#7-watcher--syncer-机制)
  - [7.1 CR Watcher](#71-cr-watcherinternalservicewatchercustomresourcego)
  - [7.2 Synchronizer](#72-synchronizer)
- [8. 升级触发机制](#8-升级触发机制)
  - [8.1 触发方式](#81-触发方式)
  - [8.2 升级流程（以 Middleware 为例）](#82-升级流程以-middleware-为例)
  - [8.3 MiddlewareOperator 升级特殊处理](#83-middlewareoperator-升级特殊处理)
- [9. 删除流程与 Finalizer](#9-删除流程与-finalizer)
  - [9.1 Middleware 删除](#91-middleware-删除)
  - [9.2 MiddlewareOperator 删除](#92-middlewareoperator-删除)
  - [9.3 MiddlewarePackage 卸载](#93-middlewarepackage-卸载)
  - [9.4 Secret 删除](#94-secret-删除)
  - [9.5 CR 被误删](#95-cr-被误删)
  - [9.6 Finalizer](#96-finalizer)
- [10. 工具包（pkg/tools）](#10-工具包pkgtools)
  - [10.1 模板渲染（template.go）](#101-模板渲染templatego)
  - [10.2 CUE 处理（cue.go）](#102-cue-处理cuego)
  - [10.3 TAR 操作（tar.go）](#103-tar-操作targo)
  - [10.4 JSON/Map 工具（json.go）](#104-jsonmap-工具jsongo)
  - [10.5 其他工具](#105-其他工具)
- [11. K8s 操作封装（internal/k8s）](#11-k8s-操作封装internalk8s)
  - [11.1 Client 工厂（kubeclient/client.go）](#111-client-工厂kubeclientclientgo)
  - [11.2 CRD 资源 CRUD](#112-crd-资源-crud)
  - [11.3 原生资源操作](#113-原生资源操作)
  - [11.4 Informer（informer.go）](#114-informerinformergo)
  - [11.5 Patch 工具（patch.go）](#115-patch-工具patchgo)
  - [11.6 Pod Exec（execute_cue.go）](#116-pod-execexecute_cuego)
- [12. 关键设计决策](#12-关键设计决策)

---

## 1. 架构概览

### 1.1 设计理念

OpenSaola 是一个基于 Kubernetes Operator 模式构建的中间件全生命周期管理平台。其核心设计理念包括：

- **声明式管理**：通过 CRD 声明中间件的期望状态，由 Operator 驱动实际状态向期望状态收敛
- **包驱动发布**：中间件能力以 Package（包）形式打包分发，包内包含 Baseline（基线模板）、Configuration（配置模板）、Action（操作定义）等
- **模板与合并**：支持 Go Template 渲染和结构化深度合并（StructMerge），实现基线与用户自定义参数的叠加
- **CUE 编排**：集成 CUE 语言进行字段映射和资源编排，支持复杂的声明式操作
- **多层抽象**：Baseline（集群级模板） -> Operator/Middleware（命名空间级实例），实现关注点分离

API Group: `middleware.cn`，Version: `v1`

### 1.2 整体架构图（文字描述）

```
                     +-----------------+
                     |   saola-cli     |   （CLI 工具：打包、上传包到 Secret）
                     +--------+--------+
                              |
                              v
                 +------------+------------+
                 |   K8s Secret（Package）  |   （zstd 压缩 + tar 归档）
                 +------------+------------+
                              |
                              v
              +---------------+---------------+
              |  MiddlewarePackage Controller  |  （监听 Secret，解析包，发布 Baseline/Configuration 等）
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
   | (CR 实例)     |      | + RBAC       |      | 执行引擎     |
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
   | Synchronizer |  （按资源事件同步 CR 状态到 Middleware.Status.CustomResources）
   +-------------+
```

### 1.3 CRD 资源关系

```
MiddlewarePackage (Cluster)  -- 拥有 -->  MiddlewareBaseline (Cluster)
                             -- 拥有 -->  MiddlewareOperatorBaseline (Cluster)
                             -- 拥有 -->  MiddlewareActionBaseline (Cluster)
                             -- 拥有 -->  MiddlewareConfiguration (Cluster)

MiddlewareOperator (Namespaced) -- 引用 --> MiddlewareOperatorBaseline
                                -- 生成 --> Deployment, ServiceAccount, Role/ClusterRole, RoleBinding/ClusterRoleBinding

Middleware (Namespaced) -- 引用 --> MiddlewareBaseline
                        -- 引用 --> MiddlewareOperatorBaseline（通过 OperatorBaseline 字段间接引用）
                        -- 生成 --> CustomResource（由 Operator 管理的 CR）
                        -- 触发 --> MiddlewareAction（PreActions）

MiddlewareAction (Namespaced) -- 引用 --> MiddlewareActionBaseline
```

### 1.4 与 dataservice-baseline / saola-cli 的交互边界

- **saola-cli**：负责将中间件能力打包为 tar + zstd 格式，上传到 K8s Secret（存储在 `data_namespace`，代码默认值为 `default`，但实际部署环境可通过配置文件 `config.yaml` 的 `data_namespace` 字段覆盖此值；saola-cli 默认使用 `middleware-operator` 命名空间）。Secret 需要包含 `middleware.cn/project: OpenSaola` 标签
- **dataservice-baseline**：提供 40+ 中间件的 CUE/Go 模板、基线定义、Action 定义。这些内容被 saola-cli 打包后上传
- **OpenSaola**：监听带有 `middleware.cn/project: OpenSaola` 标签的 Secret，自动解析包内容并发布 CRD 资源实例（Baseline、Configuration 等）

---

## 2. CRD 完整字段参考

### 2.1 公共类型（Common Types）

#### Permission 权限

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| serviceAccountName | string | 否 | `""` | ServiceAccount 名称 | 同时用作 Role/ClusterRole 和 RoleBinding/ClusterRoleBinding 的名称 |
| rules | []rbacv1.PolicyRule | 否 | nil | RBAC 规则列表 | 标准 K8s PolicyRule 格式 |

#### OperatorBaseline 关联上架模板

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| name | string | 否 | `""` | MiddlewareOperatorBaseline 的名称 | 用于关联 Operator 模板 |
| gvkName | string | 否 | `""` | GVK 名称，用于定位要发布的 CR 类型 | 必须在 OperatorBaseline.Spec.GVKs 中存在匹配项 |

#### Configuration 配置引用

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| name | string | 否 | `""` | MiddlewareConfiguration 的名称 | 必须在包中存在对应的 Configuration |
| values | runtime.RawExtension | 否 | nil | 配置值，JSON 格式 | 支持 Go Template 渲染 |

#### PreAction 前置操作

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| name | string | 否 | `""` | Action 名称，对应 MiddlewareActionBaseline 名称 | 必须是 BaselineType=PreAction 的 ActionBaseline |
| fixed | bool | 否 | false | 是否固定（不可被覆盖） | true 时跳过合并（见下方边界说明） |

> **fixed=true PreAction 合并边界说明**：fixed=true 的 baseline PreAction 不接受用户覆盖，其参数始终使用 baseline 中定义的值。用户在 `Middleware.spec.preActions` 中定义的同名条目将被忽略。用户无法添加 baseline 中未声明的 PreAction。
| exposed | bool | 否 | false | 是否暴露 | - |
| parameters | runtime.RawExtension | 否 | nil | 前置操作参数 | JSON 格式 |

#### Globe 全局配置

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| repository | string | 否 | `""` | 镜像仓库地址 | - |

#### State 状态枚举

| 值 | 说明 |
|----|------|
| `Available` | 可用 |
| `Unavailable` | 不可用 |
| `Updating` | 更新中 |

#### Phase 阶段枚举

| 值 | 说明 |
|----|------|
| `""` (空) | 未知/初始 |
| `Checking` | 校验中 |
| `Checked` | 校验完成 |
| `Running` | 运行中 |
| `Failed` | 失败 |
| `UpdatingCustomResources` | 更新 CR 中 |
| `BuildingRBAC` | 构建 RBAC 中 |
| `BuildingDeployment` | 构建 Deployment 中 |
| `Finished` | 完成 |
| `MappingFields` | 映射字段中 |
| `Executing` | 执行中 |

#### PermissionScope 权限作用域枚举

| 值 | 说明 |
|----|------|
| `Unknown` | 未知 |
| `Cluster` | 集群级（生成 ClusterRole + ClusterRoleBinding） |
| `Namespace` | 命名空间级（生成 Role + RoleBinding） |

#### ConfigurationType 配置类型枚举

| 值 | 说明 |
|----|------|
| `""` (空) | 未知 |
| `configmap` | ConfigMap |
| `serviceAccount` | ServiceAccount |
| `role` | Role |
| `roleBinding` | RoleBinding |
| `clusterRole` | ClusterRole |
| `clusterRoleBinding` | ClusterRoleBinding |
| `customResource` | 自定义资源 |
| `customResourceBaseline` | 自定义资源基线 |

#### BaselineType 基线类型枚举

| 值 | 说明 |
|----|------|
| `PreAction` | 前置操作（在资源发布前执行） |
| `NormalAction` | 普通操作（由用户主动触发） |

> **关于 OpsAction**：`OpsAction` 并非源码中显式定义的 `BaselineType` 常量（源码仅定义了 `WorkflowPreAction = "PreAction"` 和 `WorkflowNormalAction = "NormalAction"`），但实际 YAML 文件中广泛使用了此值（如 `restart.yaml` 中 `baselineType: "OpsAction"`）。控制器通过 `BaselineType != PreAction` 的排除逻辑判断是否执行，因此 `OpsAction` 行为等同于 `NormalAction`，可以正常工作。

#### Condition Type 常量

| 常量 | 说明 |
|------|------|
| `Checked` | 校验条件 |
| `BuildPreResource` | 构建前置资源 |
| `BuildExtraResource` | 构建额外资源 |
| `ApplyRBAC` | 应用 RBAC |
| `ApplyOperator` | 应用 Operator（Deployment） |
| `ApplyCluster` | 应用 CR |
| `MapCueFields` | 映射 CUE 字段 |
| `ExecuteAction` | 执行 Action |
| `ExecuteCue` | 执行 CUE |
| `ExecuteCmd` | 执行命令 |
| `ExecuteHttp` | 执行 HTTP 请求 |
| `Running` | 运行中 |
| `TemplateParseWithBaseline` | 模板解析与基线合并 |
| `Updating` | MID 或 MO 最近一次包升级的进度或结果 |
| `ReconcilePaused` | 已暂停向下层资源写入（MID/MO） |
| `ReconcileAdoption` | MID 主 CR 暂停期间实际变更的采纳结果 |

#### Condition Reason 常量参考表

> 源码位置：`api/v1/common.go`

| 常量名 | 值 | 对应 CondType | 说明 |
|--------|------|--------------|------|
| `CondReasonUnknown` | `"Unknown"` | 通用 | 未知状态 |
| `CondReasonIniting` | `"Initing"` | 通用 | Condition 初始化时的默认 Reason |
| `CondReasonCheckedFailed` | `"CheckedFailed"` | `Checked` | 校验失败 |
| `CondReasonCheckedSuccess` | `"CheckedSuccess"` | `Checked` | 校验成功 |
| `CondReasonBuildExtraResourceSuccess` | `"BuildExtraResourceSuccess"` | `BuildExtraResource` | 构建额外资源成功 |
| `CondReasonBuildExtraResourceFailed` | `"BuildExtraResourceFailed"` | `BuildExtraResource` | 构建额外资源失败 |
| `CondReasonApplyRBACSuccess` | `"ApplyRBACSuccess"` | `ApplyRBAC` | 应用 RBAC 成功 |
| `CondReasonApplyRBACFailed` | `"ApplyRBACFailed"` | `ApplyRBAC` | 应用 RBAC 失败 |
| `CondReasonApplyOperatorSuccess` | `"ApplyOperatorSuccess"` | `ApplyOperator` | 应用 Operator（Deployment）成功 |
| `CondReasonApplyOperatorFailed` | `"ApplyOperatorFailed"` | `ApplyOperator` | 应用 Operator（Deployment）失败 |
| `CondReasonApplyClusterSuccess` | `"ApplyClusterSuccess"` | `ApplyCluster` | 应用 CR 成功 |
| `CondReasonApplyClusterFailed` | `"ApplyClusterFailed"` | `ApplyCluster` | 应用 CR 失败 |
| `CondReasonMapCueFieldsSuccess` | `"MapCueFieldsSuccess"` | `MapCueFields` | 映射 CUE 字段成功 |
| `CondReasonMapCueFieldsFailed` | `"MapCueFieldsFailed"` | `MapCueFields` | 映射 CUE 字段失败 |
| `CondReasonExecuteActionSuccess` | `"ExecuteActionSuccess"` | `ExecuteAction` | 执行 Action 成功 |
| `CondReasonExecuteActionFailed` | `"ExecuteActionFailed"` | `ExecuteAction` | 执行 Action 失败 |
| `CondReasonExecuteCueSuccess` | `"ExecuteCueSuccess"` | `ExecuteCue` | 执行 CUE 成功 |
| `CondReasonExecuteCueFailed` | `"ExecuteCueFailed"` | `ExecuteCue` | 执行 CUE 失败 |
| `CondReasonExecuteCmdSuccess` | `"ExecuteCmdSuccess"` | `ExecuteCmd` | 执行命令成功 |
| `CondReasonExecuteCmdFailed` | `"ExecuteCmdFailed"` | `ExecuteCmd` | 执行命令失败 |
| `CondReasonRunningSuccess` | `"RunningSuccess"` | `Running` | 运行成功 |
| `CondReasonRunningFailed` | `"RunningFailed"` | `Running` | 运行失败 |
| `CondReasonUpdatingSuccess` | `"UpdatingSuccess"` | `Updating` | 升级成功 |
| `CondReasonUpdatingFailed` | `"UpdatingFailed"` | `Updating` | 升级失败 |
| `CondReasonTemplateParseWithBaselineSuccess` | `"TemplateParseWithBaselineSuccess"` | `TemplateParseWithBaseline` | 模板解析与基线合并成功 |
| `CondReasonTemplateParseWithBaselineFailed` | `"TemplateParseWithBaselineFailed"` | `TemplateParseWithBaseline` | 模板解析与基线合并失败 |
| `CondReasonReconcilePaused` | `"ReconcilePaused"` | `ReconcilePaused` | 已关闭该 MID/MO 的常规向下层写入；MID 的有效快照还需确认 `status.reconcilePause.snapshotSecret` 指向有效 Secret |
| `CondReasonReconcileSnapshotFailed` | `"ReconcileSnapshotFailed"` | `ReconcileAdoption` | 无法安全捕获暂停快照，保持写入保护 |
| `CondReasonReconcileAdoptionSucceeded` | `"ReconcileAdoptionSucceeded"` | `ReconcileAdoption` | 已将暂停期间的实际主 CR `spec` 变更采纳为 override |
| `CondReasonReconcileAdoptionFailed` | `"ReconcileAdoptionFailed"` | `ReconcileAdoption` | 恢复策略无效、快照/目标不匹配或自动采纳失败，保持暂停 |

---

### 2.2 Middleware

**作用域**：Namespaced  
**简称**：`mid`  
**打印列**：Type, Package, Baseline, Status, Age

#### 2.2.1 Spec 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| operatorBaseline | OperatorBaseline | 否 | 零值 | 关联的 Operator 基线 | 如果为空则取 MiddlewareBaseline 中的值 |
| baseline | string | 否 | `""` | 关联的 MiddlewareBaseline 名称 | 必须在包中存在 |
| necessary | runtime.RawExtension | 否 | nil | 实例提交的业务参数 | 按目标基线的 JSON Schema 或旧格式必填键规则校验 |
| preActions | []PreAction | 否 | nil | 前置操作列表 | 与 Baseline 的 preActions 合并，fixed=true 的不合并 |
| parameters | runtime.RawExtension | 否 | nil | 自定义参数 | kubebuilder:pruning:PreserveUnknownFields；与 Baseline 深度合并 |
| reconcileOverrides | *ReconcileOverrides | 否 | nil | 控制器托管的主 CR `spec` 实际状态差异补丁 | 仅由 `resume-policy=merge` 生成；用户通常不应直接编辑 |
| configurations | []Configuration | 否 | nil | 配置列表 | 与 Baseline 的 configurations 数组合并 |

**接口方法**：
- `GetConfigurations()` - 返回 Spec.Configurations
- `GetUnified()` - 返回 &Spec.Necessary
- `GetPreActions()` - 返回 Spec.PreActions
- `GetMiddlewareName()` - 返回 Name

#### 2.2.2 Status 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| observedGeneration | int64 | 否 | 0 | 已观察到的 Generation | 用于判断是否需要更新 |
| conditions | []metav1.Condition | 否 | nil | 条件列表 | patchMergeKey=type，patchStrategy=merge |
| customResources | CustomResources | 否 | 零值 | 关联 CR 的状态快照 | 由 Synchronizer 在资源变更后同步 |
| state | State | 否 | `""` | 整体状态 | 反映当前发布状态，独立于历史升级结果 |
| reason | string | 否 | `""` | 状态原因 | 记录本轮协调错误或当前代发布步骤的失败原因，忽略保留的历史升级结果 |
| renderedConfigurationResources | []RenderedConfigurationResource | 否 | nil | 已受生命周期治理的 Configuration 资源清单 | 模板变空/引用移除后的 Kind 感知清理依据；控制器维护 |
| pendingConfigurationWrite | PendingConfigurationWrite | 否 | nil | 当前正在发布的一个 Configuration 目标、来源、策略和操作标识 | 控制器在重启或请求结果不明时核对实际对象；不保存资源 spec |
| renderedConfigurationResourcesGeneration | int64 | 否 | 0 | 上次整批 Configuration 发布与撤回清理均完成时的 MID Generation | 单项成功时先记录实际 UID，后续项失败不推进代际 |
| reconcilePause | *ReconcilePauseStatus | 否 | nil | Reconcile 暂停会话的持久快照 | 成功恢复后自动清理；用户不应编辑 |

#### ReconcileOverrides 子结构

| 字段名 | 类型 | 说明 |
|--------|------|------|
| specPatch | runtime.RawExtension | 以主 CR `spec` 为根的 RFC 7396 JSON Merge Patch |
| baseSpec | runtime.RawExtension | 生成 patch 时的常规渲染 `spec`；后续 MID/Baseline 在同路径显式修改时，该修改优先 |
| gvk | GVK | override 绑定的主 CR 类型 |
| namespace | string | override 绑定的主 CR 命名空间 |
| name | string | override 绑定的主 CR 名称 |

#### ReconcilePauseStatus 子结构

| 字段名 | 类型 | 说明 |
|--------|------|------|
| snapshotSecret | string | 同命名空间不可变 Secret 的名称；实际主 CR spec 和暂停前 overrides 仅保存在 Secret 中，复用快速 zstd 压缩 |
| gvk / namespace / name | GVK / string / string | 暂停会话绑定的主 CR 身份；不匹配时恢复失败关闭写入 |
| resourceUID | string | 防止暂停期间主 CR 被删除并以同名对象重建后被误采纳 |
| generation | int64 | 捕获快照时的 MID Generation |
| hash | string | 完整 Secret 记录的 SHA-256，会话身份和并发校验依据 |
| capturedAt | metav1.Time | 快照捕获时间 |
| adoptedLiveSpecHash | string | 最近一次采纳所用实际 spec 的 hash；主 CR 写入前再次核对以防覆盖新的暂停期间实际修改 |

#### RenderedConfigurationResource 子结构

该清单同时被 Middleware 与 MiddlewareOperator 状态复用，只记录已证明受当前 owner 和
Configuration 管理的资源。

| 字段名 | 类型 | 说明 |
|--------|------|------|
| configurationName / configurationUID | string / types.UID | 生成该资源的 Configuration 身份 |
| group / version / kind / namespace / name | string | 资源的完整 GVK 与名称身份 |
| ownerUID / resourceUID | types.UID | 当前 MID/MO 与已生成资源的 UID，用于拒绝删除外部重建的同名对象 |
| namespaced | bool | 资源渲染时是否为命名空间资源 |
| disablePolicy | string | 功能关闭后的最终处理策略：无注解时 PVC/PV 为 `orphan`、CRD 始终为 `orphan`、其他 Kind 为 `delete`；显式策略可覆盖 PVC/PV 默认 |

#### CustomResources 子结构

| 字段名 | 类型 | 说明 |
|--------|------|------|
| creationTimestamp | metav1.Time | CR 创建时间 |
| phase | Phase | CR 的 Phase/State |
| resources | v1.ResourceRequirements | 资源需求 |
| replicas | int | 副本数 |
| reason | string | 原因 |
| type | string | 类型 |
| include | Include | 关联资源列表 |
| disaster | *Disaster | 灾备信息（指针，可为 nil） |

#### Include 子结构

| 字段名 | 类型 | 说明 |
|--------|------|------|
| pods | []IncludeModel | 关联的 Pod 列表 |
| pvcs | []IncludeModel | 关联的 PVC 列表 |
| services | []IncludeModel | 关联的 Service 列表 |
| statefulsets | []IncludeModel | 关联的 StatefulSet 列表 |
| deployments | []IncludeModel | 关联的 Deployment 列表 |
| daemonsets | []IncludeModel | 关联的 DaemonSet 列表 |

#### IncludeModel 子结构

| 字段名 | 类型 | 说明 |
|--------|------|------|
| name | string | 资源名称 |
| type | string | 类型（从 conditions 中获取） |
| source | string | 来源标签 |
| sourceName | string | 来源名称标签 |

#### Disaster 子结构

| 字段名 | 类型 | 说明 |
|--------|------|------|
| gossip | *Gossip | Gossip 灾备信息 |
| data | *Data | 数据同步信息 |

#### Gossip 子结构

| 字段名 | 类型 | 说明 |
|--------|------|------|
| advertiseAddress | string | 广播地址 |
| advertisePort | int64 | 广播端口 |
| phase | string | Gossip 阶段 |
| clusterRole | string | 集群角色 |
| clusterPhase | string | 集群阶段 |
| role | string | 角色 |
| gossipPhase | string | Gossip 阶段 |

#### Data 子结构

| 字段名 | 类型 | JSON 标签 | 说明 |
|--------|------|-----------|------|
| phase | string | `phase` | 阶段 |
| address | string | `targetAddress` | 目标地址 |
| oppositeAddress | string | `oppositeAddress` | 对端地址 |
| oppositeClusterId | string | `oppositeClusterId` | 对端集群 ID |
| oppositeClusterName | string | `oppositeClusterName` | 对端集群名称 |
| oppositeClusterNamespace | string | `oppositeClusterNamespace` | 对端集群命名空间 |

---

### 2.3 MiddlewareBaseline

**作用域**：Cluster  
**简称**：`mb`  
**打印列**：Type, Package, Status, Age

#### 2.3.1 Spec 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| operatorBaseline | OperatorBaseline | 否 | 零值 | 关联的 Operator 基线 | - |
| necessary | runtime.RawExtension | 否 | nil | 实例参数定义 | 支持逐层 RJSF 表单和旧格式字段树 |
| preActions | []PreAction | 否 | nil | 前置操作定义 | - |
| parameters | runtime.RawExtension | 否 | nil | 默认参数模板 | kubebuilder:pruning:PreserveUnknownFields |
| configurations | []Configuration | 否 | nil | 默认配置列表 | - |

#### 2.3.2 Status 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| observedGeneration | int64 | 否 | 0 | 已观察到的 Generation | - |
| conditions | []metav1.Condition | 否 | nil | 条件列表 | - |
| state | State | 否 | `""` | 状态 | - |

**接口方法**：
- `GetConfigurations()` - 返回 Spec.Configurations
- `GetUnified()` - 返回 nil（Baseline 不提供 Unified/Necessary 值）

---

### 2.4 MiddlewareOperator

**作用域**：Namespaced  
**简称**：`mo`  
**打印列**：Type, Package, Baseline, Status, Age

#### 2.4.1 Spec 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| baseline | string | 是 | `""` | 关联的 MiddlewareOperatorBaseline 名称 | 校验时若为空则标记 Checked=False |
| globe | *runtime.RawExtension | 否 | nil | 全局变量（指针） | 用于模板渲染，相当于 Middleware 的 necessary |
| preActions | []PreAction | 否 | nil | 前置操作列表 | - |
| permissionScope | PermissionScope | 否 | `""` | 权限作用域 | 决定生成 Role 还是 ClusterRole |
| permissions | []Permission | 否 | nil | 权限列表 | 每个 Permission 生成 SA + Role/CR + RB/CRB |
| deployment | *runtime.RawExtension | 否 | nil | Deployment 定义（指针） | JSON 格式的 appsv1.Deployment；为 nil 或容器为空则跳过 |
| configurations | []Configuration | 否 | nil | 配置列表 | - |

#### 2.4.2 Status 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| observedGeneration | int64 | 否 | 0 | 已观察到的 Generation | - |
| conditions | []metav1.Condition | 否 | nil | 条件列表 | - |
| state | State | 否 | `""` | 状态 | - |
| operators | map[string]appsv1.DeploymentStatus | 否 | nil | 关联 Deployment 状态 | key 为 Deployment 名称 |
| operatorAvailable | string | 否 | `""` | 主控制器 Deployment 的可用副本数/总副本数 | 如 "1/1" |
| reason | string | 否 | `""` | 原因 | - |
| ready | bool | 否 | false | 基线 spec.deployment 创建的主控制器 Deployment 是否就绪 | 用于 kubectl 展示和运行态判断 |
| runtime | string | 否 | `""` | 主控制器 Deployment 的运行诊断 | 删除后显示 DeploymentMissing，自愈后重新计算 |
| renderedConfigurationResources | []RenderedConfigurationResource | 否 | nil | 已受生命周期治理的 Configuration 资源清单 | 模板变空/引用移除后的 Kind 感知清理依据；控制器维护 |
| pendingConfigurationWrite | PendingConfigurationWrite | 否 | nil | 当前正在发布的一个 Configuration 目标、来源、策略和操作标识 | 控制器在重启或请求结果不明时核对实际对象；不保存资源 spec |
| renderedConfigurationResourcesGeneration | int64 | 否 | 0 | 上次整批 Configuration 发布与撤回清理均完成时的 MO Generation | 单项成功时先记录实际 UID，后续项失败不推进代际 |

**接口方法**：
- `GetConfigurations()` - 返回 Spec.Configurations
- `GetUnified()` - 返回 Spec.Globe
- `GetPreActions()` - 返回 Spec.PreActions
- `GetMiddlewareName()` - 返回空字符串

---

### 2.5 MiddlewareOperatorBaseline

**作用域**：Cluster  
**简称**：`mob`  
**打印列**：Type, Package, Status, Age

#### 2.5.1 Spec 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| gvks | []GVK | 否 | nil | 支持的 GVK 列表 | 校验时不能为空；每个 GVK 的 name/group/version/kind 不能为空 |
| globe | *runtime.RawExtension | 否 | nil | 全局变量模板 | - |
| preActions | []PreAction | 否 | nil | 前置操作定义 | - |
| permissionScope | PermissionScope | 否 | `""` | 权限作用域 | - |
| permissions | []Permission | 否 | nil | 权限定义 | - |
| deployment | *runtime.RawExtension | 否 | nil | Deployment 模板 | - |
| configurations | []Configuration | 否 | nil | 配置列表 | - |

#### GVK 子结构

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| name | string | 是 | `""` | GVK 名称标识 | 校验时不能为空 |
| group | string | 是 | `""` | API Group | 校验时不能为空 |
| version | string | 是 | `""` | API Version | 校验时不能为空 |
| kind | string | 是 | `""` | Kind | 校验时不能为空 |

#### 2.5.2 Status 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| observedGeneration | int64 | 否 | 0 | 已观察到的 Generation | - |
| conditions | []metav1.Condition | 否 | nil | 条件列表 | - |
| state | State | 否 | `""` | 状态 | GVK 校验失败则 Unavailable |

**接口方法**：
- `GetConfigurations()` - 返回 Spec.Configurations
- `GetUnified()` - 返回 Spec.Globe

---

### 2.6 MiddlewarePackage

**作用域**：Cluster  
**简称**：`mp`  
**打印列**：Type, Age

#### 2.6.1 Spec 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| name | string | 否 | `""` | 包名称 | 来自 metadata.yaml |
| catalog | Catalog | 否 | 零值 | 包目录 | - |
| version | string | 否 | `""` | 版本号 | - |
| owner | string | 否 | `""` | 拥有者 | - |
| type | string | 否 | `""` | 类型 | - |
| description | string | 否 | `""` | 描述 | - |

#### Catalog 子结构

| 字段名 | 类型 | JSON 标签 | 说明 |
|--------|------|-----------|------|
| crds | []string | `crds` | CRD 文件名列表 |
| baselines | []string | `definitions` | 基线文件名列表（注意 JSON 标签为 definitions） |
| configurations | []string | `configurations` | 配置文件名列表 |
| actions | []string | `actions` | Action 文件名列表 |

#### 2.6.2 Status 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| observedGeneration | int64 | 否 | 0 | - | - |
| conditions | []metav1.Condition | 否 | nil | - | - |
| state | State | 否 | `""` | - | - |

---

### 2.7 MiddlewareAction

**作用域**：Namespaced  
**简称**：`ma`  
**打印列**：Status, Age, Reason

#### 2.7.1 Spec 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| baseline | string | 是 | - | 关联的 MiddlewareActionBaseline 名称 | JSON 标签无 omitempty |
| necessary | runtime.RawExtension | 否 | nil | 必填参数 | - |
| middlewareName | string | 是 | - | 关联的 Middleware 名称 | JSON 标签无 omitempty |

#### 2.7.2 Status 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| observedGeneration | int64 | 否 | 0 | - | - |
| conditions | []metav1.Condition | 否 | nil | 每个 Step 一个 Condition（类型为 "STEP-{stepName}"） | - |
| state | State | 否 | `""` | - | Updating 表示执行中，Available 和 Unavailable 为终态 |
| reason | metav1.StatusReason | 否 | `""` | 失败原因 | 格式为 "conditionType,message" |

**接口方法**：
- `GetConfigurations()` - 返回 nil
- `GetUnified()` - 返回 &Spec.Necessary
- `GetPreActions()` - 返回空切片
- `GetMiddlewareName()` - 返回 Spec.MiddlewareName

---

### 2.8 MiddlewareActionBaseline

**作用域**：Cluster  
**简称**：`mab`  
**打印列**：Type, Package, Status, Age

#### 2.8.1 Spec 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| baselineType | BaselineType | 是 | - | 基线类型 | PreAction 或 NormalAction |
| actionType | string | 是 | - | 操作类型 | - |
| supportedBaselines | []string | 否 | nil | 支持的基线列表 | - |
| necessary | runtime.RawExtension | 否 | nil | 必填参数定义 | - |
| steps | []Step | 是 | - | 执行步骤列表 | 校验时不能为空；每个 step.name 不能为空 |

#### Step 子结构

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| name | string | 是 | - | 步骤名称 | 校验时不能为空 |
| type | string | 否 | `""` | 步骤类型 | `KubectlGet` / `KubectlExec` / `KubectlEdit` |
| output | Output | 否 | 零值 | 输出配置 | - |
| cue | string | 否 | `""` | CUE 表达式 | 编译校验 |
| cmd | CMD | 否 | 零值 | 命令配置 | - |
| http | Http | 否 | 零值 | HTTP 请求配置 | - |

#### Output 子结构

| 字段名 | 类型 | 说明 |
|--------|------|------|
| expose | bool | 是否暴露输出到 Context（供后续步骤引用） |
| type | string | 输出类型：`json` / `yaml` / `string` |

#### CMD 子结构

| 字段名 | 类型 | 说明 |
|--------|------|------|
| command | []string | 命令参数列表（通过 `sh -c` 执行，join 为单行命令） |

#### Http 子结构

| 字段名 | 类型 | 说明 |
|--------|------|------|
| method | string | HTTP 方法 |
| url | string | 请求 URL |
| header | map[string]string | 请求头 |
| body | string | 请求体 |

#### 2.8.2 Status 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| observedGeneration | int64 | 否 | 0 | - | - |
| conditions | []metav1.Condition | 否 | nil | - | - |
| state | State | 否 | `""` | - | Steps 校验失败则 Unavailable |

---

### 2.9 MiddlewareConfiguration

**作用域**：Cluster  
**简称**：`mcf`  
**打印列**：Type, Package, Status, Age

#### 2.9.1 Spec 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| template | string | 是 | - | Go Template 格式的 YAML 模板 | kubebuilder:pruning:PreserveUnknownFields；渲染后 yaml.Unmarshal 为 unstructured.Unstructured |

#### 2.9.2 Status 字段

| 字段名 | 类型 | 必填 | 默认值 | 说明 | 边界条件 |
|--------|------|------|--------|------|----------|
| observedGeneration | int64 | 否 | 0 | - | - |
| conditions | []metav1.Condition | 否 | nil | - | - |
| gvks | []metav1.GroupVersionKind | 否 | nil | 使用者 GVK 列表 | JSON 标签为 `gvks` |
| state | State | 否 | `""` | - | - |

---

## 3. 状态机与状态流转

### 3.1 Phase/State 枚举值

**State**（用于所有 CRD 的 Status.State）：
- `Available` - 所有 Condition 均为 True
- `Unavailable` - 不可用（触发条件因 CRD 类型而异，见下文）
- `Updating` - 升级流程中

**Unavailable 判定规则差异**：
- **Middleware / MiddlewareOperator**：本轮协调出错或当前代发布步骤失败时可显示 `Unavailable`。单独保留的 `Updating=False` 不影响当前状态。
- **MiddlewareAction**：当任何 Condition 为 **False 或 Unknown** 时均标记为 Unavailable

**Phase**（用于 CustomResources.Phase，从底层 CR 的 status 同步）：
- `""`, `Checking`, `Checked`, `Running`, `Failed`, `UpdatingCustomResources`, `BuildingRBAC`, `BuildingDeployment`, `Finished`, `MappingFields`, `Executing`

### 3.2 状态流转图

#### Middleware/MiddlewareOperator 状态流转

```
创建/更新
    |
    v
[Check] -- 失败 --> Unavailable (Checked=False)
    |
    | 成功
    v
[是否有 LabelUpdate 注解?]
    |
    |-- 是 --> [ReplacePackage] -- 失败 --> Updating=False
    |              |
    |              | 成功
    |              v
    |          Updating=Unknown --> [发布目标资源] --> 成功后 Updating=True
    |
    |-- 否 --> [判断 Generation vs ObservedGeneration]
                   |
                   |-- observedGeneration == 0
                   |       --> [HandleResource(Publish)]
                   |
                   |-- generation > observedGeneration || state == Updating
                   |       --> [HandleResource(Update)]
                   |
                   |-- 其他（generation == observedGeneration && state != Updating）
                   |       --> 仅同步状态（defer 中根据 Conditions 计算 State）
                   |       注：这是稳态运行的主要路径
                   
HandleResource 流程:
    Checked=True?
        |-- 否 --> 跳过
        |-- 是 -->
            [TemplateParseWithBaseline] -- 失败 --> TemplateParseWithBaseline=False
                |
                v
            [HandlePreActions] -- 失败 --> 返回错误
                |
                v
            [HandleExtraResource] -- 失败 --> BuildExtraResource=False
                |
                v
            [BuildCustomResource / HandleRBAC + BuildDeployment] -- 失败 --> 对应 Condition=False
                |
                v
            所有 Condition=True --> State=Available
```

#### MiddlewareAction 状态流转

```
读取 Action
  ├─ Available 或 Unavailable → 已结束
  ├─ 上次执行中断 → Unavailable，ExecutionOutcomeUnknown，人工核对
  └─ 待执行 → 读取 ActionBaseline（临时错误自动重试）
                 ├─ 基线仅支持 PreAction 或步骤名无效 → Unavailable
                 ├─ 空步骤列表 → Available
                 └─ 记录 Updating，按顺序执行
                      ├─ 步骤失败 → Unavailable，停止后续步骤
                      ├─ HTTP 请求结果无法确认 → Unavailable，ExecutionOutcomeUnknown
                      └─ 最后一步成功 → Available
```

### 3.3 Condition 类型

每个 Condition 包含以下字段：
- `Type`: 条件类型（见 2.1 中的常量表）
- `Status`: `True` / `False` / `Unknown`
- `Reason`: 对应的 CondReason 常量
- `Message`: 详细信息（成功时为 "成功"，失败时为错误信息）
- `LastTransitionTime`: 最后转换时间
- `ObservedGeneration`: 观察到的 Generation

Condition 初始化时：Status=Unknown, Reason=Initing, Message="初始化中"

### 3.4 状态变更触发条件

| 触发事件 | 影响的 CRD | 行为 |
|----------|-----------|------|
| Spec 变更（Generation 增加） | 所有 CRD | 重新 Reconcile |
| Status 变更 | Middleware, MiddlewareOperator | **被忽略**（Predicate 过滤） |
| 添加 `middleware.cn/update` 注解 | Middleware, MiddlewareOperator | 触发升级流程 |
| 添加 `middleware.cn/install` 注解到 Secret | MiddlewarePackage | 触发包安装 |
| 添加 `middleware.cn/uninstall` 注解到 Secret | MiddlewarePackage | 触发兼容软卸载：清理包资源并设置 `enabled=false` |
| 删除带 `middleware.cn/package-secret-cleanup` finalizer 的 Secret | MiddlewarePackage | 触发真实包卸载：清理包资源、删除 MiddlewarePackage、移除 finalizer 后让 Secret 删除 |
| Deployment 变更 | MiddlewareOperator（Owns Deployment） | 同步 Deployment 状态并比较差异 |
| Secret 创建/更新/删除（带 project 标签） | MiddlewarePackage（Watches Secret） | 创建/更新/删除 MiddlewarePackage |
| CR 对象删除 | Middleware（通过 Watcher） | 未暂停时自动重建 CR |

---

## 4. Labels 与 Annotations 约定

### Labels

| Key | 用途 | 设置时机 | 示例值 |
|-----|------|----------|--------|
| `middleware.cn/component` | 中间件组件类型 | Package 发布时设置 | `redis`, `mysql` |
| `middleware.cn/packageversion` | 包版本号 | Package 发布时设置 | `1.0.0` |
| `middleware.cn/packagename` | 包名称（Secret 名称） | Package 发布时设置 | `redis-7.0.0-abc123` |
| `middleware.cn/project` | 所属项目 | Secret 创建时设置 | `OpenSaola` |
| `middleware.cn/app` | 应用名称 | Configuration 发布时设置 | `my-redis` |
| `middleware.cn/enabled` | 是否启用 | 安装/卸载时设置 | `true` / `false` |
| `middleware.cn/source` | 来源标识 | 资源创建时 | - |
| `middleware.cn/sourcename` | 来源名称 | 资源创建时 | - |
| `middleware.cn/definition` | 标识 CR 所使用的 baseline 名称（创建来源） | saola-cli 创建资源时设置 | `redis-master-slave` |

### Annotations

| Key | 用途 | 设置时机 | 示例值 |
|-----|------|----------|--------|
| `middleware.cn/update` | 升级目标版本 | 用户触发升级时设置 | `2.0.0` |
| `middleware.cn/baseline` | 升级目标基线名称 | 用户触发升级时设置 | `redis-baseline-v2` |
| `middleware.cn/pending-upgrade` | MID/MO 升级发布进度与确认回执 | 控制器在切包时写入并在发布收敛后自动清除 | JSON 负载 |
| `middleware.cn/install` | 安装标记 | 用户触发安装时设置 | 存在即触发 |
| `middleware.cn/uninstall` | 兼容软卸载标记 | 旧客户端触发卸载时设置 | 存在即触发软卸载 |
| `middleware.cn/uninstallError` | 卸载失败原因 | 卸载被占用资源阻断时由 Operator 设置 | 错误信息 |
| `middleware.cn/suspend-reconcile` | 临时暂停向下层资源写入 | 用户需要临时阻止 MID/MO 向下层写入时设置 | `true` |
| `middleware.cn/resume-policy` | MID 暂停后的恢复策略 | 保留 `suspend-reconcile` 时由用户设置 | `merge` / `apply` |
| `middleware.cn/configurationOwnershipPolicy` | Configuration 已存在 controller owner 时的所有权策略 | 设置在 `MiddlewareConfiguration.metadata.annotations` 或 `spec.template` 内资源清单的 `metadata.annotations` | `managed`（拒绝抢占） |
| `middleware.cn/configurationDeletePolicy` | MID/MO 删除时 Configuration 资源的既有清理策略 | 设置在 `MiddlewareConfiguration.metadata.annotations` 或 `spec.template` 内资源清单的 `metadata.annotations` | `delete` / `orphan` |
| `middleware.cn/configurationDisablePolicy` | Configuration 不再渲染资源时的清理策略 | 设置在 `MiddlewareConfiguration.metadata.annotations` 或 `spec.template` 内资源清单的 `metadata.annotations` | `delete` / `orphan`；无注解时 PVC/PV 默认 `orphan`、CRD 始终 `orphan`、其他 Kind 默认 `delete` |
| `middleware.cn/configurationOwnerUID` | 生命周期资源归属的 owner UID 标记 | 由控制器写入 | - |
| `middleware.cn/configurationUID` | 生命周期资源来源 Configuration UID 标记 | 由控制器写入 | - |
| `middleware.cn/configurations` | 关联的 Configuration 名称 | Configuration 发布时设置 | `redis-configmap` |
| `middleware.cn/disasterSyncer` | 灾备同步器 GVK/Name | 用户配置 | `group/version/kind/name` |
| `middleware.cn/dataSyncer` | 数据同步器 GVK/Name | 用户配置 | `group/version/kind/name` |
| `middleware.cn/oppositeClusterId` | 对端集群 ID | 用户配置 | - |

> `middleware.cn/suspend-reconcile: "true"` 仅暂停该 MID/MO 向下层资源写入：MID 的实际 CR、Configuration 和 CR 删除自愈，以及 MO 的 Configuration、RBAC、Deployment 和 Deployment 漂移修复。finalizer 删除清理与运行状态同步继续执行。控制器升级时也会修正应保留的 Configuration 资源上的旧实例引用，暂停期间业务字段继续冻结。修改 MID 的实际 CR 前，除确认 `.status.conditions[type=ReconcilePaused]=True` 外，还必须确认 `.status.reconcilePause.snapshotSecret` 指向同命名空间的有效 Secret，且 `ReconcileAdoption` 不存在或不是 `False`；快照失败时不要开始修改主实际 CR。MO 没有主 CR 快照，只需确认 `ReconcilePaused=True`。灾备只是这一通用能力的典型使用场景之一。
>
> MID 恢复必须显式选择 `merge` 或 `apply`，不能直接删除暂停注解。`merge` 比较 `.status.reconcilePause.snapshotSecret` 引用的实际 CR 快照与恢复前实际 CR，仅将期间的增删改应用到当前渲染期望，将采纳记录保存到 `.status.reconcileOverridesSecret` 指定的 Secret，并同步旧字段 `.spec.reconcileOverrides`。未变化的默认字段、null 和已有漂移不被采纳；变更路径采纳当前 CR 值，其余路径保留 MID 期望。关联列表按 API schema 的键比较，atomic 值整体处理。写入前再次校验实际 spec；再次变化则重新计算，重试使用 `previousOverrides` 保留暂停前补丁并排除已撤回的中间采纳。成功写入后清理单次暂停的 status 引用、恢复注解并删除暂停 Secret；失败删除由后台回收器重试，MID 删除由 ownerReference 回收。status 不存完整 spec 或旧 overrides，不另设应用层大小上限。`apply` 明确放弃暂停期间改动。身份、schema 或快照异常时保持暂停；旧 `desiredSpec` 快照不会被当成实际基线，升级前应结束旧暂停会话。
>
> 已采纳的实际状态差异会持续保护相同字段，但后续 MID/Baseline 对同一路径的显式期望变更优先，其他暂停期间差异仍保留。若升级后主 CR 的 GVK、名称或命名空间发生变化，旧 override 会被拒绝而不是套用到新对象；计划更换目标时，先在原目标上暂停，将已采纳字段恢复到基线和 MID 声明的值，再以 `merge` 恢复。确认 `.status.reconcileOverridesSecret` 和旧字段均已清空后再切换目标。单独清除旧字段会触发兼容数据修复。
>
> 该自动采纳目前只覆盖 MID 的主实际 CR 的 `spec`；CUE-only PreAction 会仅作为渲染输入在内存中重放，但不会采纳对 PreAction 定义、Configuration、CR metadata 或 MiddlewareOperator 资源的直接修改，这些仍需分别确认并回写期望配置。`resume-policy` 仅适用于 MID；MO 恢复时移除 `suspend-reconcile`，随后按普通期望态 reconcile。关联 MID 必须单独暂停和恢复。
>
> **PreAction 边界**：暂停捕获只读取实际 CR，不渲染或执行 PreAction。恢复时的期望态渲染会在内存中的 MID 副本上重放仅含 CUE 的 PreAction，因此其对主 CR `spec` 的影响与常规主 CR 写入一致，且不会执行命令、HTTP 操作或 Kubernetes 写入。每个 PreAction 步骤都必须有非空 CUE；没有 CUE、需要执行 CMD、HTTP 等非 CUE 操作的步骤会使该 MID 的 `resume-policy=merge` 失败关闭；应改为纯 CUE 预动作、把结果固化为 MID/Baseline 的显式期望态，或只在明确接受覆盖暂停期间改动时选择 `apply`。
>
> **Configuration 停用生命周期**：当 owner 的下一次 reconcile 发现 Configuration 模板为空或其引用被移除时，会依据成功渲染时写入状态清单的最终策略清理资源。`spec.template` 内资源清单的 `metadata.annotations` 优先于 `MiddlewareConfiguration.metadata.annotations`；不要给已存在的 live 资源手工打该策略注解，控制器不会读取它。
> 无显式策略时，PVC/PV 为 `orphan`，CRD 无论注解为何都为 `orphan`，其他所有 Kind（包含未知/自定义和集群级资源）为 `delete`。显式 `delete` / `orphan` 可覆盖 PVC/PV 的默认；CRD 在解析和删除时均被硬保护。
> 控制器只会清理状态清单中记录为 `delete`、且实际资源 UID、实例 UID 和 Configuration 来源标记仍匹配的对象。对同命名空间的资源，清单中的 `controllerReferenceRequired: false` 允许按策略省略实例引用，其余情况仍需匹配 controller owner。外部重建、交接或同名复用的资源会被保留。旧的 `orphan` 清单不会在升级后被追溯删除，必须先在资源仍正常渲染时成功 reconcile，后续停用才采用新默认。
> 直接修改 `MiddlewareConfiguration.spec.template` 不会单独触发 MID/MO reconcile；需要 MID/MO 引用变更或其他 owner 事件触发。这里的“不再引用”只表示 OpenSaola 不再渲染该 Configuration，不表示控制器已分析集群中的其他消费者。该路径与 MID/MO 删除时按 `configurationDeletePolicy` / OwnerReference 清理资源不同。
> 若同名资源已有其他 controller owner，归属校验默认即拒绝写入；`configurationOwnershipPolicy=managed` 保留兼容。历史 Configuration 缺少 owner UID 或旧 owner 已删除时，仅在 app/Configuration 来源匹配且无冲突归属时允许接管；同名 MCF 重建仍视为同一逻辑来源。接管成功后才建立当前 owner 的清理清单，CRD 始终保留。详见[渲染期望记录](resource-intent_zh.md)。

> 删除 MID/MO 时，控制器通过以下字段定位资源（`apiVersion`、`kind`、`metadata.name`、`metadata.namespace`）。命名空间级资源缺省使用实例的命名空间；显式命名空间求值失败会保留 finalizer 以便重试。已发布清单用于核对原目标的 UID 和来源，同名重建的对象会保留。缺少发布清单时，先按渲染的名字查找；名称无法解析或目标已不存在时，只在已确定的作用域内按实例和 Configuration 标记查找。若模板动态生成整份资源，或先修改了定位字段依赖的值，导致无法独立还原身份，则使用可信发布清单。此时若缺少清单，控制器按发布时的顺序先求值该配置引用的 `values`，再渲染资源模板。所有 YAML 文档均为空时跳过该项（空白、注释和空文档分隔符均可）。若有实际内容或渲染出错，则报告对应的 Configuration 并保留 finalizer 以便重试。全部由静态 Kubernetes CRD 组成的清单直接保留。

---

## 5. 控制器 Reconcile 流程

### 5.1 Middleware Controller

**Watch 资源**：`v1.Middleware`（自身）  
**Predicate 过滤器**：忽略仅 Status 字段变更的 Update 事件  

**暂停与恢复门控**：finalizer 删除分支仍正常执行。`middleware.cn/suspend-reconcile: "true"` 时，
MID 读取主 CR 的实际 `spec`，将其与暂停前 overrides 保存在同命名空间的不可变 Secret，
并把引用写入 `.status.reconcilePause.snapshotSecret`。暂停期间跳过前置操作、Configuration、
主 CR 写入和 Watcher 自愈；即使快照捕获失败也会保持 `ReconcilePaused=True`，同时记录
`ReconcileAdoption=False`，因此不能仅凭暂停条件判断快照已准备好。恢复必须保留暂停注解并设置 `resume-policy=merge` 或 `apply`；直接删除暂停
注解但未给有效策略仍保持写入保护。

**Reconcile 主逻辑**：

1. **获取 Middleware**：通过 `k8s.GetMiddleware` 获取
   - 如果 NotFound：忽略并退出
   - 如果其他错误：返回错误

2. **defer 状态更新**：
   - 根据本轮发布错误和当前代的步骤条件计算 State，忽略保留的 `Updating` 结果。升级尚未完成时 State 可为 `Updating`。
   - 调用 `k8s.UpdateMiddlewareStatus` 更新状态

3. **Check 校验**：调用 `middleware.Check`
   - 设置 Checked Condition 为 True

4. **ReplacePackage 升级检查**：调用 `middleware.ReplacePackage`
   - 检查 `middleware.cn/update` 注解是否存在
   - 对 RJSF 目标基线，先用当前实例参数校验。若校验失败，写入 `Updating=False` 后清理此次升级请求，保留原包和基线。修正后重新提交升级。

5. **Generation 判断**：
   - `observedGeneration == 0`：调用 `HandleResource(Publish)`
   - 当 `generation > observedGeneration` 或有未完成的升级发布时，调用 `HandleResource(Update)`，同名基线切包也会触发。

**HandleResource 调用链**：
```
HandleResource(Publish/Update/Delete)
    -> TemplateParseWithBaseline  （获取 Baseline -> 深度合并参数/配置/标签/注解/PreActions -> 模板渲染）
    -> HandlePreActions           （遍历 PreActions，执行 PreAction 类型的 ActionBaseline）
    -> handleExtraResource        （获取并渲染 MiddlewareConfigurations -> 维护生命周期清单并按策略清理已停用资源）
    -> buildCustomResource        （通过 GVK 定位 CR 类型 -> 条件式应用实际状态采纳 override -> 创建/更新/删除 CR -> 启动 Watcher + Synchronizer）
```

### 5.2 MiddlewareBaseline Controller

**Watch 资源**：`v1.MiddlewareBaseline`  
**Predicate**：`GenerationChangedPredicate`（仅 Generation 变化时触发）

**Reconcile 主逻辑**：
1. 获取 MiddlewareBaseline
2. 调用 `middlewarebaseline.Check` - 设置 Checked=True，State=Available，更新状态

### 5.3 MiddlewareOperator Controller

**Watch 资源**：`v1.MiddlewareOperator`（自身），`appsv1.Deployment`（Owns）  
**Predicate 过滤器**：忽略 MiddlewareOperator 仅 Status 字段变更的 Update 事件；Deployment ownership 使用 `GenerationChangedPredicate`

> **注意**：MiddlewareOperator 仍保留注解和元数据变更事件，因此即使过滤了仅 Status 更新，`middleware.cn/update` 仍能触发升级流程。

**Reconcile 主逻辑**（分两阶段）：

**阶段 1 - handleMiddlewareOperator**：
1. 获取 MiddlewareOperator
   - NotFound：忽略并退出
2. defer 状态更新（与 Middleware 相同逻辑）
3. Check 校验：验证 baseline 不为空
4. ReplacePackage 升级检查
5. Generation 判断 -> HandleResource(Publish/Update)

**阶段 2 - handleDeployment**：
1. 获取 MiddlewareOperator，检查是否有 `LabelUpdate` 注解（正在更新则跳过）
2. 获取 Deployment
   - 成功：调用 `CompareDeployment` 比较实际与期望的差异，不一致则恢复
   - 成功：通过 OwnerReference 关联到 MO，同步 Deployment Status 到 MO.Status
   - NotFound 但 ApplyOperator=True：重新 HandleResource(Publish) 重建

**HandleResource 调用链**：
```
HandleResource(Publish/Update)
    -> TemplateParseWithBaseline  （获取 OperatorBaseline -> 深度合并 Spec -> 模板渲染整个 Spec）
    -> HandlePreActions           （执行前置操作）
    -> handleExtraResource        （发布额外资源 - 与 Middleware 相同）
    -> handleRBAC                 （生成 SA + Role/ClusterRole + RB/CRB）
    -> buildDeployment            （创建或更新 Deployment，设置 ControllerReference）
HandleResource(Delete)
    -> hydrateDeleteContext -> handleExtraResource -> handleRBAC -> k8s.DeleteDeployment
```

### 5.4 MiddlewareOperatorBaseline Controller

**Watch 资源**：`v1.MiddlewareOperatorBaseline`  
**Predicate**：`GenerationChangedPredicate`

**Reconcile 主逻辑**：
1. 获取 MiddlewareOperatorBaseline
2. 调用 `middlewareoperatorbaseline.Check`
   - 校验 GVKs 不为空
   - 校验每个 GVK 的 name/group/version/kind 不为空
   - 校验失败 -> State=Unavailable，Checked=False

### 5.5 MiddlewarePackage Controller

**Watch 资源**：`v1.MiddlewarePackage`（自身），`corev1.Secret`（Watches）  
**Secret 过滤**：仅处理 `middleware.cn/project: OpenSaola` 标签的 Secret

**Reconcile 主逻辑**：

**HandlePackage**：
1. 获取 MiddlewarePackage
2. 调用 `middlewarepackage.Check` - 设置 Checked=True

### Finalizers

| Key | 用途 | 设置时机 |
|-----|------|----------|
| `middleware.cn/package-secret-cleanup` | 包 Secret 删除保护，用于真实卸载时保留 Secret.Data 供 Operator 清理包资源 | `saola uninstall` 发起删除前设置 |

**HandleSecret**（由 Secret Watch 触发）：
1. 获取 Secret
   - **存在**：
     - Secret 正在删除且带 `package-secret-cleanup` finalizer：检查引用 -> HandleResource(Delete) -> 删除 MiddlewarePackage -> 移除 finalizer
     - 解析包 -> 创建/更新 MiddlewarePackage
     - 有 `install` 注解：调用 `activatePackage` 发布定义，提交后启用目标包并停用旧包
     - 有 `uninstall` 注解：兼容软卸载路径，检查引用 -> HandleResource(Delete) -> 设置 enabled=false
   - **不存在**（删除事件）：
     - 删除对应的 MiddlewarePackage

**包定义发布流程**

`HandleResource(Publish)` 在包 Secret 上设置安装注解，交给 `HandleSecret` 和 `activatePackage`。四类定义（MB、MOB、MAB、MCF）共用 `internal/service/middlewarepackage/switch_definitions.go` 中的写入逻辑。

1. `prepareDefinitions` 检查归属，对创建或更新请求做服务端预检，准备回滚记录。
2. 持久化切换记录后，`writeDefinition` 逐个写入。控制器读回并核对对象 UID 和内容摘要。
3. 提交前写入或核对失败时，按记录回滚。提交后启用目标包并清理旧版本，重启后可继续处理。

### 5.6 MiddlewareAction Controller

**Watch 资源**：`v1.MiddlewareAction`  
**Predicate**：`GenerationChangedPredicate`

**Reconcile 主逻辑**：
1. 读取 MiddlewareAction，已进入终态的操作直接返回。
2. 读取 ActionBaseline，校验步骤名，接受显式的空步骤列表。
3. 持久化 `Updating` 后才执行 CUE、CMD 或 HTTP 步骤。每一步写入 `STEP-{name}` condition，最后一步与 Action 终态一起写入。
4. HTTP 以最终的 2xx 响应为成功。执行中断或无法确认请求结果时，写入 `ExecutionOutcomeUnknown`，由操作者核对目标系统。

### 5.7 MiddlewareActionBaseline Controller

**Watch 资源**：`v1.MiddlewareActionBaseline`  
**Predicate**：`GenerationChangedPredicate`

**Reconcile 主逻辑**：
1. 获取 MiddlewareActionBaseline
2. 调用 `middlewareactionbaseline.Check`
   - 校验 steps 字段存在，允许空数组
   - 校验步骤名非空且唯一
   - 如果有 CUE 步骤可选编译校验

### 5.8 MiddlewareConfiguration Controller

**Watch 资源**：`v1.MiddlewareConfiguration`  
**Predicate**：`GenerationChangedPredicate`

**Reconcile 主逻辑**：
1. 获取 MiddlewareConfiguration
2. 调用 `middlewareconfiguration.Check` - 设置 Checked=True，State=Available

---

## 6. 服务层详解

### 6.1 各 service 的职责和核心方法

#### middleware（internal/service/middleware/middleware.go）

| 方法 | 职责 |
|------|------|
| `Check` | 校验 Middleware，设置 Checked Condition |
| `ReplacePackage` | 确认目标包启用并解析目标基线，再切换标签、基线与发布记录 |
| `TemplateParseWithBaseline` | 获取 Baseline -> 深度合并参数/配置/标签/注解/PreActions -> 模板渲染 Parameters、Configurations、ObjectMeta |
| `HandleResource` | 总控：模板解析 -> PreActions -> 额外资源 -> CR |
| `handleExtraResource` | 获取并渲染 MiddlewareConfigurations -> 维护渲染资源清单；停用时仅按先前解析为 `configurationDisablePolicy=delete` 的清单清理（CRD 硬保护） |
| `buildCustomResource` | 通过 GVK 获取 CR 类型 -> 条件式应用 `reconcileOverrides` -> 创建/更新 CR -> 启动 Watcher + Synchronizer |

旧格式按层检查必填键，`NecessaryIgnore` 只包含 `repository`。[RJSF 表单](opensaola-packaging.md#用-rjsf-描述实例表单)的原始 `required` 只供前端使用。控制器在独立的 JSON Schema 副本上逐层将所有已声明的业务字段设为必填，包括隐藏的 `repository`。只有描述字段 `schema` 和 `uiSchema` 不参与必填检查。切包预检使用相同规则。

控制器在渲染前报告 `config-validation`。实例错误定位到业务值路径，如 `spec.necessary.resource.master.volumes[0].storageClass`。定义错误同时标明 `MiddlewareBaseline` 和出错位置。删除时跳过表单校验，表单定义不会作为实例值传入清理模板。

#### middlewarebaseline（internal/service/middlewarebaseline/）

| 方法 | 职责 |
|------|------|
| `Check` | 校验并更新状态 |
| `Get` | 从集群获取，或从包中获取并缓存（`sync.Map`） |

#### middlewareoperator（internal/service/middlewareoperator/）

| 方法 | 职责 |
|------|------|
| `Check` | 校验 baseline 非空 |
| `ReplacePackage` | 选择目标 Operator 基线，保留 `globe` 和 `preActions`，清除部署、权限和 Configuration 覆盖 |
| `TemplateParseWithBaseline` | 获取 OperatorBaseline -> 合并整个 Spec -> 渲染 -> HandlePreActions |
| `HandleResource` | 总控：模板解析 -> PreActions -> 额外资源 -> RBAC -> Deployment |
| `handleRBAC` | 遍历 permissions -> 生成 SA + Role/ClusterRole + RoleBinding/ClusterRoleBinding |
| `buildDeployment` | 反序列化 Deployment -> 设置 name/namespace/labels/ownerRef -> 创建或更新 |
| `CompareDeployment` | 比较实际 Deployment 与期望的差异，不一致则恢复 |

#### middlewarepackage（internal/service/middlewarepackage/）

| 方法 | 职责 |
|------|------|
| `Check` | 校验并更新状态 |
| `HandleSecret` | 处理 Secret 事件：创建 MiddlewarePackage -> 根据注解执行安装/卸载 |
| `HandleResource` | 请求激活中间件包，或清理该包持有的定义 |

#### middlewareaction（internal/service/middlewareaction/）

| 方法 | 职责 |
|------|------|
| `Check` | 校验 |
| `Execute` | 获取 ActionBaseline -> 逐步执行 CUE/CMD/HTTP |
| `HandlePreActions` | 遍历前置操作 -> 获取 ActionBaseline（必须是 PreAction 类型） -> ExecutePreAction |
| `ExecutePreAction` | 对 CUE 步骤执行映射和应用（修改传入的 unstructured 对象） |
| `executeCue` | 执行 CUE 步骤（KubectlGet/KubectlExec/KubectlEdit） |
| `executeCmd` | 执行 CMD 步骤（通过 `sh -c` 执行命令） |
| `executeHTTP` | 执行 HTTP 步骤（支持自定义 method/url/header/body） |
| `TemplateParseWithBaseline` | 对 Step 的 CUE/CMD/HTTP 字段进行模板渲染 |

**Step 类型常量**：
- `KubectlGet` - 获取 K8s 资源
- `KubectlExec` - 在 Pod 容器中执行命令
- `KubectlEdit` - 编辑/创建 K8s 资源
  目标不存在时，若 `output` 显式包含业务字段（如 `data`、`stringData`、`spec`），则请求 API Server 创建对象。空输出且无其他修改时跳过；仅修改标签、注解或状态时，需要目标已经存在。

#### middlewareconfiguration（internal/service/middlewareconfiguration/）

| 方法 | 职责 |
|------|------|
| `Check` | 校验并更新状态 |
| `Get` | 从集群获取，或从包中获取并缓存 |
| `GetTemplateParsedMiddlewareConfigurations` | 获取并渲染所有 Configuration 模板 |
| `Handle` | 将渲染后的模板解析为 unstructured -> 判断是否 Namespaced -> 设置 labels/annotations/ownerRef -> 创建/更新/删除 |

#### packages（internal/service/packages/）

| 方法 | 职责 |
|------|------|
| `Get` | 从 Secret 读取 -> zstd 解压 -> tar 解析 -> 读取 metadata.yaml |
| `List` | 列出所有包（按标签过滤 Secret） |
| `GetMetadata` | 获取包元数据 |
| `GetConfigurations` | 获取包中所有 MiddlewareConfiguration |
| `GetMiddlewareBaselines` | 获取包中所有 MiddlewareBaseline |
| `GetMiddlewareOperatorBaselines` | 获取包中所有 MiddlewareOperatorBaseline |
| `GetMiddlewareActionBaselines` | 获取包中所有 MiddlewareActionBaseline |
| `Compress` | zstd 压缩 |
| `DeCompress` | zstd 解压 |

**包格式**：Secret.Data["package"] -> zstd 压缩 -> tar 归档
- `metadata.yaml` - 包元数据
- `crds/` - CRD 定义文件
- `baselines/` - Baseline YAML 文件
- `configurations/` - Configuration YAML 文件
- `actions/` - Action YAML 文件

#### customresource（internal/service/customresource/）

| 方法 | 职责 |
|------|------|
| `HandleGvk` | 从 Middleware -> Baseline -> OperatorBaseline 获取 GVK |
| `GetNeedPublishCustomResource` | 构建要发布的 CR（unstructured） |
| `RestoreIfIllegalUpdate` | 检查 kubectl 修改并还原（通过 managedFields 判断） |

#### status（internal/service/status/）

`condition.go` 提供通用条件操作。`upgrade.go` 中的 `BeginUpgrade`、`SetUpdating` 和 `FailUpgrade` 维护 MID 和 MO 的 `Updating`，记录目标版本、进度和失败原因。

| 方法 | 职责 |
|------|------|
| `GetCondition` | 从 Conditions 列表获取指定类型的 Condition，不存在则初始化 |
| `Condition.Failed` | 设置 Condition 为 False + 对应的失败 Reason |
| `Condition.Success` | 设置 Condition 为 True + 对应的成功 Reason，Message=`Succeeded` |
| `Condition.SuccessWithMsg` | 设置 Condition 为 True + 自定义 Message |
| `ConditionInit` | 创建初始 Condition（Status=Unknown, Reason=Initing） |

#### consts（internal/service/consts/）

定义所有常量：
- `HandleAction`：`publish` / `delete` / `update`
- Labels 和 Annotations 的 Key 常量
- 错误变量：`SameTypeMiddlewareExists`、`SameTypeMiddlewareOperatorExists`

---

## 7. Watcher / Syncer 机制

### 7.1 CR Watcher（internal/service/watcher/customresource.go）

**CustomResourceWatcher 结构**：
- `GVK` - 监听的资源类型
- `Namespace` - 命名空间
- `StopChan` - 停止通道
- `Counter` - 引用计数（同 GVK+Namespace 的 Middleware 数量）

**工作流程**：

1. **启动时**：`StartCRWatcher` 在 main.go 中以 goroutine 启动
   - 等待缓存同步
   - 列出所有 Middleware
   - 为每个 Middleware 解析 GVK -> 启动 Informer + Synchronizer
   - 同一 GVK+Namespace 复用 Watcher（Counter++）

2. **运行时**：每次 Middleware 发布 CR 时在 `buildCustomResource` 中启动
   - 如果 Watcher 不存在：创建新 Watcher -> 启动 Informer
   - 如果 Watcher 已存在：校准 Counter

3. **事件处理**（`NewResourceEventHandlerFuncs`）：
   - **AddFunc**：记录日志
   - **UpdateFunc**：记录日志，比较 ResourceVersion
   - **DeleteFunc**：检查 OwnerReference 的 Middleware 是否存在
     - 不存在：关闭 Watcher + Synchronizer
     - 存在且 MID 未处于写入暂停保护：自动重建 CR（清除 ResourceVersion 后 Create）
     - 存在但 MID 处于暂停，或直接解除暂停但未给有效恢复策略：不重建

4. **关闭**：`CloseCRWatcher`
   - Counter == 1：close(StopChan) -> 从 Map 删除
   - Counter > 1：Counter--

### 7.2 Synchronizer

`SyncCustomResourceV2` 在启动时计算一次 `Middleware.status.customResources`。同一命名空间的 MID 共享七类资源的 informer 缓存。后续通知按 MID 合并，默认窗口为 200 毫秒。

- Pod、Deployment、ReplicaSet 发生变化时，只通知能确定与资源相关的 MID。资源本身可以是 MID 的主 CR，也可以由 MID 或主 CR 持有。Pod 和 Deployment 还会按实例标签匹配。ReplicaSet 通过 owner UID 找到所属 Deployment，Pod 也能沿这条链找到 MID。
- 通过灾备或数据同步注解直接引用该资源的 MID 也会收到通知。更新时合并变更前后的接收者，删除时使用事件携带的旧对象。归属判断只读本地缓存。归属不明、同名对象 UID 冲突、缓存或注册信息尚未就绪时，会通知该命名空间的全部活跃 MID。
- StatefulSet、DaemonSet、Service、PVC 发生变更，以及命名空间缓存首次就绪时，也会通知全部活跃 MID。收到通知的 MID 执行原有状态计算。

**同步内容**：
1. 获取 CR 的 status -> 反序列化到 CustomResources
2. 提取 Phase（从 `phase` 或 `state` 字段）
3. 提取 Replicas（从 `replicas` 或 `size` 字段）
4. 提取 Reason
5. 收集关联资源（通过 OwnerReference 和 Label 匹配）：
   - StatefulSet、Deployment、DaemonSet、Pod、Service、PVC
6. 同步灾备信息（如果有 `disasterSyncer` / `dataSyncer` 注解）
7. 处理 Conditions（从 CR status 中多种 key 提取：conditions、sentinelConditions、proxyConditions 等）
8. 排序所有 Include 列表（按 Name 排序）
9. 使用 DeepEqual 比较是否有变化，有变化才更新

**Label 匹配逻辑**：使用 `GeneralLabelKeys` 列表匹配关联资源：
- `cluster-name`, `app`, `middleware.cn/app`, `esname`, `middleware_expose_middlewarename`, `app.kubernetes.io/instance`

**停止机制**：通过 `SyncCustomResourceStopChanMap` 管理，CR 删除时关闭对应的 stop channel

---

## 8. 升级触发机制

### 8.1 触发方式

在 Middleware 或 MiddlewareOperator 的 **Annotations** 中添加：
- `middleware.cn/update: <目标包版本>` 使用目标包 `metadata.yaml` 的 `version`。
- `middleware.cn/baseline: <目标基线名称>` 可选，默认沿用实例的 `spec.baseline`。

### 8.2 升级流程（以 Middleware 为例）

1. 新请求开始时，`Updating` 进入 `Unknown / Initing`。目标包还在安装时显示 `Unknown / PackageNotReady`。若目标包安装被拒，控制器先持久化 `False / UpdatingFailed` 再清除请求，旧包仍可用。
2. 目标包可用后，控制器一起写入 `middleware.cn/packagename`、`middleware.cn/packageversion` 标签与 `spec.baseline`，用 `middleware.cn/pending-upgrade` 替换请求注解。发布记录包含来源版本及目标信息，旧记录可能缺少来源版本。
3. 发布资源时通常显示 `Unknown / PublishingResources`。MID 执行前置动作，发布 Configuration 和主资源。MO 发布所需的 Configuration、RBAC 和 Deployment。发布确认后才记录 `True / UpdatingSuccess`，业务就绪需另查。
4. 发布失败时，`False / UpdatingFailed` 的 `message` 包含目标和原因。保留发布记录时可在同一代接续，包括控制器重启后。重试期间可保留失败信息，成功后更新同一条条件。

**MID 的字段。** 切包补丁只修改 `spec.baseline`。`necessary`、`parameters`、`operatorBaseline`、`preActions` 和 `configurations` 保留原声明。控制器按目标基线重新渲染，有效配置可能改变。`spec.reconcileOverrides` 由控制器维护，按[暂停与恢复规则](reconcile-suspension_zh.md)处理。

**读取结果。** 普通协调和参数变更保留最近一次结果。`observedGeneration` 表示记录该条件时观察到的代次。仅改注解时 generation 可以不变，`lastTransitionTime` 只随条件状态值的变化而更新。两者都不能单独标识一次升级。见[升级结果](upgrade-guide_zh.md#升级结果)。

### 8.3 MiddlewareOperator 升级特殊处理

切包时 MO 使用目标 `spec.baseline`，只保留实例的 `globe` 和 `preActions`。`permissionScope`、`permissions`、`deployment` 与 `configurations` 实例覆盖会清除。目标基线参与后续渲染。例如，原先显式设置的 `spec.deployment.spec.minReadySeconds` 会随 `deployment` 一起清除。升级前记录必要的覆盖值，核对目标基线，按需重新声明。

---

## 9. 删除流程与 Finalizer

### 9.1 Middleware 删除

控制器收到带删除时间戳的 MID 后，从当前对象解析清理所需的包和基线信息。只有旧对象缺少定位字段时才尝试用缓存补齐。

1. 根据发布清单或旧版资源标记清理 Configuration 管理的资源，再按归属核对并删除主 CR。
2. 读取或清理资源失败时保留 finalizer 并重试。缺少成功状态不能证明资源从未创建。只有清理开始前缺少必要的定位信息或基线、且没有发布尝试或已写入资源的记录时，才允许跳过清理。
3. 完成后移除 finalizer 并清除缓存。

### 9.2 MiddlewareOperator 删除

1. 使用当前 MO 的身份核对权限资源。对于可以确认归属的旧版 ClusterRole 和 ClusterRoleBinding，先写入 `middleware.cn/operator-uid`，使中断后的重试仍能识别原对象。
2. 清理 Configuration 管理的资源，再按 UID 和资源版本删除受管角色、绑定和 ServiceAccount，最后删除主 Deployment。已不存在的目标按清理完成处理。
3. RBAC 读取、标记或删除失败时产生 `RBACCleanupFailed`，保留 finalizer 并重试。其他清理步骤失败同样保留 finalizer。归属其他对象或证据不足的权限资源予以保留，分别记录 `RBACResourcePreserved` 或 `RBACOwnershipUnknown`。
4. 清理完成后移除 finalizer 并清除缓存。若有意保留了权限资源，完成事件为 `DeletedWithPreservedRBAC`。

### 9.3 MiddlewarePackage 卸载

通过删除带 `middleware.cn/package-secret-cleanup` finalizer 的 Secret 触发：
1. 检查是否仍有 Middleware / MiddlewareOperator 通过 `middleware.cn/packagename` 引用该包
   - 若存在引用：写入 `middleware.cn/uninstallError`，保留 finalizer，不清理资源；删除引用后由后续重试继续处理
2. 调用 `HandleResource(Delete)`
   - 删除所有 MiddlewareBaseline
   - 删除所有 MiddlewareOperatorBaseline
   - 删除所有 MiddlewareActionBaseline
   - 删除所有 MiddlewareConfiguration
3. 删除对应的 MiddlewarePackage
4. 移除 Secret 上的 `middleware.cn/package-secret-cleanup` finalizer，由 Kubernetes 完成 Secret 删除

### 9.4 Secret 删除

Secret 被删除时：
1. 删除对应的 MiddlewarePackage

### 9.5 CR 被误删

当被 Watcher 监听的 CR 被删除时：
1. 检查 OwnerReference 的 Middleware 是否存在
2. 如果存在且 MID 未处于写入暂停保护：自动重建 CR（清除 ResourceVersion 后重新 Create）
3. 如果 MID 暂停，或直接解除暂停但未给有效恢复策略：保留删除状态，直到显式恢复
4. 如果不存在：关闭 Watcher 和 Synchronizer

### 9.6 Finalizer

当前代码使用以下 Finalizer：
- `middleware.cn/middleware-cleanup`：删除 Middleware 前解析删除上下文、清理受管 Configuration 与主 CR，再移除 Finalizer。
- `middleware.cn/middlewareoperator-cleanup`：删除 MiddlewareOperator 前清理受管 Configuration、RBAC 与 Deployment，再移除 Finalizer。
- `middleware.cn/package-secret-cleanup`：删除 Package Secret 时完成真实包卸载后再移除。

暂停只影响常规向下层写入，不阻塞上述删除清理流程。

---

## 10. 工具包（pkg/tools）

### 10.1 模板渲染（template.go）

#### Quoter 接口

所有需要模板渲染的 CRD 都实现此接口：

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

#### TemplateValues 模板变量

| 字段 | 来源 | 说明 |
|------|------|------|
| `.Globe` | Quoter.GetUnified() + 必要字段 | 全局变量（Name, Namespace, Labels, Annotations, PackageName, MiddlewareName） |
| `.Necessary` | Quoter.GetUnified() | 必填参数 |
| `.Values` | Configuration.Values | 配置值 |
| `.Step` | Context("step") | 步骤输出（用于 Action 步骤间数据传递） |
| `.Capabilities.KubeVersion` | K8s ServerVersion | K8s 版本信息（Version, Major, Minor, GitVersion） |
| `.Parameters` | 渲染后的 Parameters | 参数（在 TemplateParseWithBaseline 中设置） |

#### 模板函数（funcs.go）

基于 Sprig 函数库，额外添加：
- `toToml` - 转 TOML
- `toYaml` / `fromYaml` / `fromYamlArray` - YAML 转换
- `toJson` / `fromJson` / `fromJsonArray` - JSON 转换
- `toCue` - 转 CUE 格式（支持 map/slice/string/bool/int/float/null 递归转换）

移除了安全敏感函数：`env`、`expandenv`

#### YAML Go Template 处理（yaml.go - ProcessYAMLGoTemp）

处理 YAML 序列化后 Go Template 语法被引号包裹的问题：
- `key: '{{...}}'` -> `key: {{...}}`（去除单引号）
- `key: "{{...}}"` -> `key: {{...}}`（去除双引号）
- `key: '"{{...}}"'` -> `key: '{{...}}'`（去除外层单引号和内层双引号）
- `key: "'{{...}}'"` -> `key: "{{...}}"`（去除外层双引号和内层单引号）

### 10.2 CUE 处理（cue.go）

`ParseAndAddCueFile(bi, fieldName, content)` - 解析 CUE 内容并添加到 build.Instance

### 10.3 TAR 操作（tar.go）

```go
type TarInfo struct {
    Name  string
    Files map[string][]byte  // key: 文件路径（去除顶层目录），value: 文件内容
}
```

- `ReadTarInfo(data)` - 读取 tar 归档中的所有文件
- `TarInfo.ReadFile(name)` - 按名称查找文件（模糊匹配，使用 strings.Contains）

### 10.4 JSON/Map 工具（json.go）

#### StructMerge 深度合并

支持两种模式：
- `StructMergeMapType` - Map 深度合并
- `StructMergeArrayType` - Array 合并

**Map 合并规则**：
- 递归合并嵌套 map
- 递归合并嵌套 array
- 其他类型：new 覆盖 old

**Array 合并规则**：
- 如果元素是 map：按 `ArrayStructKey`（`["name", "serviceAccountName"]`）匹配
  - 找到同名元素：递归合并
  - 未找到同名元素：append
  - 无结构化 key：按索引合并
- 其他类型：直接用 new 替换 old

#### CompareJson 比较

只比对 old 中存在的 key，支持结构体数组按 name 排序后比较

#### ExtractJsonKey 提取

将嵌套 JSON 展平为 `key.subkey.index` 格式的扁平 map

### 10.5 其他工具

- **gvk.go**：GVK <-> String 互转（格式 `group/version/kind`）
- **array.go**：`IsExistInStringSlice` - 字符串切片查找
- **map.go**：`JsonToMap` - JSON bytes -> map

---

## 11. K8s 操作封装（internal/k8s）

### 11.1 Client 工厂（kubeclient/client.go）

| 方法 | 返回类型 | 用途 |
|------|---------|------|
| `GetDynClient` | `*dynamic.DynamicClient` | 动态客户端（Informer 使用） |
| `GetApiextensionsv1Client` | `*apiextclientset.Clientset` | CRD 操作客户端 |
| `GetClientSet` | `*kubernetes.Clientset` | 标准客户端集（Pod exec 使用） |
| `GetDiscoveryClient` | `*discovery.DiscoveryClient` | 资源发现客户端 |

### 11.2 CRD 资源 CRUD

四类集群级定义通过 `definition.go` 读取对象、更新校验状态。首次从客户端读取，更新冲突后优先用 APIReader 获取最新资源版本。各自的校验规则仍由对应的 Service 维护。

| 资源 | 文件 | 作用域 | 缓存 | 状态更新 |
|------|------|--------|------|----------|
| Middleware | middleware.go | Namespaced | `MiddlewareCache` (sync.Map) | RetryOnConflict + DeepEqual 跳过 |
| MiddlewareOperator | middlewareoperator.go | Namespaced | `MiddlewareOperatorCache` | RetryOnConflict + DeepEqual 跳过 |
| MiddlewareBaseline | definition.go | Cluster | 无 | RetryOnConflict |
| MiddlewareOperatorBaseline | definition.go | Cluster | 无 | RetryOnConflict |
| MiddlewarePackage | middlewarepackage.go | Cluster | `MiddlewarePackageCache` | RetryOnConflict |
| MiddlewareAction | middlewareaction.go | Namespaced | 无 | RetryOnConflict |
| MiddlewareActionBaseline | definition.go | Cluster | 无 | RetryOnConflict |
| MiddlewareConfiguration | definition.go | Cluster | 无 | RetryOnConflict |

### 11.3 原生资源操作

| 文件 | 资源 | 操作 |
|------|------|------|
| deployment.go | Deployment | Create, CreateOrPatch, Patch, Get, Delete, ReconcileDeploymentSpec |
| secret.go | Secret | Update, Get, GetList |
| rbac.go | ServiceAccount, Role, ClusterRole, RoleBinding, ClusterRoleBinding | Create, CreateOrUpdate, Update, Get, Delete |
| customresource.go | Unstructured | Get, List, Delete |
| sts.go | StatefulSet | DeriveStatefulSetPhase |
| daemonsets.go | DaemonSet | DeriveDaemonSetPhase |

同步器通过 `internal/service/synchronizer/resource_cache_informer.go` 的命名空间缓存列出工作负载、Pod、Service 和 PVC。

### 11.4 Informer（informer.go）

`NewInformerOptUnit` - 创建并运行 Informer：
- 使用 DynamicClient 的 ListWatch
- 30 秒 resync
- 自定义 Indexer：apiVersion、kind
- panic 自动恢复重启
- 通过 `GetGroupVersionResource` 将 GVK 转换为 GVR

### 11.5 Patch 工具（patch.go）

支持三种 Patch 类型：
- `JSONPatchType` - JSON Patch
- `MergePatchType` - JSON Merge Patch
- `StrategicMergePatchType` - Strategic Merge Patch

提供 `CreatePatch`、`ApplyPatch`、`ValidatePatch` 方法

### 11.6 Pod Exec（execute_cue.go）

`internal/service/middlewareaction/execute_cue.go` 中的 `execCueCommand` 使用 SPDY 在 Pod 容器中执行命令。

---

## 12. 关键设计决策

| 决策 | 理由 |
|------|------|
| 使用 sync.Map 缓存 Baseline/Configuration/OperatorBaseline/ActionBaseline | 避免频繁从 Secret 解压读取包内容；配合定时清理（cache_cleanup_interval，默认 1800 秒） |
| Middleware 删除时从 Cache 获取对象 | 已删除的对象无法从 API Server 获取，需要依赖缓存进行资源清理 |
| Middleware 和 MiddlewareOperator Controller 使用 Predicate 过滤 Status 更新 | 避免 Status 更新触发无限循环 Reconcile，同时保留 spec、metadata 和 annotation 变更 |
| MiddlewareAction 的一次性执行语义（终态不重放） | Action 是操作而非声明式状态，执行完毕后不应重复执行 |
| CR 被删除时自动重建 | 保护中间件实例不被意外删除；通过 Watcher DeleteFunc 实现 |
| MiddlewareOperator 比较 Deployment 差异并恢复 | 防止 Deployment 被外部修改（如 kubectl edit），确保与 Spec 声明一致 |
| 升级时使用 sync.Mutex 加锁 | 防止并发升级导致的竞态条件 |
| MiddlewarePackage 安装时禁用同组件其他已启用包 | 确保同一中间件类型只有一个激活版本 |
| 倒序删除 Configuration 资源 | 避免依赖问题（先创建的可能被后创建的依赖） |
| HandleResource Publish 失败时回滚已发布资源 | 保持事务性，避免部分资源残留 |
| 使用 Go Template + Sprig + 自定义函数 | 兼容 Helm 模板语法，降低学习成本 |
| 使用 CUE 语言进行字段映射和资源编排 | CUE 提供更强的类型约束和数据校验能力 |
| Secret 作为包存储介质 | 利用 K8s 原生存储，无需额外存储组件；zstd 压缩减小体积 |
| OwnerReference 级联删除 | 利用 K8s GC 自动清理子资源，减少手动清理代码 |
| 状态更新使用 RetryOnConflict | 处理并发更新冲突，保证最终一致性 |
| Middleware/MO 状态更新使用 DeepEqual 跳过 | 减少不必要的 API 调用 |
| MiddlewareAction 定时清理（600 秒检查一次） | 清理超过 cache_cleanup_interval 的过期 Action |
