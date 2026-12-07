# 五种中间件的生命周期回归

本组用例面向从标准包创建实例并原地升级的用户。每种中间件使用独立的本机 Kind 集群。集群内安装本工作树的 CRD，在本机运行本工作树编译的 manager。实例从 Saola CLI 或公开的 Kubernetes API 操作，服务端通过包交付的 Service 和客户端验收。下表描述可执行的断言，某次执行结果以该次 JSON 回执为准。

[原包矩阵](middleware-matrix.md)中的 Nacos 2.5.1、3.0.3 在 Pod 重建后通过 Service 读回重建前写入的同一 dataId，并在两侧验证 SDK 配置与服务发现。旧 Kafka 挂载用例在首次发布、撤回和恢复挂载后三次消费同一条 SCRAM 消息。[Redis 字段专项](field-workload-tests_zh.md)在两轮滚动及历史回收后读回同一 key，并验证删除结果。原包矩阵未收录 PG、MySQL，Redis 字段专项使用单副本 Deployment。下面的五包用例验证各自标准包的完整用户流程。

## 中间件与处理流程

表中的源和目标均为适配包版本。每条升级用例保留两包共同支持的服务版本、实例拓扑和已写入的数据，依次验证启用目标包、升级 Operator、升级原 MID。

| 中间件及实例基线 | 源包 → 目标包 | 发布与就绪后的业务断言 | 配置变更 | 备份与数据恢复 |
| --- | --- | --- | --- | --- |
| Redis，`redis-sentinel` | 2.20.4-1.1.0 → 2.21.0-1.0.0 | 7.2.4，两个数据节点、三个 Sentinel。核对读写端的主从角色；Sentinel 报告另外两个 Sentinel、一个副本，且 CKQUORUM 成功。通过写 Service 写入唯一 key，从两端取得同值 | 参数 Action 调整 `timeout`，通过各数据 Pod 的 `CONFIG GET` 回读 | 用 Redis `DUMP` 取得原始二进制记录，删除并确认 key 消失，经 `RESTORE` 恢复，主从读回。范围为单 key |
| PostgreSQL，`postgresql-master-slave` | 2.9.1-1.0.1 → 2.9.1-1.0.3，目标锁定标准 dev 提交 `13137bbc` | 16.13，两个实例。按写、读 Service 核对主从角色，写入独立表并从两端查询 | 用包的 `pre-pgsql-parameters` 调整 `work_mem`，验证原生 CR 和两端 `SHOW work_mem` | 客户端表级 `pg_dump` 与包内逻辑备份分别验收。后者要求真实 CronJob、Job 和 S3 归档，从归档提取本次表数据，删行后恢复并在主从读回 |
| MySQL，`mysql-master-slave` | 1.15.3-1.0.1 → 1.16.2-1.0.0 | 8.0.39，两个实例。从读写 Service 核对 `@@read_only`，建表写入并从两端查询 | 参数 Action 调整 `wait_timeout`，查询每个数据 Pod 的全局值 | 提交真实 `MysqlBackup`，等 Job 与 S3 归档完成，再写一行。用所选归档新建 MID，要求 PVC 独立、备份前的行存在，备份后的行缺失 |
| Kafka，`kafka-cluster` | 1.16.2-1.0.1 → 1.17.0-1.0.0 | 复用 ZooKeeper 模式的 3.9.1，等 ZooKeeper 会话和 chroot 可读、三个 broker Ready。通过 SASL Service 以 `acks=all` 写入一条消息，从同一分区、偏移读回，要求三个 ISR | MID 将 broker CPU limit 从 1 改为 2，核对 Kafka CR、StatefulSet 与三个 Ready Pod | 不适用。该包的数据安全操作为空步骤，MirrorMaker 提供复制，当前基线未提供可恢复的快照 |
| Nacos，`nacos-embedded-standalone` | 1.6.1-1.0.0 → 1.6.1-1.1.0 | 2.5.1 单实例。先查新 dataId 得 404，再发布配置并注册持久服务，从 HTTP Service 校验正文和发现结果 | MID 将 CPU limit 从 1 改为 2，核对 Nacos CR、StatefulSet 与 Ready Pod | 通过 2.5.1 配置 API 将本次 dataId 导出为 ZIP，核对归档正文，删除至 404 后，从同一 ZIP 导入并读回。整实例与服务注册的归档恢复不适用，包未交付该能力 |

Redis、PG、MySQL 包中空步骤的 `datasecurity` Action 不提供可读回的备份。表中分别使用其实际协议或厂商 Operator 接口。PG 的 ARM64 用例通过包公开的 preAction 显式选择当前镜像具备的扩展，并使用测试命名空间内的专用 S3。

Kafka 的 1.17.0 新建 4.3.2 默认采用 KRaft。本用例按目标包文档的存量升级入口保留 3.9.1、当前基线、ZooKeeper 和数据卷。

MO 升级按控制器契约保留 Globe 和 PreActions，其他字段从目标基线重新生成。PG 在目标版本上重新声明本次 S3 参数，等 OperatorConfiguration 和滚动后的 Operator 实际读取该端点，才启用定时备份。[Operator 升级契约](opensaola-technical.md)

## 每种中间件的操作与断言

每行从上一行已满足的条件开始。Redis 在换包前验证备份。PG、MySQL 和 Nacos 在升级后读回原始数据，再验证恢复。每次业务回读使用初次写入的标记。

| 用例 | 前置条件 | 操作顺序 | 预期与证据 |
| --- | --- | --- | --- |
| 包解析与基线选择 | 两个明确的 Git 修订、兼容的 CLI、已安装 OpenSaola 的独立 Kind 集群 | 从各自提交导出原包，分别 validate、build，安装源包 | 两包摘要不同。已安装 Secret 中的归档与本次构建 SHA-256 一致。MP 当前代 Checked，目录清单与源包一致。MB、MOB 属于活动 MP，MB 引用的 MOB 名和 GVK 对应 |
| 误将 Operator 实例名填作基线名 | 源包已安装，确认该实例名尚未占用且没有同名 MOB | 用源 MO 清单，仅将 spec.baseline 改成 metadata.name，调用 saola create | CLI 非零，诊断列出找不到的 MiddlewareOperatorBaseline，API 中没有留下 MO。随后使用原清单创建 |
| 创建 Operator | 源包、MB、MOB 已收敛。包声明的 Operator 镜像可拉取或已按原标签缓存，支持节点架构 | 用公开 MO 清单创建，再等实际 Deployment rollout | MO 匹配包版本，Checked、ApplyOperator 成功，主 Deployment 属于该 MO，期望副本全部更新、Ready、Available。记录 Deployment UID 与镜像，核对声明的 ServiceAccount 与 RBAC |
| 创建实例与状态收敛 | Operator Ready，实例镜像可用，StorageClass 能供卷。Kafka 另需 ZooKeeper 客户端已成功读回 chroot | 发布 MID，等当前代 Checked、ApplyCluster、Available 和运行相位 Running，再执行表中的业务写读 | MID 选择指定包、MOB 和 GVK，主 CR 由 MID 持有。核对 StatefulSet 当前代、目标修订、全部数据 Pod 的 Ready、归属与 CPU 请求，记录已挂载卷的 UID。通过客户端得到原始数据或消息 |
| 卸载使用中的包 | MO、MID 均在使用源包，服务写读已成功 | 调用 `saola uninstall`，随即检查活动包和原数据 | 返回非零，错误列出实际 MO 和 MID。包仍启用，原数据可读 |
| 变更配置 | 已记录初始配置及业务标记 | 分别按上表通过 MID 或结构化 MiddlewareAction 修改，等待当前代协调或 Action 的成功步骤，再回读 | 原生资源、各数据节点及协议返回期望值。一次性 Action 按本次 UID 定位，随后删除 |
| 暂停和恢复 MO | 主 Deployment 已就绪，业务标记已写入 | 暂停 MO 并等待应答，修改 MO 期望的 minReadySeconds，等待新代 ReconcilePaused，然后解除暂停 | 暂停时 Deployment 保留旧值，恢复后原 UID 的 Deployment 应用新值并再次 Ready。暂停与恢复两个时点都能从实例服务读回原数据 |
| 暂停和恢复 MID | 已有业务数据、主 CR 健康 | 暂停并等待持久快照，修改 MID 的 CPU 请求，等待新代 ReconcilePaused，回读服务，再选 apply 恢复 | 快照 Secret 有数据、不可变、归属 MID。暂停中主 CR 仍为旧值，恢复后用新值收敛，快照清除，两次业务回读均成功 |
| Nacos 遗漏恢复策略 | 暂停已应答，快照有效，新的 CPU 请求已排队 | 单独移除暂停注解；观察诊断和主 CR，再明确设置 apply | 当前代 ReconcileAdoption=False，原因 ReconcileAdoptionFailed，仍为 ReconcilePaused，快照和旧 CPU 均保留。明确恢复后才落实新 CPU |
| PG 合并维护变更 | 已用 pre-pgsql-parameters 设置 work_mem 并从两个 Service 读回，实例及主从就绪 | 再次暂停并取得不可变快照；在原生 PostgreSQL CR 把 work_mem 改为 12MB，等待两端 SHOW 生效，设置 resume-policy=merge | MID 自行恢复，在 status.reconcileOverridesSecret 指向所属不可变 Secret；暂停快照清除。原生 CR 和主从保留 12MB，初始行仍可读 |
| 原地升级 | 两个修订支持当前拓扑和服务版本 | 安装目标包，确认 MO、MID 仍引用源包并读回业务数据。升级 MO，等 Deployment Ready，再从源版本 MID 读回。最后升级 MID，等当前代和运行相位收敛 | 三个阶段均能读回最初写入的数据。目标包启用，MO、MID 都选中目标版本，升级标记清除。MID 和主 CR 的 UID 稳定，源数据 Pod 用过的每个 PVC 仍按原 UID 挂载 |
| 备份恢复 | Redis 读写服务可达。SQL 归档要求副本看见初始行，包内 Job 还要求可用的测试 S3。Nacos 原 dataId 已发布且 API 可读 | 按上表产生备份，观察归档或 Job，制造可验证的数据差异，再恢复。Nacos 先精确搜索 dataId 和分组，选中返回的记录 ID，再导出该条配置 | Redis、PG 从读写两端确认缺失，再从两端读回。MySQL 对照源库两行和新库一行，核对新实例没有复用源 PVC。Nacos 验证 ZIP 摘要、条目正文、删除后 404、导入成功数为 1，随后 GET 返回原文，独立的服务注册仍可发现 |
| 删除实例、Operator、包 | 实例存在，已记录待删资源、挂载卷、StatefulSet 的 whenDeleted 策略（默认 Retain）及 Configuration 的删除策略 | 先删 MID，后删 MO，最后依次卸载旧包和活动包 | MID、主 CR、实例工作负载和服务消失。MO 的主 Deployment 与 RBAC 消失。两者拥有的意图记录与维护覆盖 Secret 一并清理。按策略检查 PVC 消失或保持原 UID、Bound 且尚未进入删除，检查 Configuration 管理的对象删除或保留。卸载旧包后目标包全部 MB、MOB、MAB 和 MCF 的 UID 保持一致，最后移除两份 MP、归档及定义 |

## 单元测试

| 操作入口 | 前置条件与操作 | 核对项 |
| --- | --- | --- |
| `TestOperatorUpgradeRecoversAfterArchiveReadFailure`、`TestOperatorUpgradeStopsForUnavailableVersion` | 从实际 Secret 归档协调到可用 MO，再请求目标版本。分别让一次读取返回 503、提交含重复基线的归档，或请求不存在的版本并推进测试时钟 | 短暂失败保留请求，5 秒后重试并切到目标镜像。安装器拒绝重复基线，缺失版本到达等待期限。这两种终止情形均保留旧版本并清除升级请求 |
| `TestMiddlewareMissingPrimaryDoesNotBypassPause` | 经正常创建、发布、暂停并验证快照后，维护人员删除原生 CR，随后仅移除暂停注解，再明确选择 apply | 遗漏策略时仍保持快照并报告需要 resume-policy；明确恢复后生成新 UID 的受管 CR，MID Available，原快照回收 |
| `TestMiddlewareFailedResumeRetainsApprovalAndRetriesSameGeneration` | 同样先取得快照，修改原生副本数，提交 apply，仅令首次主 CR 写入失败 | Unavailable、ApplyCluster=False、快照和恢复选择均保留，实时副本数未被改写；同代重试使实际副本恢复期望，清除暂停和快照 |
| `TestMiddlewareFailedApplyDoesNotAdvanceGenerationAndRetries` | 正常创建并发布单副本实例，将 MID 期望改为两个副本，仅令首次主 CR 写入失败，在同一代重试 | 失败时 ApplyCluster=False，已应用代数和实时副本数保持旧值。重试后进入 Available，已应用代数推进，主 CR 有两个副本 |
| `TestOperatorPauseProtectsDeploymentUntilResume` | 正常发布 MO 后暂停，改变受管 Deployment，执行协调，再恢复 | 暂停时保留漂移，恢复后重新应用期望并清除暂停 Condition |
| `TestOperatorFinalizerRetriesCleanup`、`TestMiddlewareFinalizerRetriesPrimaryDeletion` | 由正常创建和发布入口生成资源，发起删除。只让首次 Kubernetes 删除调用失败，再调用协调 | 受阻时保留 finalizer 和待清对象。重试后主资源与专属资源消失，仍需共享的基线保留 |

包解析和基线选择另由 `TestDefinitionsSelectsArchiveResourcesInOrder`、`TestDefinitionGettersPreserveTypedContentAndMatchExactNames` 覆盖。原地切包及卸包归属由 API Server 用例 `TestPackageSwitchAPI`、`TestUninstallPackageOwnershipAPI` 验证。Action 的命令准备重试、执行失败与回执写失败分别由 `TestActionCMDPreparationRetry`、`TestActionCMDExitFailure`、`TestActionStatusWriteRecovery` 验证；服务端恢复始终在真实集群单独取证。

这些测试使用真实协调器和 fake client 提供可控的 API 失败与时钟。仓库已有的 MID 升级回执、丢响应恢复、主资源重建、Action 重试和 Configuration 声明测试继续覆盖对应逻辑。

envtest 中的 `TestOperatorUpgradeConvergesAfterClearingDeploymentOverride` 覆盖真实集群遇到的跨代重试。用 API Server 创建并发布 MO，设置 minReadySeconds 并等待其生效，再发一次升级。切包清除该覆盖后，协调器须使当前代及相关 Conditions 收敛到 Available，保持 MO 与 Deployment 的 UID 并使用目标镜像。该用例也接受控制器首轮直接成功。

## 运行与复核

从控制器仓库根目录运行。需要 Go、Python 3.9+、Docker、Kind、kubectl、兼容的 saola，另需能拉取包声明的镜像或提供离线归档。标准包仓库默认位于同级 `dataservice-baseline/{redis,postgresql,mysql,kafka,nacos}`。示例使用外置报告目录。

```bash
export SAOLA_BIN=/path/to/saola KIND_BIN=/path/to/kind
make test-middleware-lifecycle LIFECYCLE_ARGS="--packages ../dataservice-baseline --images /path/to/offline-images --report-dir ../test-reports/lifecycle-run-01"
# 单项复验
python3 scripts/test-middleware-lifecycle.py --case kafka --report-dir ../test-reports/kafka-run-02
# 独立验收空集群中的包切换和卸载
python3 scripts/test-middleware-lifecycle.py --catalog-only --case mysql --report-dir ../test-reports/mysql-catalog-01
# 用两个相容的修订实测另一条升级路径，独立保留结果
python3 scripts/test-middleware-lifecycle.py --case kafka --revisions 1.16.2-1.0.0 1.16.2-1.0.1 --report-dir ../test-reports/kafka-compat-01
```

离线目录按中间件分开，放置带原标签的 `*.tar`。选择原包支持的节点架构，可通过 `KIND_TEST_CONFIG` 指定本机测试节点拓扑。每次使用新报告目录，记录提交、构建摘要、阶段状态、Conditions、UID、业务回读与错误现场。脚本退出 0 表示所选用例通过，2 表示有已确认的外部镜像阻塞，1 表示有失败。阶段失败后停止依赖它的业务操作，单独记录清理。遇到拉取失败时，依据具体 kubelet 事件区分网络、认证、镜像标签或架构，再归因。判定控制器问题须能从相同正常入口复现，并给出原包输入、当前代 Conditions、实际原生资源与业务差异。

`make test-full` 也会运行本组，使用 `LIFECYCLE_PACKAGE_ROOT` 指定原包父目录，`LIFECYCLE_IMAGE_DIR` 指定可选的离线镜像目录。阶段回执位于全量报告的 `lifecycle/` 下。

`--catalog-only` 的前置条件是集群中没有 MO、MID。它实际安装源包，切换目标包，确认目标基线接管、源包停用，再依次卸载两份包并检查定义清理。回执的 `scope` 为 `catalog`。实例升级及数据恢复始终由完整生命周期用例验收。

升级回执保留 `cliExit`。部分旧版 CLI 会在已经受理的升级上提前返回 `Configuration owner changed; retry`。用例同时记录返回时的 Conditions，在原请求上等待目标版本、当前代和实际 rollout，再执行数据读回。可通过 `cliDiagnostic`、`statusOnReturn` 及该阶段的最终 MO/MID 辨别这种情况。
