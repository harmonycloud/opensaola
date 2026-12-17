# OpenSaola

[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)
[![Go Version](https://img.shields.io/badge/Go-1.26+-00ADD8?logo=go)](https://go.dev/)
[![CI](https://img.shields.io/github/actions/workflow/status/harmonycloud/opensaola/ci.yml?branch=master&label=CI)](https://github.com/harmonycloud/opensaola/actions)

[English](README.md) | **中文**

基于 Kubernetes Operator 模式的**中间件全生命周期管理平台**。以声明式方式安装、升级、配置、监控和删除 Kubernetes 集群上的中间件实例（Redis、MySQL、Kafka 等）。

## 为什么选择 OpenSaola？

在 Kubernetes 上管理中间件通常需要为每种中间件部署独立的 Operator，各自有不同的 API、升级路径和运维方式。OpenSaola 提供了一个**统一的、包驱动的框架**，标准化各类中间件的运维操作：

- **统一 API** -- 通过相同的 CRD 模型管理 Redis、MySQL、Kafka 等所有中间件
- **包驱动** -- 中间件能力以可移植的包形式分发，不绑定在 Operator 代码中
- **基线模板** -- 通过可复用的默认 Spec 模板，强制执行组织标准
- **可插拔操作** -- 将生命周期步骤（安装、升级、备份、恢复）定义为 CUE/Go/Shell 脚本
- **独立配置管理** -- 独立于主 Spec 应用配置变更，无需触发完整的 Reconcile 周期

## 工作原理

OpenSaola 是一个**框架** -- 它本身不包含任何中间件能力。通过安装**中间件包**来教会它如何管理特定的中间件类型。

```
                    MiddlewarePackage
              (Secret with TAR archive)
   baselines / templates / actions / configs
                         |
                       install
          +--------------+--------------+---------------+
          |              |              |               |
          v              v              v               v
     Middleware     Operator       Action         Configuration
      Baseline      Baseline      Baseline         (templates)
          |              |
          v              v
      Middleware   MiddlewareOperator ---> Deployment
      (instance)    (manages a type)      (operator pod)
```

**核心流程：**

1. **打包** -- 将中间件定义（基线 + 模板 + 操作脚本）打包为 TAR 归档，存储为 Kubernetes Secret
2. **创建 MiddlewarePackage** -- Operator 自动解包，发布 Baseline、Configuration、Action 等资源
3. **创建 MiddlewareOperator** -- 部署该中间件类型的 Operator（如 Redis Operator）
4. **创建 Middleware** -- 使用基线 + 用户参数创建实际的中间件实例

每个资源通过状态机驱动（`Checking → Creating → Running`），通过标准 Kubernetes Conditions 报告进度。

## CRD 概览

| CRD | 缩写 | 作用域 | 用途 |
|-----|------|--------|------|
| **Middleware** | `mid` | Namespace | 中间件实例（Redis、MySQL 等） |
| **MiddlewareOperator** | `mo` | Namespace | 管理某类中间件的 Operator 部署 |
| **MiddlewareBaseline** | `mb` | Cluster | 中间件默认 Spec 模板 |
| **MiddlewareOperatorBaseline** | `mob` | Cluster | Operator 默认 Spec 模板 |
| **MiddlewareAction** | `ma` | Namespace | 生命周期操作执行（安装、升级、备份等） |
| **MiddlewareActionBaseline** | `mab` | Cluster | 可复用的操作步骤定义 |
| **MiddlewareConfiguration** | `mcf` | Cluster | 运行时配置模板 |
| **MiddlewarePackage** | `mp` | Cluster | 中间件分发包 |

## 快速开始

### 前置条件

- Kubernetes 1.21+
- Helm 3
- kubectl

### 安装

```bash
helm upgrade --install opensaola ./chart/opensaola \
  --namespace middleware-operator \
  --create-namespace \
  --wait \
  --timeout 5m
```

从源码目录部署时，建议使用 Makefile 包装命令。如果当前提交正好是 `v*` 发布 tag，它会使用该正式 tag；否则在长期分支（`dev`、`master` 或 `main`）上部署当前提交镜像 tag（`sha-<shortsha>`）。短生命周期功能分支会回退到 `dev`。测试其他正式版本或指定 SHA 镜像时可覆盖 `HELM_IMAGE_TAG`：

```bash
make helm-deploy
```

如果没有显式设置 `HELM_NAMESPACE`，封装命令会先在所有命名空间查找已有的 `opensaola` release，并在原命名空间升级；找不到时才安装到 `middleware-operator`。需要固定命名空间时可设置 `n=<namespace>`，也可以继续用 `HELM_NAMESPACE=<namespace>`。

服务器跟踪 `dev` 分支时，使用下面命令升级到当前检出提交构建出的镜像：

```bash
git pull --ff-only && make helm-deploy
```

请在 GitHub Docker workflow 已经发布该提交对应的 `sha-<shortsha>` 镜像后执行。

如果集群拉取 GHCR 较慢，只需要指定内部 Harbor 地址和共享仓库前缀，Makefile 会使用内部镜像升级；默认不会同步镜像：

```bash
git pull --ff-only && \
HELM_INTERNAL_REGISTRY=10.10.102.124:443 \
HELM_INTERNAL_REPOSITORY=middleware \
make helm-deploy
```

`HELM_INTERNAL_REPOSITORY=middleware` 会生成 `10.10.102.124:443/middleware/opensaola` 和 `10.10.102.124:443/middleware/kubectl`，固定组件名会自动追加。

已有自定义值如果以 `/opensaola` 或 `/kubectl` 结尾，必须移除该后缀。该模式会沿用默认镜像 tag 规则，不需要手动指定 tag。如果需要在升级前同步 OpenSaola 和 CRD hook Job 使用的 kubectl 镜像，加上 `HELM_SYNC_IMAGE=true`：

```bash
git pull --ff-only && \
HELM_INTERNAL_REGISTRY=10.10.102.124:443 \
HELM_INTERNAL_REPOSITORY=middleware \
HELM_SYNC_IMAGE=true \
make helm-deploy
```

如果只需要提前同步镜像，不执行 Helm 升级，可以运行：

```bash
HELM_INTERNAL_REGISTRY=10.10.102.124:443 \
HELM_INTERNAL_REPOSITORY=middleware \
make helm-sync-image
```

镜像同步默认使用 `skopeo copy --all` 保留多架构 manifest。执行环境需要安装 `skopeo`；如果明确只需要同步当前机器架构，可以设置 `HELM_SYNC_MULTI_ARCH=false` 使用 docker/nerdctl 单架构兜底。

如果想跟随浮动 `dev` 镜像标签并强制滚动，使用：

```bash
make helm-deploy-dev
```

### 验证

```bash
# 检查 Operator 是否运行
kubectl get pods -n middleware-operator

# 检查 CRD 是否安装
kubectl get crds | grep middleware.cn

# 查看所有中间件实例
kubectl get mid -A
```

### 部署中间件

> **注意：** OpenSaola 需要中间件包才能部署实际的中间件。
> 包中包含定义各中间件类型管理方式的模板和操作脚本。
> 详见[文档](docs/)了解如何创建和安装中间件包。

```bash
# 应用中间件包（存储为 Secret）
kubectl apply -f my-redis-package.yaml

# 创建中间件类型的 Operator
kubectl apply -f my-redis-operator.yaml

# 创建中间件实例
kubectl apply -f my-redis-instance.yaml

# 观察状态收敛
kubectl get mid my-redis -w
```

### 怎么看实例升级结果

OpenSaola v1.8.0 在 Middleware（MID）和 MiddlewareOperator（MO）的 `status.conditions` 中保留一条 `Updating`。按类型查找，核对 `message` 中的目标包版本。以下示例查看 MID，查看 MO 时将 `mid my-redis` 换成 `mo my-redis-op`。

```bash
kubectl get mid my-redis -n my-ns -o jsonpath='{range .status.conditions[?(@.type=="Updating")]}{.status}{"  "}{.reason}{"  "}{.message}{"\n"}{end}'
```

`True` 表示目标资源已发布，`False` 表示本次尝试失败，`Unknown` 表示处理中。没有输出时没有可读的升级记录。**旧版本仍为 `Available` 时，目标版本也可能升级失败。** [升级指南](docs/upgrade-guide_zh.md#升级结果)说明如何区分失败和重试，以及如何验证业务就绪。

## 配置

OpenSaola 通过 Helm Values 配置，主要参数：

```yaml
# Operator 配置
config:
  dataNamespace: ""                     # 留空时默认使用 Helm release 命名空间
  createDataNamespace: false            # 使用独立数据命名空间时可设为 true
  logLevel: 0                          # 日志级别：0=debug, 1=info, 2=warn, 3=error
  logFormat: "console"                 # 日志格式："console"（开发）或 "json"（生产）

# 资源配额
resources:
  requests:
    cpu: 100m
    memory: 128Mi
  limits:
    cpu: 500m
    memory: 512Mi

# 共享镜像前缀
global:
  registry: "ghcr.io"
  repository: "harmonycloud"

# OpenSaola 镜像；前缀为空时继承 global.*
image:
  registry: ""
  repository: ""
  tag: ""                              # 留空时默认使用 Chart appVersion；正式发布会从 Git tag 覆盖
  pullPolicy: IfNotPresent             # 只有使用 dev/master/latest 等浮动 tag 时才需要覆盖为 Always

# CRD hook 的 kubectl 镜像；前缀为空时继承 global.*
kubectl:
  image:
    registry: ""
    repository: ""
```

仓库值表示前缀，Chart 始终自动追加固定名称 `opensaola` 和 `kubectl`。因此上述默认值会生成 `ghcr.io/harmonycloud/opensaola` 和 `ghcr.io/harmonycloud/kubectl`。组件级 `registry` 和 `repository` 只覆盖对应组件的前缀，例如：

```yaml
image:
  repository: operators
kubectl:
  image:
    repository: platform-tools
```

在默认全局 registry 下，这些覆盖值会生成 `ghcr.io/operators/opensaola` 和 `ghcr.io/platform-tools/kubectl`。仓库前缀中不要包含固定组件名。

完整配置项参见 [`chart/opensaola/values.yaml`](chart/opensaola/values.yaml)。

## 开发

```bash
# 构建
make build

# 运行测试
make test                # 单元测试
make test-envtest        # Controller 集成测试（envtest）
make test-e2e-smoke      # 端到端测试（自动创建并清理专属 Kind 集群）

# 代码生成（修改 api/v1/ 类型后）
make generate-all        # 生成代码 + CRD Manifests + 同步到 Helm Chart

# 本地运行
make kind-create         # 创建手动开发使用的 Kind 集群
make install             # 安装 CRD
make run                 # 本地运行 Operator

# 代码检查
make lint
```

运行 `make help` 查看所有可用命令。

## 文档

| 文档 | 说明 |
|------|------|
| [技术文档](docs/opensaola-technical.md) | 架构设计、CRD 字段参考、Reconcile 流程、状态机 |
| [包适配文档](docs/opensaola-packaging.md) | 包格式、基线体系、操作系统、CUE 模板、Redis 完整案例 |
| [Reconcile 暂停与恢复 Runbook](docs/reconcile-suspension_zh.md) | 临时暂停 MID/MO 的下层资源写入并安全恢复；MID 支持采纳暂停期间的主 CR 变更 |
| [故障排查指南](docs/troubleshooting_zh.md) | 常见问题、调试命令、日志配置 |
| [升级指南](docs/upgrade-guide_zh.md) | 版本升级流程与回滚 |
| [测试指南](docs/testing-guide_zh.md) | 测试层级、运行测试、覆盖率、基准测试 |
| [发布流程](docs/release-process_zh.md) | 分支、镜像 tag 与 Helm Chart 发布策略 |
| [贡献指南](CONTRIBUTING_zh.md) | 开发环境搭建、架构说明、编码规范 |

## 参与贡献

欢迎贡献！请参阅 [CONTRIBUTING.md](CONTRIBUTING.md) 了解开发环境搭建、项目架构和贡献流程。

## 许可证

Copyright 2025 The OpenSaola Authors.

基于 Apache License 2.0 许可证开源。详见 [LICENSE](LICENSE)。
