# OpenSaola 测试指南

> English version: [testing-guide.md](testing-guide.md)

本指南介绍如何运行 OpenSaola 项目中各层级的测试，从快速单元测试到在 Kind 集群上的完整端到端验证。

## 选择测试范围

| 场景 | 命令 | 实际执行 |
|---|---|---|
| 日常开发 | `bash scripts/test_all_gates.sh pr` | 默认 Go 测试与竞态、lint、envtest、构建、Helm、核心 Kind 闭环（HA/诊断/sidecar/Configuration/Action/CRD 校验）、控制器冒烟、Redis 字段与数据、目录命名空间保留 |
| 候选封板 | `make test-release` | 上述检查，envtest 同时开启竞态，再执行真实 Helm 存量升级、六组原包样例和两个主动 fuzz 目标 |
| 性能对照 | `make test-performance` | Go 基准及上一正式版与当前工作树在本机交替执行的 API 写入对照 |
| 全量 | `make test-full` | 依次执行封板检查、五种中间件生命周期和性能对照 |

从仓库根目录执行。准备 Go、Python 3、Docker、Kind、kubectl 与 Helm。发布前设置 `MIDDLEWARE_FIXTURES` 为[原包样例目录](middleware-matrix.md)，并准备各包的镜像、依赖和 CLI。每轮都会在 `TEST_REPORT_DIR`（默认系统临时目录）下新建报告目录，每项保留日志和 `summary.tsv` 记录。直接运行脚本时，退出码 0 表示全部通过，1 表示有失败，77 表示存在阻塞且其余项目通过。使用 make 时，查看原始阶段退出码请读汇总表。重跑会生成另一份报告。

Helm 升级默认读取本地最新正式版标签，在独立集群用正式 Chart 创建 Redis 和 PVC，通过默认 hook 升级到候选 Chart。用 `HELM_PREVIOUS_VERSION=1.5.1` 可重测引入 Configuration 写入进度字段的升级，用 `make test-helm-upgrade-migration`（默认 `HELM_PREVIOUS_VERSION=1.4.0`）可验证 `dataNamespace` 守卫、`reconcileOverridesSecret` 与活跃暂停迁移、v1→v2 intent 转换、Operator 更新及 Phase 3C CRD 校验；`HELM_PREVIOUS_CHART` 用于离线 Chart，`HELM_CANDIDATE_IMAGE` 用于本地工作树构建的控制器镜像。校验最低版本 K8s（`>= 1.21`）兼容性时，可指定旧节点镜像执行 `KIND_NODE_IMAGE=kindest/node:v1.24.17 make test-kind-core`。

性能比较可设 `PERF_BASE_REF`、`PERF_PAIRS`、`KUBEBUILDER_ASSETS`。每组在独立 envtest 中运行相同探针，交替新旧顺序，记录 1 KiB、8 并发及 64 KiB、32 并发的吞吐和 P95。数据错误、撤回未生效、幂等重放产生写入均失败。对比时间指标时保留原始窗口并避开其他高负载任务。

`make test-envtest` 核对历史行为的实际 PASS 回执。例如 StatefulSet 同时验证“5Gi 遇到默认字段能发布”和“改成 1Gi 被拒绝”。用例更名时同步维护[行为与断言的对应关系](../hack/check-regression-events.py)；缺失或跳过的必测回执会导致失败。

升级中断恢复（`pending-upgrade`）、MinIO 降员与双存储类、ZooKeeper 选主和重启 Action、Kafka 严格 ZooKeeper ACL 与滚动后 exporter 监控需要特定拓扑和权限。可直接运行 `make test-periodic-runtime`（`hack/test-periodic-runtime.sh --case pending-upgrade|zookeeper|minio|kafka|all`），并按[中间件专项复测](periodic-runtime-checks_zh.md)在相关改动时执行，单列现场结论；官方 Redis Sentinel / PostgreSQL / MySQL 五包回归依赖私有 Harbor 镜像，本地缺少时报告 `BLOCKED`（退出码 `77`）。

## 测试层级概览

用 `make test-middleware-lifecycle` 单独验证 Redis、PG、MySQL、Kafka 和 Nacos 的完整用户流程（另可选 `--case qdrant` 单独验证无 Operator 的 Direct-StatefulSet 生命周期）。版本、前置条件、退出码和阶段断言见[五种中间件的生命周期回归](middleware-lifecycle_zh.md)。

| 层级 | 命令 | 范围 | 依赖 |
|------|------|------|------|
| L1 单元测试 | `make test` | 默认标签单测（含 `internal/testutil` 隔离、controller predicate、synctest 虚拟时钟），自动检查覆盖率底线 | 无 |
| L1 竞态检测 | `make test-race` | 同单元测试，启用 `-race` 竞态检测 | 无 |
| L2 Envtest 集成 | `make test-envtest` | API Server 集成测试（支持 `ENVTEST_FLAGS="-race"` 与真实 Manager 装配验证 + 历史行为回执校验） | envtest 二进制文件 |
| L3 本地 Kind 核心闭环 | `make test-kind-core` | 单 Kind 集群以生产 Helm Chart 部署 HA Manager（2 副本 Lease 切主、10s 未就绪轮询诊断、sidecar/selector 漂移保留、Configuration 裁剪与 `orphan`、`MiddlewareAction` CMD/HTTP、Phase 3C CRD 准入拦截、Redis + 暂停恢复；支持 `KIND_NODE_IMAGE` 指定 K8s 版本） | Kind + Docker + Helm |
| L3 跨版本升级迁移 | `make test-helm-upgrade-migration` | 从旧正式版（默认 `HELM_PREVIOUS_VERSION=1.4.0`）到工作树的完整状态迁移、Helm 守卫与两步切换验证 | Kind + Docker + Helm + CLI + 包 |
| L3/L4 专项深度复测 | `make test-periodic-runtime` | 依次在独立 Kind 集群验证：`pending-upgrade` 中断与重启恢复、ZooKeeper 三节点选主故障转移 + `restart` Action、MinIO 四节点降员读写 + 双 AZ/双存储类、Kafka 严格 ZK SASL/digest ACL + 滚动后 exporter 指标 | Kind + Docker + Helm + CLI + 包与镜像 |
| L3 控制器冒烟 E2E | `make test-e2e-smoke` | Kind 上基础部署测试 | Kind + Docker |
| L4 完整包回归与发布 | `make test-middleware-lifecycle` / `make test-release` | 真实五种中间件包全生命周期（另可选 `--case qdrant`）及发布门禁（含原包矩阵、Helm 升级与 fuzz） | Kind + 包产物与镜像 |
| 基准测试 | `make bench` | 性能基准测试 | 无 |

## 运行单元测试

```bash
make test
```

运行具备默认构建标签的测试并生成 `cover.out`。带 `envtest` 标签的 API 用例由 `make test-envtest` 单独运行。

运行特定包的测试：

```bash
go test ./internal/cache/... -v
go test ./pkg/tools/... -v -run TestReadTarInfo
```

## 运行集成测试（envtest）

Controller 测试使用 `envtest` 框架，它提供一个本地 API Server 和 etcd，无需完整集群。

```bash
# 首次运行：下载 envtest 所需的 Kubernetes 二进制文件
make setup-envtest

# 运行 controller envtest 测试
make test-envtest
```

## 构建和部署进行手动测试

```bash
# 构建 Docker 镜像
make docker-build IMG=opensaola:v0.1.0

# 安装 CRD 到当前集群
make install

# 部署 operator
make deploy IMG=opensaola:v0.1.0

# 验证
kubectl get pods -n opensaola-system
kubectl logs -n opensaola-system deploy/opensaola-controller-manager --tail=20

# 测试完成后清理
make undeploy
make uninstall
```

## 专属与复用本地 Kind 集群

`make test-e2e-smoke`、`make test-e2e`、`make test-kind-core` 与 `make test-fields-redis` 均通过 `hack/with-test-kind.sh` 统一管理私有临时 `KUBECONFIG`，不会改动调用者当前的 kubectl 上下文：

- **默认隔离模式（推荐 CI）**：每次新建一次性 Kind 集群并在退出时自动销毁。
- **本地开发复用模式（秒级复测）**：设置 `KIND_REUSE=1` 复用专属开发集群（默认 `opensaola-dev-test`，仅接受 `opensaola-*` 前缀，避免误连其他集群）：

```bash
# 准备并复用持久化的本地 Kind 开发集群
make kind-dev-up
KIND_REUSE=1 make test-kind-core
KIND_REUSE=1 make test-fields-redis

# 本地容器镜像加速 / 私有仓库证书目录（可选）
KIND_REUSE=1 KIND_CERTS_DIR="$HOME/.config/containerd/certs.d" make test-kind-core

# 用完销毁开发集群
make kind-dev-down
```

## 编写单元测试与 Envtest 规范

- 新测试应优先复用 [internal/testutil](../internal/testutil)：
  - 在 `TestMain` 中调用 `testutil.IsolateKubeconfig()`，避免单元测试误连本机 `~/.kube/config` 活跃集群；
  - 对涉及 goroutine 启停的包使用 `testutil.CaptureGoroutines()` + `testutil.VerifyNoGoroutineLeaks(t, before)` 检测泄漏；
  - 需要时间等待的逻辑优先使用 Go 标准库 `testing/synctest`，禁止新增真实 `time.Sleep`；
  - 包内无需动态改写 CRD schema 的 envtest 优先通过 `testutil.StartEnvtest` 做包级懒初始化共享复用，动态改写/版本切换同一 CRD 的测试保持独立环境。

## 代码覆盖率

```bash
# 运行测试并在浏览器中打开 HTML 覆盖率报告
make coverage
```

此命令会先运行 `make test`，然后以交互式 HTML 报告的形式打开 `cover.out`。

## 基准测试

```bash
make bench
```

比较两次基准测试的结果：

```bash
make bench > /tmp/old.txt
# ... 修改代码 ...
make bench > /tmp/new.txt
make benchstat BENCH_OLD=/tmp/old.txt BENCH_NEW=/tmp/new.txt
```

## 使用 saola-cli 进行 E2E 验证

使用 [Saola CLI v1.3.0](https://github.com/harmonycloud/saola-cli/tree/v1.3.0) 源码中的 `make test-e2e`。它会在当前集群安装包并创建实例，使用可丢弃的独立集群。

### 前置条件
- 部署本次测试的 OpenSaola，并准备 Bash、kubectl、jq、Go、Make 和 ClickHouse 包目录。
- 默认示例需要 `standard` 存储类、`zookeeper.zoo1ns` 服务，以及节点可获取的 ClickHouse 与 Operator 镜像。

### 运行 saola-cli E2E
默认使用现有控制器并构建 CLI。仅在需要重新构建并部署控制器时才传入 `OPENSAOLA_DIR`。

```bash
cd ../saola-cli
kubectl config current-context
PKG_DIR=../dataservice-baseline/clickhouse make test-e2e
```

默认的 `saola-cli/docs/e2e-samples/` 提供 ClickHouse 示例。检查日志中是否跳过实例步骤。脚本验证包、基线、实例、临时表 SQL 读写和 MO、MID 的**同版本重新发布**。清理时先删除 MID，等待对应的 ClickHouseInstallation 消失，再删除 MO 和卸载本次包。命名空间、CRD 和外部依赖保留。

## 生命周期测试场景

以下手动测试场景用于验证 operator 在完整资源生命周期中的行为。请在部署 operator 之后运行（参见"构建和部署进行手动测试"）。

### 删除生命周期
1. 创建 Middleware：`kubectl apply -f <middleware.yaml>`
2. 等待 Available 状态：`kubectl get mid -n <ns> -w`
3. 删除：`kubectl delete mid <name> -n <ns>`
4. 验证 finalizer 执行：`kubectl get mid <name> -n <ns>`（应短暂显示 Terminating）
5. 验证 Pod 终止：`kubectl get pods -n <ns>`（Middleware Pod 应消失）
6. 验证子 CR 被清除：`kubectl get chi -n <ns>`（ClickHouseInstallation 应已删除）

### 升级生命周期

1. 准备兼容的两个包版本，记录原实例和 PVC 的 UID，并写入一条可读回的数据。`--to-version` 使用包版本，ClickHouse 的 `24.8` 是应用版本。
2. 按[升级指南](upgrade-guide_zh.md#升级中间件软件包)发布目标包，先升级匹配的 MO 并验证 Deployment 就绪，再升级原 MID。直接 GVK 模式跳过 MO。
3. 对每个对象核对目标包、基线、请求和发布标记已清除、当前代 `Updating=True / UpdatingSuccess`。检查下层资源和工作负载，读回原数据。仅观察到 `Available` 不足以通过。
4. 单独验证失败路径。目标安装被拒时，旧版可以是 `Available`，应记录 `UpdatingFailed`。切包后临时写入失败时，检查 `middleware.cn/pending-upgrade` 仍在。解除故障后应能接续并成功。

### 错误恢复
1. 创建引用不存在 Baseline 的 Middleware：`spec.baseline: "nonexistent-baseline"`
2. 验证 Unavailable 状态及错误条件：`kubectl get mid <name> -n <ns> -o jsonpath='{.status}'`
3. 修复 Baseline 引用：`kubectl edit mid <name> -n <ns>`
4. 验证自动恢复至 Available

### Operator 重启恢复
1. 创建 Middleware，等待 Available
2. 杀掉 operator Pod：`kubectl delete pod -n opensaola-system -l control-plane=controller-manager`
3. 等待新 Pod 启动：`kubectl get pods -n opensaola-system -w`
4. 验证 Middleware 状态不变：`kubectl get mid -n <ns>`

## CI 检查（推送前在本地运行）

```bash
make lint                                      # golangci-lint
make test                                      # 单元测试
make manifests generate && git diff --exit-code # CRD 漂移检查
```
