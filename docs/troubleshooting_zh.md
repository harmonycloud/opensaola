[English](troubleshooting.md) | **中文**

# 故障排查指南

适用于本分支的 OpenSaola 控制器和配套 CRD。先确认集群、控制器镜像和实际安装位置。命令使用 `kubectl` 和 `jq`；运行前将尖括号及其内容替换为现场值。若使用 Helm `nameOverride`，请从安装记录确定 Deployment。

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

下文 `<data-namespace>` 取挂载配置中的 `data_namespace`；Helm 的 `config.dataNamespace` 留空时取 release 所在命名空间。业务 Operator 和 MID 可能位于其他命名空间。

## 目录

- [资源状态](#资源状态)
- [常见问题](#常见问题)
  - [Middleware 卡在 "Unavailable" 状态](#middleware-卡在-unavailable-状态)
  - ["no matching MiddlewareOperator found"](#no-matching-middlewareoperator-found)
  - ["package not ready" / "package install failed"](#package-not-ready--package-install-failed)
  - [MID 和 MO 升级排障](#mid-和-mo-升级排障)
  - [Finalizer 阻止删除](#finalizer-阻止删除)
  - [Pod 卡在 CrashLoopBackOff](#pod-卡在-crashloopbackoff)
  - [CustomResource 删除后自动重建](#customresource-删除后自动重建)
  - [字段更新未生效](#字段更新未生效)
  - [Reconcile 暂停与恢复失败](#reconcile-暂停与恢复失败)
  - [MiddlewareAction 未执行](#middlewareaction-未执行)
- [调试命令](#调试命令)
- [检查 Conditions](#检查-conditions)
- [日志配置](#日志配置)
- [仍未解决时提交诊断资料](#仍未解决时提交诊断资料)
- [延伸阅读](#延伸阅读)

---

## 资源状态

先把控制器的发布结果与应用的运行状态分别读出来。

| 观察项 | 如何判读 |
| --- | --- |
| MID/MO `status.state` | `Unavailable` 时先看当前 generation 的失败 Condition，再看 `status.reason`。协调返回错误也可产生 reason。`Updating` 表示升级处理中。`Available` 后继续核对工作负载。 |
| MID `status.customResources` | `phase`、`reason`、`replicas` 来自实际主资源的状态投影。若与现场不符，检查主 CR 的 status，以及所选 OperatorBaseline GVK 的 `statusRules` 和控制器日志。 |
| MO `READY / AVAIL / RUNTIME` | 基线 `spec.deployment` 创建的主 Deployment 决定汇总值；Configuration 发布的辅助 Deployment 分别出现在 `status.operators`。使用 `-o wide` 查看 RUNTIME。 |
| 独立 Action | 有执行步骤时先写 `Updating`，`Available` 或 `Unavailable` 是终态。判断具体业务效果还需查看步骤回执及目标系统。 |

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

`status.observedGeneration` 落后时，控制器尚未确认新规格已处理。修复后分别核对本轮状态、主工作负载就绪和原先失败的业务请求。

---

## 常见问题

### Middleware 卡在 "Unavailable" 状态

先用上面的命令读取本轮失败的 `type`、`reason` 和 `message`。按失败步骤继续定位：

- `TemplateParseWithBaseline`：核对实例的 `middleware.cn/packagename`、该包内的基线及报错中的 `spec.necessary` 路径。集群同名基线可能来自另一包版本。必填项由所选基线决定。
- `BuildExtraResource`：检查失败的 Configuration、目标对象和 Kubernetes API 返回的字段或权限错误。
- `ApplyCluster`：核对实际 GVK、CRD schema、准入结果及目标对象归属。对字段写入或撤回失败，见下文“字段更新未生效”。
- 前置步骤失败时，查看事件和日志中的动作基线、步骤名及错误；条件中若有 `fieldPath`、`expected`、`actual` 或 `next`，依次与现场输入和返回值对照。

```bash
kubectl describe mid <name> -n <namespace>
MID_UID=$(kubectl get mid <name> -n <namespace> -o jsonpath='{.metadata.uid}')
kubectl get events -n <namespace> --field-selector "involvedObject.uid=$MID_UID" --sort-by=.lastTimestamp
kubectl logs -n "$CTRL_NS" -l "$SEL" -c manager --since=30m --tail=200 --prefix=true
```

---

### "no matching MiddlewareOperator found"

业务主 CR 已创建但无人协调，或诊断提示 `get operatorBaseline error` / `gvkName … not exist` 时，先查所选基线和目标 GVK。`middleware.cn/nooperator=true` 的 MO 由控制器正常跳过；直接发布原生资源的基线按 `spec.gvk` 定位。

```bash
kubectl get mid <name> -n <namespace> -o json |
  jq '{package:.metadata.labels["middleware.cn/packagename"],baseline:.spec.baseline,operator:.spec.operatorBaseline}'
kubectl get mo -A -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,BASELINE:.spec.baseline,READY:.status.ready'
kubectl get mob <operator-baseline-name> -o json | jq '.spec.gvks[] | {name,group,version,kind}'
```

MID 或其 MiddlewareBaseline 中的 `operatorBaseline.name` 对应 MO 的 `spec.baseline`，`gvkName` 对应 MOB 的 `spec.gvks[].name`。核对包版本、主 Deployment 是否就绪，以及业务 Operator 的实际监听命名空间和权限。

---

### "package not ready" / "package install failed"

包安装从数据命名空间里的包 Secret 开始。新包使用小写 `middleware.cn/project=opensaola`，控制器也识别历史标签值 `zeus-operator`。先确认实际包名和数据命名空间，再查启用结果。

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

- 列表为空时按已知 Secret 名直接查标签。`install` 是安装请求，处理结束后可被清除；`enabled=true` 表示已启用。
- `installError` 指出归档解析或资源发布的错误，`installDigest` 标识对应内容。修复包内错误并按正常安装流程提交修正版；仅重复提交同一损坏内容无法消除终态错误。
- 切换版本中断或卸载报错时，核对同组件各包的启用状态、`uninstallError` 及现有定义的 `middleware.cn/packagename`。控制器根据切换记录恢复，并在卸载前核对定义归属。按日志处理故障，保留仍属于其他版本的定义。

---

### MID 和 MO 升级排障

以下命令只读取状态。按实际环境设置 `ns` 和 `name`，检查 MO 时将 `kind` 改为 `mo`。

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

| 现场 | 下一步 |
|---|---|
| `requested` 仍有值 | 请求尚未处理完。`PackageNotReady` 时检查目标组件与版本是否唯一匹配、目标 Secret 是否启用、目标基线是否存在。MO 对目标包不可用有独立的 50 秒等待窗口。 |
| 请求已清除，`publishing=false`，旧版仍为 `Available` | 若 `UpdatingFailed` 指向本次目标，升级失败。查目标包的 `middleware.cn/installError`。修正安装问题，确认目标包已启用后再提交。 |
| `publishing=true`，版本已变 | 正在发布。当前代 `Updating=False` 表示上次尝试失败，检查 `message` 和对应步骤的条件。修复后等控制器继续，保留 `pending-upgrade` 注解。 |
| `UpdatingSuccess`，业务仍不可用 | 先核对是否为本次目标，再看 MO 的 `ready`、`runtime` 和主 Deployment，或 MID 的 `customResources.phase`、Pod、就绪端点与业务读回。 |

参数修改后仍可能看到历史结果，旧控制器也可能没有这条条件。只移除注解不会撤销已完成的写入。详见[升级结果](upgrade-guide_zh.md#升级结果)。

---

### Finalizer 阻止删除

MID/MO 带有 `deletionTimestamp` 时，控制器先清理依赖，再移除自己的 finalizer。下列命令以 MID 为例；MO 使用 `mo` 及其实际名称和命名空间。

```bash
kubectl get mid <name> -n <namespace> -o json | jq '{
  deleting:.metadata.deletionTimestamp,uid:.metadata.uid,finalizers:.metadata.finalizers,
  pending:.status.pendingConfigurationWrite,
  inventory:[.status.renderedConfigurationResources[]? |
    {configurationName,group,version,kind,namespace,name,resourceUID,disablePolicy}]}'
kubectl logs -n "$CTRL_NS" -l "$SEL" -c manager --since=30m --prefix=true --tail=-1 |
  grep -Ei 'finalizer|cleanup|delete'
```

1. 确认控制器就绪。按清单中的 GVK、命名空间、名称和 UID 检查真实资源，再核对主 CR；MO 还要检查主 Deployment 及 RBAC。一次 `kubectl get all` 无法覆盖卷、ConfigMap、集群级对象及自定义资源。
2. `pendingConfigurationWrite` 记录发布中断时的在途写入。确认 MID/MO 的 CRD 也已更新。删除优先采用已发布的对象身份；动态模板缺少可用记录、且无法从身份字段定位时，完整渲染确认零对象可以跳过；渲染报错或确有输出却无法定位时，按日志修复，保留 finalizer 供重试。
3. 配置不再渲染时，清单中的 `disablePolicy` 决定停用清理。删除 MID/MO 时另查 `middleware.cn/configurationDeletePolicy` 和实际 ownerReferences；对预期保留的对象核对 UID、归属及数据。
4. 优先恢复控制器、权限或清理输入，让控制器正常收尾。人工解除仅用于已确认依赖处置完毕的应急情况，只移除该对象对应的一项（MID 的 `middleware.cn/middleware-cleanup` 或 MO 的 `middleware.cn/middlewareoperator-cleanup`），保留其他控制器的 finalizer。

---

### Pod 卡在 CrashLoopBackOff

先确定受影响的是 OpenSaola、业务 Operator 还是业务实例的 Pod。使用该 Pod 的命名空间和容器名读取退出记录。

```bash
kubectl describe pod <pod> -n <pod-namespace>
kubectl get pod <pod> -n <pod-namespace> -o json |
  jq '[.status.initContainerStatuses[]?,.status.containerStatuses[]? | {name,restartCount,state,lastState}]'
kubectl logs <pod> -n <pod-namespace> -c <container> --previous --tail=100
```

对 `OOMKilled` 核对容器内存限制和实际用量。对拉取镜像或探针失败，读取该 Pod 的事件。若一直 `Pending`，核对调度条件和 PVC 绑定；若报告 GVK 未注册，按报错的组、版本和 Kind 核对 CRD 的 `Established` 条件以及对应 Chart 或包的 CRD 安装结果。

---

### CustomResource 删除后自动重建

主 CR 被删除且 MID 正常托管时，删除事件触发重建，并有每 5 分钟一次的只读存在性检查兜底。主资源存在时只核对身份。目标缺失时按当前期望和有效 override 安全重建；该路径不重新发布 Configuration，也不执行带外部副作用的前置动作。

- 主 CR 仍缺失时，检查 MID 的 UID、删除/暂停状态以及 `ApplyCluster`。`PrimaryResourceCheckFailed` 提示读取、归属或安全渲染失败（例如 PreAction 需要 CMD/HTTP）；`PrimaryResourceRebuildFailed` 提示创建、写入历史或恢复监听失败。修复后同一 generation 可以重试。
- 对有状态业务，检查保留卷及实际数据。自动重建主对象不能恢复已经删除的数据；Job 等一次性不可变目标不走此重建流程。
- 如需直接维护主 CR，先按[暂停与恢复步骤](#reconcile-暂停与恢复失败)暂停所属 MID。永久退役前，核对该 MID 的删除和数据保留策略。

---

### 字段更新未生效

从失败的 `ApplyCluster` 或 `BuildExtraResource` 的消息、相关事件和实际目标对象入手，对照本次渲染的声明、目标 UID、现场值与报错字段路径。

| 线索 | 下一步 |
| --- | --- |
| `causeCategory=Conflict`，消息为 `resource intent deletion blocked` | 上次声明的字段已被外部改写或被其他写入方保护，撤回会阻断该目标的整次写入。查清字段责任，再协调外部修改或修正期望配置。 |
| `causeCategory=Validation`，声明或删除未落实 | 检查 CRD schema、准入修改，以及 dry-run 或实际写入响应中指出的字段。修复有差异的声明后复查。 |
| `ResourceIntentPreserved` 事件 | 查看事件指出的外部字段和实际值。该事件可与成功发布同时出现，不能单凭它判断整次更新失败。 |

控制器在 owner 命名空间保存期望历史。保留这些记录供重试；核实同一目标的结果后，再检查其他目标及业务滚动。[字段写入与恢复机制](resource-intent_zh.md)

---

### Reconcile 暂停与恢复失败

**症状**：暂停期间需要修改 MID 主 CR，或设置恢复策略后 MID 仍保持暂停/显示 `ReconcileAdoption=False`。

**检查**：

```bash
kubectl get mid <mid-name> -n <namespace> -o json | jq '{
  pause: .status.reconcilePause,
  conditions: [.status.conditions[]? | select(.type == "ReconcilePaused" or .type == "ReconcileAdoption")]
}'
```

**处理**：

- 开始修改前，必须同时确认 `ReconcilePaused=True`、`.status.reconcilePause.snapshotSecret` 指向同命名空间的有效 Secret，以及 `ReconcileAdoption` 不存在或不为 `False`。Secret 保存暂停开始时的实际主 CR `spec` 和暂停前的 overrides，status 只保存引用、身份及 hash 等信息。
- `merge` 比较暂停开始与恢复前的实际 `spec`，只将期间的增删改应用到当前期望。期间变化的路径采用当前 CR 值，即使同一路径也修改了 MID；其余 MID 期望保留。暂停前已存在且未变化的默认值和漂移不被采纳。
- `ReconcileSnapshotFailed`、`ReconcileAdoptionFailed` 或其他 `ReconcileAdoption=False` 情况均保持暂停，按 `message` 修复主 CR 缺失、目标身份、Secret 读写或校验、schema、期望态渲染或 Kubernetes 大小限制等问题后重试。Secret 缺失或无效时，恢复不会自动重拍快照；旧 `desiredSpec` 会话的处理见 Runbook。
- 暂停捕获直接读取实际 CR，不重放 PreAction。`merge` 恢复渲染当前期望时，才在内存副本中重放 PreAction，且每一步都必须有非空 CUE；需要执行 CMD、HTTP 等非 CUE 操作的步骤不支持 `merge`。应改为纯 CUE 预动作、将结果固化为显式期望态，或仅在明确接受覆盖暂停期间改动时使用 `apply`。
- 仅明确接受覆盖暂停期间主 CR `spec` 变更时才使用 `resume-policy=apply`；不要直接移除 `suspend-reconcile`。
- MO 不执行主 CR 变更采纳：更新其期望配置后移除 `suspend-reconcile` 即恢复普通 reconcile。关联 MID 需单独处理。

完整命令和边界见[Reconcile 暂停与恢复 Runbook](reconcile-suspension_zh.md)。

---

### MiddlewareAction 未执行

```bash
kubectl get ma <name> -n <namespace> -o json | jq '{
  middleware:.spec.middlewareName,baseline:.spec.baseline,package:.metadata.labels["middleware.cn/packagename"],
  state:.status.state,reason:.status.reason,steps:[.status.conditions[]? | {type,status,reason,message}]}'
kubectl get mab <baseline-name> -o json |
  jq '{package:.metadata.labels["middleware.cn/packagename"],type:.spec.baselineType,steps:[.spec.steps[]?.name]}'
```

- **state 为空且基线读取报错**：包 Secret 暂时读不到时，控制器返回错误并重试。检查 Action 的包名、数据命名空间和读取权限。同名 MAB 需匹配包标签；找不到匹配的集群定义时，控制器还会从指定包查找。
- **`Unavailable` 且 `Checked=False`**：若消息指出指定包中没有该动作，已是终态；修正包或基线后，按需新建 Action。独立 Action 使用可独立执行的基线，`PreAction` 由 MID/MO 发布流程驱动。显式空步骤列表是合法空操作。
- **有步骤的 Action 显示 `Updating`**：控制器在第一步之前记录执行中。若中断恢复后出现 `ExecutionOutcomeUnknown`，先核实目标系统是否已执行；控制器不会自动重放。确需再执行时使用新名称，保留原回执。
- **HTTP 步骤失败**：查看 `STEP-<步骤名>` 的消息及最终响应码。仅 2xx 成功，其他状态会停止后续步骤。Action 成功后仍要从目标系统核实操作效果。

---

## 调试命令

### 按 CRD 快速参考

| 资源 | 简称 | 作用域 | 列出全部 | 查看详情 | 检查状态 |
|------|------|--------|---------|---------|---------|
| Middleware | `mid` | Namespaced | `kubectl get mid -A` | `kubectl describe mid <name> -n <ns>` | `kubectl get mid <name> -n <ns> -o jsonpath='{.status.state}'` |
| MiddlewareBaseline | `mb` | Cluster | `kubectl get mb` | `kubectl describe mb <name>` | `kubectl get mb <name> -o jsonpath='{.status.state}'` |
| MiddlewareOperator | `mo` | Namespaced | `kubectl get mo -A` | `kubectl describe mo <name> -n <ns>` | `kubectl get mo <name> -n <ns> -o jsonpath='{.status.state}'` |
| MiddlewareOperatorBaseline | `mob` | Cluster | `kubectl get mob` | `kubectl describe mob <name>` | `kubectl get mob <name> -o jsonpath='{.status.state}'` |
| MiddlewarePackage | `mp` | Cluster | `kubectl get mp` | `kubectl describe mp <name>` | `kubectl get mp <name> -o jsonpath='{.status.state}'` |
| MiddlewareAction | `ma` | Namespaced | `kubectl get ma -A` | `kubectl describe ma <name> -n <ns>` | `kubectl get ma <name> -n <ns> -o jsonpath='{.status.state}'` |
| MiddlewareActionBaseline | `mab` | Cluster | `kubectl get mab` | `kubectl describe mab <name>` | `kubectl get mab <name> -o jsonpath='{.status.state}'` |
| MiddlewareConfiguration | `mcf` | Cluster | `kubectl get mcf` | `kubectl describe mcf <name>` | `kubectl get mcf <name> -o jsonpath='{.status.state}'` |

### Operator 日志

使用开头从控制器 Deployment 读取的标签选择器，采集所有副本的 manager 日志。交接时记录故障时间和时区、实例 UID、generation、Condition 消息与业务验证结果；分享前移除令牌、密码和业务数据。

```bash
kubectl logs -n "$CTRL_NS" -l "$SEL" -c manager --since=30m --prefix=true --tail=-1
kubectl logs -n "$CTRL_NS" -l "$SEL" -c manager -f --prefix=true
```

### Package 相关检查

定位数据命名空间、启用状态和安装错误，见[包安装排查](#package-not-ready--package-install-failed)。按实例的包名列出当前可见的基线与 Configuration：

```bash
kubectl get mb,mob,mab,mcf -l middleware.cn/packagename=<package-name>
```

---

## 检查 Conditions

Conditions 提供了任何 OpenSaola 资源最详细的诊断信息。每个 condition 代表 reconcile 流程中的一个步骤。

### 读取 conditions

```bash
kubectl get mid <name> -n <namespace> -o json | jq '.status.conditions // []'
kubectl get mid <name> -n <namespace> -o json | jq '
  .metadata.generation as $g | .status.conditions[]? | select(.observedGeneration==$g and .status=="False")'
kubectl get mid <name> -n <namespace> -o json | jq '.status.conditions[]? | select(.type=="Checked")'
```

### Condition 类型及其含义

| Condition | 用处 |
| --- | --- |
| `Checked` | 控制器或基线的初步检查；后续渲染与发布另有步骤。 |
| `TemplateParseWithBaseline` / `BuildExtraResource` | 分别定位基线合并渲染、Configuration 对象发布。 |
| `ApplyRBAC` / `ApplyOperator` | MO 的权限对象和主 Deployment 的应用结果。 |
| `ApplyCluster` | MID 主 CR 的发布、更新或重建结果。 |
| `STEP-<步骤名>` / `ExecuteAction` | 独立 Action 的步骤回执；执行结果不确定时查 `ExecuteAction` 的 reason。 |
| `Updating` | MID 或 MO 最近一次包升级的进度或结果。结合版本、请求和发布记录区分失败与重试。 |
| `ReconcilePaused` / `ReconcileAdoption` | 下层写入暂停，以及 MID 主 CR 变更采纳结果；MID 还须确认快照 Secret。 |

### Condition 状态值

`True`、`False`、`Unknown` 需要和具体的 type、reason、message 一起读。例如 `ReconcilePaused=True` 表示已暂停，`Updating=Unknown / PackageNotReady` 表示等包，`ExecuteAction=Unknown / ExecutionOutcomeUnknown` 表示需核实目标系统。

---

## 日志配置

OpenSaola 的日志可以通过 Helm values 或编辑 operator 的 ConfigMap 进行配置。

### Helm values

```yaml
config:
  # 日志级别: 0=debug, 1=info, 2=warn, 3=error
  logLevel: 0
  # 日志格式: "console"（人类可读）或 "json"（结构化）
  logFormat: "console"
  # 日志文件路径（默认 logs/opensaola.log，空字符串禁用文件日志）
  logFilePath: "logs/opensaola.log"
```

### 运行时更改日志级别

Helm 管理的安装优先通过当前 release 的 values 更新 `config.logLevel`。若现场需临时调整，使用开头从 Deployment 的 `opensaola-config` 卷读取的实际 ConfigMap 名称。将 `config.yaml` 内的 `log.level` 改为 `0`，经滚动重启生效；采集完恢复原值并再次确认 rollout 完成。

```bash
kubectl get configmap "$CM" -n "$CTRL_NS" -o json | jq -r '.data["config.yaml"]'
kubectl edit configmap "$CM" -n "$CTRL_NS"
kubectl rollout restart deployment/"$CTRL" -n "$CTRL_NS"
kubectl rollout status deployment/"$CTRL" -n "$CTRL_NS"
```

### 故障排查建议日志级别

- **Level 0 (debug)**：调查协调过程时临时启用，可查看额外的资源事件和调试日志。
- **Level 1 (info)**：默认级别。显示 reconcile 事件、状态转换和关键操作。
- **Level 2 (warn)**：仅显示警告和错误。系统稳定时在生产环境中使用。
- **Level 3 (error)**：仅显示错误。用于过滤噪音、专注于故障排查时使用。

---

## 仍未解决时提交诊断资料

如果前面的示例未能恢复业务，请在再次重启、删除、重试 Action 或切换版本**之前**保存现场。故障已恢复也可提交，注明恢复时间和触发变化。每次提交围绕一个故障时间窗和一个受影响实例；多个实例出现相同问题时选一个代表，注明影响总数。有同版本的正常实例时可附上对照。业务中断时，可先用影响范围、首次异常时间、对象身份和一条带时间的原始错误开单，其余附件陆续补到同一工单。

### 工单正文与最小资料

把下面的模板复制到工单和本次采集目录的 `share/incident.md`，用现场值替换方括号。

```text
影响及联系人：[环境代号、受影响实例数、读写或访问影响、是否持续、临时绕行办法、联系人]
时间线（含时区）：[最后正常 → 首次异常 → 最近一次异常 → 恢复；采集时间、出现频率]
版本：[Kubernetes 服务端、OpenSaola 控制器镜像 tag 和运行中 imageID、安装方式及 release；
      若使用 CLI 则填 CLI 版本；中间件组件、包版本、应用版本]
关联对象：[MID、MO、包 Secret、主 CR，如涉及动作再填 Action；各自的命名空间、名称和 UID]
触发及原始错误：[操作入口、最小步骤、非敏感参数、预期与实际结果、错误原文或状态码]
业务验证：[时间、探测来源、操作及结果，例如只读查询超时；恢复后复测结果]
变更和尝试：[近期变更、执行过的指南步骤和结果、每次重试或重启的时间]
附件及缺项：[对象状态和事件、各控制器副本日志、专项资料；保留字段路径、reason 及关联 ID；
            哪些资料缺失、原因和能否补采]
```

### 只读采集

在有 `kubectl`、`jq` 的终端新开一个 Bash 会话，按顺序执行下面三段，在本地创建仅当前用户可读的案件目录。先用 `kubectl config current-context` 确认目标集群。将 `CTRL_NS/CTRL` 换为 OpenSaola Deployment 所在命名空间和名称；`NS/MID` 是受影响实例，`MO_NS/MO` 是关联的业务 Operator；`DATA_NS` 取实际 `data_namespace`。可选名称留空即跳过，例如安装包阶段尚无 MID 时把 `MID` 留空。`PKG` 留空会尝试从 MID 的包标签读取。仅排查安装包时，直接把 `PKG` 填为该包的 Secret 名。

把 `START` 设为首次异常前约 15 分钟的 RFC 3339 时间（例如 `2026-12-02T09:45:00+08:00`，请替换为实际时间）；未知时留空，先取最近一小时。kubectl 收集起点到采集时刻的可用日志，工单另记结束时间。若问题仍在发生，可另开一个采集目录记录恢复后的状态。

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

下面的函数只将选定字段写入 `raw/`。`obj` 的四个参数依次是本地文件简称、资源类型、对象名和命名空间；集群级对象最后一项传 `''`。每个不同对象使用不同简称。`podlogs` 收集指定容器的带时间戳日志，如果该容器有重启，还取上一轮日志。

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

采集控制面、实例和包。命名空间级对象按 UID 保存事件和原始时间。对使用标签选择器的 Chart Deployment，逐个采集匹配的控制器 Pod 日志；如自定义了选择器表达式，按实际 Pod 名调用 `podlogs`。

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

检查 `raw/collection.tsv`（文件名和退出码）、`raw/errors.txt`、`raw/controller-pods.txt` 及各日志的首末时间。空文件、空事件列表或退出码非零，均不能证明故障期间没有异常。若控制器列表为空，按已知 Pod 名运行 `podlogs "$CTRL_NS" 实际Pod名 manager`。遇到 Forbidden、NotFound、日志轮转、Pod 已重建或无法使用终端时，在摘要写明缺项、对象身份及原始报错；可请有现成只读权限的运维按相同范围导出。已消失 Pod 的日志从集中日志系统按**原 Pod 名/UID、容器和故障时间窗**提取；只有控制台时，导出同样的状态、事件和带时间戳的错误上下文。优先交已有证据，无需为了补齐材料重演有副作用的操作。

### 按故障追加资料

只运行与现象对应的查询，替换所有尖括号占位符。对于字段问题，下列函数可保留路径、值和字段是否存在；参数路径采用 JSON 数组，例如 `["spec","replicas"]`。只选故障相关且可披露的字段，敏感值改用类型或脱敏示例。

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

| 故障 | 在同一 Bash 会话追加哪些材料 |
| --- | --- |
| OpenSaola 控制器未就绪 | 附已采集的控制器 Deployment、Pod 状态和事件、重启原因、声明镜像和运行镜像 ID、manager 本次及上一次日志。注明实际 release、挂载的 ConfigMap 名及 `data_namespace`。尚未创建 Pod 时，提供 Deployment 事件；已生成 ReplicaSet 时用 `obj controller-rs rs <ReplicaSet名> "$CTRL_NS"` 补其事件。API 本身不可用时，先记录时间、客户端原始错误和已有平台日志。 |
| 包不可见、安装/升级/卸载失败 | 对源包和目标包分别执行 `obj target-package mp <目标包名> ''`、`obj target-secret secret <目标包名> "$DATA_NS"`（源包换简称）。给出组件、完整版本、是否启用、安装/卸载错误、摘要及对应 MB/MOB/MCF 的包标签。附脱敏后的原始操作命令和包文件 SHA-256（若手边有原制品），不附包 Secret 内容。 |
| MID/MO 异常、字段未生效、GVK 或权限错误 | `obj baseline mb <基线名> ''`、`obj operator-baseline mob <Operator基线名> ''`、`obj primary <资源复数.组> <主CR名> "$NS"`。附最小脱敏的 MID/MO 声明或变更前后差异、基线/GVK 条目及实际字段。例如 `save live-field.json field_evidence <资源复数.组> <主CR名> "$NS" '["spec","replicas"]'`；对上游声明用其实际路径另存。CRD/准入异常补对应版本 schema 片段、API 拒绝原因；权限异常补实际 ServiceAccount、verb、资源和作用域。附带 `Conflict` / `Validation` 的完整字段路径、对应事件及现场值。 |
| 工作负载未就绪、业务无法访问 | `obj mo-deploy deploy "$MO" "$MO_NS"`（基线创建主 Deployment 时），另取出错的业务 Deployment/StatefulSet；`podlogs <命名空间> <Pod名> <容器名>` 分别用于业务 Operator 和故障 Pod 的相关容器。附 Pod→工作负载归属链、镜像/运行镜像 ID、重启与退出原因。PVC Pending 附 `obj claim pvc <卷名> "$NS"`、StorageClass 名和供应/调度事件。网络问题用 `obj service svc <服务名> "$NS"` 和 `save endpoints.json endpoint_summary "$NS" <服务名>` 保存 Service 端口、selector 和各 EndpointSlice 的就绪情况，附一次脱敏探测的时间、来源及错误。MO 汇总异常时，一并附主 Deployment 与辅助 Deployment 名称及各自状态。 |
| 删除卡住、暂停/恢复失败、主 CR 消失 | 附故障前后 owner UID、generation、最终器、删除时间、策略、已登记资源及当前现场对象身份。`obj config mcf <配置名> ''`；快照已登记时用 `obj pause-secret secret <快照名> "$NS"` 取归属和 immutable 标记。附暂停/恢复时间、策略、Condition 和改动路径。主 CR 已消失时注明原 UID、最后出现时间及 PVC 现状。保留在途的 `pendingConfigurationWrite`、重建失败的 `ApplyCluster` reason/message；没有该记录也注明。 |
| Action 未执行或结果不符 | `obj action ma <Action名> "$NS"`、`obj action-baseline mab <动作基线名> ''`。附目标 MID、动作步骤名/类型、每步 Condition、目标系统同期日志和结果；HTTP 仅提供方法、脱敏路径和最终响应码。遇到 `ExecutionOutcomeUnknown` 时注明目标是否已执行，以及判断依据。 |

### 脱敏、打包与提交

1. `raw/` 留在现场。先在本地核查对象名、UID、时间窗和采集失败项。将有关文件的**已审阅、脱敏副本**及填好的 `incident.md` 放入 `share/`。日志保留首个错误前后的完整上下文、时间戳和关联 ID；同一对象、主机或租户在各文件使用同一代号。移除无关租户的记录，附上已审阅的采集清单、失败原因和日志时间窗，便于支持人员区分漏传与采集失败。
2. 检查日志和事件的自由文本、命令参数及 URL 查询串。移除口令、令牌、Cookie/Authorization、私钥、带密码的连接串、真实请求/响应体和业务数据。不要将 kubeconfig、Secret `data/stringData`、包归档、暂停/字段历史 Secret 内容、整份 Helm values、环境变量或数据库转储放入工单。只取相关非敏感配置差异和事件片段。错误输出本身也需脱敏。
3. 将下列命令生成的压缩包及 SHA-256，通过双方约定的工单附件或受控文件渠道提交。展开清单应只有 `share/` 下的摘要和已审阅资料。工单正文同时写影响范围、首次异常时间和未采到的材料，方便支持人员即刻开始定位。示例适用于 GNU tar 或 bsdtar。若现场工具或附件限制无法打包，可将已审阅文件逐个附到同一工单并列明文件名。

```bash
if [[ -s "$CASE/share/incident.md" ]]; then
  COPYFILE_DISABLE=1 tar --no-xattrs --no-acls --exclude='.*' -czf "$CASE.tgz" -C "$CASE" share &&
    tar -tzf "$CASE.tgz" &&
    { if command -v sha256sum >/dev/null; then sha256sum "$CASE.tgz"; else shasum -a 256 "$CASE.tgz"; fi; }
else
  printf 'Complete share/incident.md and review the selected files first.\n' >&2
fi
```

## 延伸阅读

- [技术文档](opensaola-technical.md) -- 架构、CRD 字段参考、reconcile 流程、状态机细节、标签/annotation 约定
- [Package 文档](opensaola-packaging.md) -- Package 格式、baseline 系统、action 系统、配置模板、Redis 案例研究
- [Reconcile 暂停与恢复 Runbook](reconcile-suspension_zh.md) -- MID/MO 暂停、恢复、变更采纳、失败处理与验收命令
