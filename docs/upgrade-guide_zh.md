[English](upgrade-guide.md) | **中文**

# 升级指南

本指南介绍如何升级 OpenSaola operator 和中间件软件包。有关详细的架构信息，请参阅[技术文档](opensaola-technical.md)。

> **从 v1.7.0 升级到 v1.8.0**　原有格式的包可以继续使用。使用逐层 YAML 表单前，请先升级控制器和外部 Saola CLI（v1.3.0 或更高版本）。镜像已内置 v1.3.0。切包前，逐项核对目标基线要求的业务值，包括隐藏的仓库字段和数组元素。实例只提交业务值，控制器不会用表单默认值补齐缺项。校验失败时，先根据报错中的字段路径修正输入。回退到 v1.7.0 前请先恢复兼容旧控制器的包和实例配置。见[表单说明](opensaola-packaging.md#用-rjsf-描述实例表单)。

> **只查最近一次实例升级？** 直接看[升级结果](#升级结果)。OpenSaola 从 v1.7.0 起保留 `Updating` 结果，旧版本的判断方法见同一节。

## 目录

- [升级前检查清单](#升级前检查清单)
- [升级 OpenSaola Operator](#升级-opensaola-operator)
- [升级中间件软件包](#升级中间件软件包)
- [升级后验证](#升级后验证)
- [回滚流程](#回滚流程)
- [CRD 兼容性说明](#crd-兼容性说明)
- [升级故障排查](#升级故障排查)

---

## 升级前检查清单

在升级之前，请完成以下步骤：

### 1. 备份所有自定义资源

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

备份有效的 `status.reconcilePause.snapshotSecret` 引用及其同命名空间 Secret。v1.4.0 至 v1.5.2 的长期采纳值在 MID 的 `spec.reconcileOverrides`；自 v1.6.0 起的目标控制器还需要对应 CRD，并用 `status.reconcileOverridesSecret` 引用独立的长期 Secret。升级后备份该引用和记录。v1.4.0 已开始的有效实际快照可继续恢复。更早、仅含 `desiredSpec` 的旧暂停应在原控制器结束。[暂停与恢复手册](reconcile-suspension_zh.md)

### 2. 检查当前版本

示例使用名为 `opensaola` 的 Helm release。先将 `operator_ns` 设为该 release 所在的命名空间。

```bash
# Check the running operator version
helm list -n "$operator_ns"

# Check the operator pod image version
kubectl get deployment opensaola -n "$operator_ns" -o jsonpath='{.spec.template.spec.containers[0].image}'
```

### 3. 查看 CHANGELOG 中的破坏性变更

检查项目的发布说明 [https://github.com/harmonycloud/opensaola/releases](https://github.com/harmonycloud/opensaola/releases)，关注以下内容：
- CRD 字段的新增、移除或重命名
- Label 或 Annotation 约定的变更
- Reconcile 流程或状态机行为的变更
- Helm values 的变更

### 4. 确保集群有足够的资源

```bash
# Check node resources
kubectl top nodes

# Check existing operator pod resource usage
kubectl top pod -l app.kubernetes.io/name=opensaola -n "$operator_ns"
```

### 5. 验证所有中间件实例状态健康

```bash
# Check that all Middleware instances are Available
kubectl get mid -A

# Check that all MiddlewareOperators are Available
kubectl get mo -A

# Check that there are no resources in Updating state
kubectl get mid -A -o jsonpath='{range .items[?(@.status.state!="Available")]}{.metadata.namespace}/{.metadata.name}: {.status.state}{"\n"}{end}'
```

---

## 升级 OpenSaola Operator

### 步骤 1：选定目标 Chart 和控制器版本

令 `chart_version` 为选定正式 Chart 的版本，核对 `appVersion` 与目标控制器。离线安装使用已经核实的同版本 Chart 归档。

```bash
helm show chart oci://ghcr.io/harmonycloud/charts/opensaola --version "$chart_version"
```

### 步骤 2：查看新版本的配置值

```bash
# 查看选定正式 Chart 的默认 values
helm show values oci://ghcr.io/harmonycloud/charts/opensaola --version "$chart_version"

# 导出当前 release 的自定义 values，便于对比
helm get values opensaola -n "$operator_ns" -o yaml > current-values.yaml
```

### 步骤 3：执行升级

升级前核对 `current-values.yaml` 中的仓库及 `image.tag`，已有 tag 覆盖需与目标镜像一致。使用离线归档时将 OCI 引用换成本地 Chart 文件路径，省略 `--version`。

```bash
helm upgrade opensaola oci://ghcr.io/harmonycloud/charts/opensaola \
  --version "$chart_version" \
  --namespace "$operator_ns" \
  -f current-values.yaml \
  --wait \
  --timeout 5m
```

### 步骤 4：验证 CRD 更新

使用默认 CRD 管理方式时，Helm 先通过 `kubectl apply` Job 更新 CRD，再升级控制器。对照选定版本的 CRD 检查实际 schema，例如 v1.5.2 的 `pendingConfigurationWrite` 或 v1.6.0 的 `reconcileOverridesSecret`。

```bash
kubectl wait --for=condition=Established crd/middlewares.middleware.cn crd/middlewareoperators.middleware.cn --timeout=60s
kubectl get crd middlewares.middleware.cn -o json | jq '.spec.versions[] | select(.served) | {name, storage, statusFields: (.schema.openAPIV3Schema.properties.status.properties | keys)}'
```

---

## 升级中间件软件包

以下步骤适用于源包已启用、已有 MID 且源和目标版本支持当前应用版本、拓扑及持久数据的情况。先从业务 Service 写入并读回一条可辨认的数据，记录原 MID、主资源、需保留 PVC 的 UID 以及适用的 MO 和基线。后续各阶段读回同一条数据。无状态服务可选定一条有明确预期的真实请求，在每阶段重复验证。

### 步骤 1：安装尚未发布的目标版本

将 `target_dir` 指向目标包目录，`pkg_ns` 设为平台的包数据命名空间。目标包的 `metadata.yaml` 保持同一组件 `name`，使用新的包 `version`。

```bash
saola install "$target_dir" --pkg-namespace "$pkg_ns" --wait 5m
```

省略 `--name` 时，CLI 使用小写的 `<name>-<version>` 作为目标 Secret 名。让控制器发布目标定义、启用目标包并停用源包。保留源归档，仍引用源包的实例需要它。若目标包已启用且内容符合预期，直接进入步骤 2。

需要重试发布时先运行 `saola version`。Saola CLI v1.2.0 的 `saola upgrade <目录>` 可复用同名同内容的包，遇到同名异内容时拒绝覆盖。v1.1.0 会删除并重建已存在的目标 Secret。跨版本发布时，为每个版本使用独立的 Secret 名。

### 步骤 2：验证新软件包已发布

`component` 和 `target_version` 分别取自目标包 `metadata.yaml` 的 `name`、`version`。组件标签保留大小写。

```bash
kubectl get secret -n "$pkg_ns" -l "middleware.cn/component=$component" -L middleware.cn/packageversion,middleware.cn/enabled
kubectl get mp,mb,mob -l "middleware.cn/component=$component,middleware.cn/packageversion=$target_version" -L middleware.cn/packagename
```

核对目标 Secret 的启用标签为 `true`、旧 Secret 仍存在且已撤下启用标记、选定基线归属目标包。此时原实例仍引用源包，先通过 Service 复核升级前的业务结果。

### 步骤 3：依次升级匹配的 MO 和原 MID

设置实例命名空间 `ns`、原 MO 名 `mo` 和原 MID 名 `mid`。对于 Operator 模式，MID 的 `spec.operatorBaseline.name` 对应 MO 的 `spec.baseline`。若需要改选基线，在相应命令添加 `--baseline` 和目标基线名。

**先记录实例覆盖值。** `--to-version` 使用包的 `metadata.yaml.version`，例如 `1.16.2-1.0.0`。应用版本由实例和基线决定。直接指定 GVK 的 MID 可跳过 MO 命令。

| 对象 | 切包时如何处理 `spec` |
|---|---|
| MO | 选择目标 `baseline`，保留 `globe` 和 `preActions`。原有 `deployment`、`permissionScope`、`permissions`、`configurations` 覆盖会清除。先评估目标基线的权限与部署配置，升级后按需重新声明并核实。 |
| MID | 切包只改 `spec.baseline`，沿用同名基线时它可以不变。`necessary`、`parameters`、`operatorBaseline`、`preActions` 和 `configurations` 保留原声明。核对这些值是否适配新基线，特别是显式设置的应用版本。 |

```bash
# 仅 Operator 模式执行
saola upgrade operator "$mo" -n "$ns" --to-version "$target_version" --wait 5m
kubectl get mo "$mo" -n "$ns" -o json | jq '.status.conditions[]? | select(.type == "Updating")'
```

确认原 MO 已发布目标版本和基线，主 Deployment 已完成目标镜像的滚动更新，且源版本 MID 仍能读回原数据，再升级 MID。

```bash
saola upgrade middleware "$mid" -n "$ns" --to-version "$target_version" --wait 5m
kubectl get mid "$mid" -n "$ns" -o json | jq '{
  uid: .metadata.uid, package: .metadata.labels["middleware.cn/packagename"],
  version: .metadata.labels["middleware.cn/packageversion"], baseline: .spec.baseline,
  generation: .metadata.generation, observed: .status.observedGeneration,
  state: .status.state, updating: [.status.conditions[]? | select(.type == "Updating")]}'
```

核对原 MID、主资源和保留卷的 UID，检查下层资源的目标字段和运行状态。通过业务 Service 及相关后端读回升级前的数据。

### 升级结果

MID 和 MO 使用同一条 `Updating` 条件。先核对 `message` 里的目标版本与实际包标签、`spec.baseline`。普通协调会保留上一次结果。仅更新注解或切换同名基线时，`generation` 可能不变。

| `Updating.status` | `reason` | 如何判断 |
|---|---|---|
| `Unknown` | `Initing`、`PackageNotReady` 或 `PublishingResources` | 正在检查目标、等包启用或发布资源。 |
| `False` | `UpdatingFailed` | 本次尝试失败。先读 `message`，再按下文判断是否仍会重试。 |
| `True` | `UpdatingSuccess` | 目标资源已发布。还要检查 MO 主 Deployment、MID 实际工作负载和业务读回。 |
| 没有这条条件 | — | 没有可读的升级记录。核对当前版本、基线和下层资源。 |

例如，目标包安装失败后，旧实例仍可用。下面是保留关键字段的示例。

```yaml
metadata:
  labels:
    middleware.cn/packageversion: "1.0.0"
status:
  state: Available
  conditions:
    - type: Updating
      status: "False"
      reason: UpdatingFailed
      message: "Failed to upgrade package from 1.0.0 to 1.1.0: middleware package installation failed …"
```

[查看成功时 MID 和 MO 的完整 status YAML](examples/upgrade-status.yaml) · [按注解排查失败与重试](troubleshooting_zh.md#mid-和-mo-升级排障)

- `middleware.cn/update` 仍在时，新请求待处理，条件可能仍属于上一次升级。目标包安装被拒后，控制器先记录失败，再清除请求。若已无待处理记录，修复包问题后重新提交。
- 已切包且 `middleware.cn/pending-upgrade` 仍在时，目标版本标签已经写入，资源发布仍待确认。若当前代为 `Updating=False`，先修复 `message` 指出的原因。控制器可接续发布，成功后改为 `True`。保留该注解供控制器恢复。

**混合版本。** OpenSaola v1.6.0 可能不保留升级条件。saola-cli v1.1.0 的 `upgrade --wait` 在目标安装被拒、旧版本仍可用时，MID 和 MO 都可能返回 0。OpenSaola v1.7.0 镜像已内置 Saola CLI v1.2.0。依赖退出码的外部脚本也应将所用 CLI 升级至 v1.2.0。使用旧 CLI 时还要核对原对象 UID、目标版本、基线、请求和发布标记，以及 `status.observedGeneration` 与 `metadata.generation` 是否一致。

**恢复范围。** v1.5.2 的 MID 在同名基线切包后主资源写入失败时，解除故障后仍可能无法继续。v1.6.0 引入的发布记录可让 MID 和 MO 在同一代接续未完成的发布，包括控制器重启后。

在带上述进度记录的版本，前置命令的执行结果和 CUE 输出保存在 MID 所在命名空间的专用 Secret 中。每个 MID 只保留最近一次有前置动作的升级记录。若控制器在命令执行与保存结果之间中断，MID 的原因会显示 `unconfirmed`。此时应先核对命令对外部系统的实际影响，再决定是否重新发起升级。

---

## 升级后验证

升级 operator 或中间件软件包后，请验证系统是否健康。

### 检查 operator Pod 状态

```bash
# Verify the operator pod is running
kubectl get pods -l app.kubernetes.io/name=opensaola -n "$operator_ns"

# Check for any restarts
kubectl describe pod -l app.kubernetes.io/name=opensaola -n "$operator_ns" | grep -A2 "Restart Count"

# Verify the manager image and running image ID on every release Pod
kubectl get pods -n "$operator_ns" -l app.kubernetes.io/instance=opensaola,app.kubernetes.io/name=opensaola -o json |
  jq -r '.items[] | .metadata.name as $pod | .status.containerStatuses[]? | select(.name == "manager") | [$pod, .image, .imageID, .ready] | @tsv'
```

### 验证 CRD 版本

```bash
# List all OpenSaola CRDs
kubectl get crds | grep middleware.cn

# Check stored versions
kubectl get crd middlewares.middleware.cn -o jsonpath='{.status.storedVersions}'
```

### 检查中间件实例健康状态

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

### 检查 operator 日志中的错误

```bash
kubectl logs -l app.kubernetes.io/name=opensaola -n "$operator_ns" --tail=200 | grep -i "error\|fail\|panic"
```

---

## 回滚流程

### 回滚 operator

回退前先核对下方 CRD 与写入历史限制。使用 `helm history` 选定可回退的修订号并设置 `revision`。

```bash
# View Helm release history
helm history opensaola -n "$operator_ns"

# Rollback to a previous revision
helm rollback opensaola "$revision" -n "$operator_ns"

# Verify the rollback
helm list -n "$operator_ns"
kubectl get pods -l app.kubernetes.io/name=opensaola -n "$operator_ns"
```

### CRD 回滚注意事项

默认 Chart 开启 `kubectl.installCRDs`，`pre-rollback` Job 会应用目标修订版随包交付的 CRD。自行管理 CRD 或禁用该钩子时，按实际安装方式处理。

回退到 v1.4.0 前，先让在途恢复完成，确认已采纳的最新值或撤销结果已同步至 `spec.reconcileOverrides`。旧控制器通过这个兼容字段读取采纳结果。切换期间，同一时间只运行一个负责写入的控制器版本。还要核对普通受管资源的写入历史：v1.5.0 起生成的 v2 历史会阻止 v1.4.0 继续更新相应资源。回退 CRD 和镜像不会转换这些历史，详见[写入历史的回退限制](resource-intent_zh.md#回退)。

### 回滚中间件软件包

确认该包、厂商 Operator 与业务数据支持回退到选定版本后，启用经核实的旧版本归档，再切换匹配的 MO 和原 MID，逐阶段检查实际版本、对象和数据。若原归档仍存在且已停用，可以在核实包数据命名空间、名称和版本后，通过安装注解请求重新启用它。

```bash
kubectl annotate secret "$previous_archive" -n "$pkg_ns" middleware.cn/install=true --overwrite
```

确认启用状态和基线归属后再切实例。正在进行的升级应先核实实际包、下层写入和前置动作；移除请求注解没有撤销已完成步骤或恢复旧数据的作用。

---

## CRD 兼容性说明

### CRD 的管理方式

- CRD 通过 pre-install/pre-upgrade Helm hook 进行安装和升级
- 该 hook 使用 `kubectl apply` Job 从 chart 中应用 CRD 清单文件
- 卸载 Helm release 时 CRD **不会被删除**（这是 Helm 对 CRD 的标准行为）

### 向后兼容性规则

下表描述 Kubernetes API 对 CRD 结构的兼容性。对已有写入历史的对象还要验证控制器能否在新模型上继续写：v1.5.2 可能因旧指纹与新模型不同拒绝一次 API 可接受的更新。使用目标平台从已有实例验证实际写入和数据读回。

| 变更类型 | 是否向后兼容？ | 说明 |
|---------|--------------|------|
| 添加新的可选字段 | 是 | 现有资源不受影响 |
| 添加新的必填字段 | 否 | 现有资源将无法通过验证 |
| 移除字段 | 否 | 引用被移除字段的现有资源将丢失数据 |
| 重命名字段 | 否 | 等同于移除 + 添加，需要迁移 |
| 更改字段类型 | 否 | 现有数据可能变为无效 |
| 添加新的枚举值 | 是 | 现有资源不受影响 |
| 移除枚举值 | 否 | 使用被移除值的现有资源将无法通过验证 |

### 破坏性 CRD 变更的迁移步骤

如果新版本引入了破坏性 CRD 变更，请按照以下步骤操作：

1. 备份所有受影响的资源（参见[升级前检查清单](#1-备份所有自定义资源)）
2. 阅读发布说明中的具体迁移指引
3. 应用新的 CRD
4. 使用 `kubectl edit` 或脚本化的 `kubectl patch` 命令迁移现有资源
5. 升级 operator
6. 验证所有资源是否成功 reconcile

---

## 升级故障排查

有关通用故障排查，请参阅[故障排查指南](troubleshooting_zh.md)。

### Operator 升级问题

| 症状 | 可能原因 | 解决方案 |
|-----|---------|---------|
| 新 Pod 卡在 `CrashLoopBackOff` | 缺少 CRD 或配置不兼容 | 使用 `--previous` 参数检查 Pod 日志 |
| CRD hook Job 失败 | RBAC 或网络问题 | 检查 Job 日志：`kubectl logs job/opensaola-install-crds -n "$operator_ns"` |
| 升级后现有资源变为 `Unavailable` | 破坏性 CRD 变更或 reconcile 逻辑变更 | 检查 Condition，查看发布说明 |

### 软件包升级问题

| 症状 | 可能原因 | 解决方案 |
|-----|---------|---------|
| 旧版本 `Available`，目标升级失败 | 目标包安装被拒 | 核对 `Updating.message`、目标 Secret 的 `middleware.cn/installError` 和实际版本 |
| 版本已变，`Updating=False` | 发布步骤失败 | 检查 `middleware.cn/pending-upgrade` 和失败步骤，修复后等待原请求收敛 |
| 新 Baseline 未创建 | Package Secret 缺少 Label 或已损坏 | 检查目标 Secret 的安装错误和包定义；修正内容后用新包版本发布 |

### 延伸阅读

- [故障排查指南](troubleshooting_zh.md) -- 常见问题的详细调试方法
- [技术文档](opensaola-technical.md) -- 升级触发机制（第 8 节）、删除流程（第 9 节）
- [软件包文档](opensaola-packaging.md) -- 软件包格式和 Baseline 系统
