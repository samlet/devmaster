# devmaster — 研发生产管理

面向软件研发的执行事实源：**工作项、冲刺、版本、工时**。参考 Jira 的任务/缺陷/冲刺/版本迭代
四件套，但只保留其中可被核算的部分，并把它们接进生态的项目与财务链路。

**当前状态：M0–M6 全部落地，链 B/C 闭环；SaaS 共享租户 P0–P4 已完成（2026-12-10）。**
产品 / 版本 / 冲刺 / 工作项 / 看板 / 工时 / 报表 / 收件箱八块都能在浏览器里操作，
设计见 [docs/10](docs/10-控制台设计与任务分解.md)。
周期时间 / 吞吐 / 累积流图 / 团队负载四个接口 + 日快照表，10 万项实测四项均 < 300ms；
发布证据由 `SealEvidence` 活动封成 artifact 不可变修订并回读校验字节。口径见
[docs/05](docs/05-指标与报表口径.md)，存证契约见 [docs/06 §8](docs/06-集成契约与事件设计.md)。
评估与裁决见 [docs/01](docs/01-方案评估与关键决策.md)，分期见 [docs/01 §8](docs/01-方案评估与关键决策.md)。

SaaS 共享租户已具备组织级 RLS、平台开户/停用/恢复/导出、逐租户集成与 Cloud Pivot 真实开户路径联验。
方案见 [docs/11](docs/11-SaaS共享租户与RLS改造方案.md)，上线见 [docs/12](docs/12-SaaS上线与回滚手册.md)，
证据见 [docs/13](docs/13-SaaS实施证据.md)。完整商业/身份控制面工作流与生产启用仍按 docs/12 推进。

## 定位

devmaster 不拥有项目、不拥有账、不拥有部署、不拥有生产事件。它只回答四个问题：

1. 谁在改什么、为什么改、改到哪一步（工作项与状态迁移）；
2. 这一轮迭代承诺了什么、中途加了多少（冲刺与范围变更）；
3. 这版软件包含哪些改动、什么时候发的、谁批的（版本与发布记录）；
4. 这些改动花了多少人工（工时）。

它存在的理由不是"缺一块看板"，而是三条可追溯链：

```text
链 A 影响面   BUG → 影响版本 → it-solution 部署 → 客户
链 B 投入产出 工时 → PPM(LABOR 实际) → FI → 项目毛利
链 C 交付合规 版本 → approver 审批 → artifact 证据 → 部署/验收
```

三条链任一不通，本项目应停在 M3 或直接改用 Gitea Issues。链 B 的 PPM 侧已落地
（PPM `docs/06 §9`，`labor_rates` + `dev.v1.work.logged` 消费者）；链 C 的 artifact
证据侧已落地（`make test-evidence` 验收）。

## 边界（一句话版）

| 事实 | 权威源 |
|---|---|
| 工作项 / 冲刺 / 软件版本 / 研发工时 | **devmaster** |
| 项目结构 / WBS / 预算 / EVM | PPM（devmaster 只做弱引用） |
| 部署 / 客户验收 / 订阅 | it-solution |
| 生产事件 / 问题 / 变更 / CMDB | it-swarm |
| 产品工程 Release（Rev A/B、BOM、ECO） | PLM（与软件 Version 不同义） |
| 凭证 / 总账 / 成本 | FI（不直连，经 PPM 结算） |
| 审批 / 文档证据 | approver / artifact |
| 代码 / 分支 / PR / tag | Gitea（:3123） |

## 快速开始

前置：本地 PostgreSQL 18、NATS JetStream、Temporal 已启动（brew 服务，不引入 Docker）。
证据存证要 artifact、通知定向要 subject-registry：`backend/go.mod` 用 replace 指向同工作区的
两个仓（与 it-solution 引 devmaster 的做法一致）：

```text
github.com/xiaofeiwu/artifact         => ../../artifact
github.com/xiaofeiwu/subject-registry => ../../../portals/subject-registry
```

因此**克隆时需把 artifact 放在 devmaster 同级、subject-registry 放在 `portals/` 下**。

```bash
make db-create        # devmaster_owner / devmaster_app 与 devmaster_dev / devmaster_test
make migrate          # Atlas 版本化迁移 + 收紧运行时角色
make status           # 全栈状态：基础设施 + 应用层，各自是否在跑
make up               # 一键起应用层：Keycloak / subject-registry / server / web
make down             # 一键停（不动 PostgreSQL/NATS/Temporal）
make web-install      # 首次
make web-dev          # 只起控制台（http://127.0.0.1:3031），配合已在跑的 server
make seed-dataset     # 导入 m1-smoke（幂等；重复跑不会产生第二份事实）
make reconcile        # 事件折叠对账：当前态必须等于事件日志
make snapshot         # 给进行中冲刺写当天燃尽快照（建议 cron 每日跑）
make approver-bootstrap  # 把发布审批流程定义发布到 approver（首次/改定义后）
make gitea-reconcile     # Gitea 提交对账（补齐 webhook 漏掉的关联）
make version-gate PRODUCT=HOSP VERSION=1.0.0   # 部署前置校验
make test-version-gate   # 门禁验收：已发布放行、不存在拒绝（需 server 在跑）
make evidence-check      # artifact 存证自检（需 content-api + Keycloak 在跑）
make test-evidence       # 存证验收：新建 / 重放 / 载荷变化三条断言
make perf-baseline       # 10 万项报表 P95 基线（需 server 在跑）
make report-snapshot     # 固化报表日快照（DAYS=1 日报 / DAYS=60 回填）
make report-snapshot-all # 对所有 ACTIVE 组织逐租户跑快照
make snapshot-all        # 对所有 ACTIVE 组织逐租户写燃尽快照
make reconcile-all       # 对所有 ACTIVE 组织逐租户对账
make gitea-reconcile-all # 按 organization_repos 逐租户对账
make saas-acceptance     # 双租户平台 + RLS 验收（需平台/DB 环境变量）
make saas-preflight      # 上线前检查（迁移/RLS/角色/issuer/platform health）
```

`tenant-admin` 是运营 CLI（`list/show/usage/suspend/resume`），见 docs/12。

`devmaster` CLI / Go SDK 见 [docs/16](docs/16-SDK与CLI方案.md)；源码安装：

```bash
scripts/install-devmaster.sh
```

发布需要 approver（API `:18090`）与 Gitea（`:3123`）在跑；Gitea 令牌通过
`DEVMASTER_GITEA_TOKEN` 注入，仓库用 `gitea.owner/repo` 配置。Webhook 地址
`POST /integrations/gitea/webhook`，secret 与 `gitea.webhook_secret` 一致。

`make dev` 同起 server + relay + worker；`relay` 负责把 outbox 投递到
`DEVMASTER_EVENTS`（`dev.>`）。**consumer 在 M4 接 Gitea webhook 时引入**，M0 没有入站源。

创建第一个产品（本地关闭鉴权，注入 demo 主体）：

```bash
grpcurl -plaintext -d '{"options":{"idempotency_key":"p-1"},"key":"hosp","name":"酒店 PMS"}' \
  127.0.0.1:50091 dev.v1.ProductService/CreateProduct
```

同一个 key 重放返回同一结果；同一个 key 换 payload 返回 `Aborted`。

## 进程与端口

| 进程 | 作用 | 监听 |
|---|---|---|
| `server` | gRPC + HTTP（healthz / metrics / `/api/*`）+ platform API | `:50091` / `:8291` / `:8292` |
| `relay` | outbox → JetStream | 无 |
| `worker` | Temporal worker（Ping + ReleaseWorkflow） | 无 |
| `consumer` | 消费 `release.submitted` 起发布工作流（inbox 幂等） | 无 |
| `gitea-reconcile` | 每日对账（一次性/cron） | 无 |
| `web` | Next.js 控制台（产品 / 工作项 / 看板 / 版本 / 收件箱；可新建与编辑工作项、流转状态、提交发布） | `:3031` |
| Keycloak | 控制台登录用的 IdP（`devmaster` realm） | `:18281` |
| `importer` | 数据包导入（一次性，`make seed-dataset`） | 无 |
| `reconcile` | 事件折叠对账（一次性/cron，`make reconcile` / `reconcile-all`） | 无 |
| `snapshot` | 燃尽快照（一次性/cron，`make snapshot` / `snapshot-all`） | 无 |
| `tenant-admin` | 运营只读/停用恢复 CLI | 无 |

```bash
curl -s localhost:8291/healthz   # postgres / nats / temporal，任一失败 503
curl -s localhost:8291/metrics | grep '^devmaster_'
```

## 门禁

```bash
make test              # buf lint + go test
make test-integration  # 真连 PG 的集成测试（-p 1）
make lint              # buf lint + go vet
make build             # 编译全部进程
make proto-check       # 生成物是否有未提交改动
make web-check         # 前端 tsc --noEmit
```

集成测试默认跳过（`DEVMASTER_RUN_INTEGRATION=1` 才跑），避免在没有库的机器上误红。

## 仓库结构

```text
backend/
  cmd/            server / relay / worker / consumer / importer / reconcile / snapshot /
                  gitea-reconcile / report-snapshot / version-gate / perfbaseline / tenant-admin /
                  agent-runner / devmaster（CLI）
  client/         Go SDK（devmaster.Client）
  internal/
    platform/     config / database / auth / tenant / outbox / jetstream / idempotency / observability
    product/      domain / application / adapter/postgres
    workitem/     domain（状态机/排序）/ application / adapter/postgres
    sprint/       domain（生命周期/范围统计）/ application / adapter/postgres
    board/        domain（列映射）/ application（读模型 + 拖拽）
    version/      domain（版本/发布记录/四眼）/ application / adapter/postgres
    gitea/        application（key 解析/关联）/ adapter/postgres
    worklog/      domain（只增不改/更正）/ application / adapter/postgres
    report/       domain（分位数）/ application / adapter/postgres（SQL 读模型）
    transport/    grpc / http
    workflow/     Temporal 工作流与活动
  ent/schema/     ent schema（迁移才是 DDL 的唯一来源）
  migrations/     Atlas 版本化迁移
  configs/        local.example.yaml
proto/            buf 工作区（dev/v1/*.proto，生成到 backend/gen/go）
web/              Next.js 控制台（读为主 + 发布提交）
deploy/keycloak/  本地 devmaster realm 与 orchard devmaster-web client 声明
deploy/cloud-pivot/ 共享租户登记清单 / adapter release 模板
assets/           数据包规范与走查数据
docs/             01 评估 / 02 边界 / 03 架构 / 04 模型 / 06 契约 / 07 工作流 / 11–13 SaaS
```

Cloud Pivot 共享租户登记清单：`deploy/cloud-pivot/devmaster-shared-tenant.json`；
adapter release 模板：`deploy/cloud-pivot/devmaster-shared-adapter-release.example.json`。

## SaaS 共享租户

- 租户键：RLS 用 `organization_id`；跨系统用 `organizations.code`；人身份仍是 `(issuer, sub)`。
- 身份：orchard Organizations（D1）；Cloud Pivot 建 Keycloak Organization（D2）；本地成员关系做交叉校验。
- 隔离：21 张业务表 `ENABLE` + `FORCE ROW LEVEL SECURITY`；owner/runtime/control/relay 四角色四 DSN，
  `relay` 是唯一 `BYPASSRLS` 角色且只授 outbox。
- 生命周期：`/platform/v1/tenants` 开户/停用/恢复/导出/席位；SUSPENDED 写只读；导出一次性下载。
- 集成：Gitea repo、PPM company_ref、approver tenant_id、artifact owner org、notify tenant_ref 逐租户解析。
- 联合联验：Cloud Pivot 真实 `sharedtenant.Client` 与 `EnsureSharedTenantComponent` 开户路径已跑通；
  完整商业/身份控制面工作流（tenant/billing/subscription/enrollment/worker）仍待联验。
- 生产启用：TLS、关闭 orchard direct grant、监控告警、备份恢复演练见 docs/12。

## 文档

| 文档 | 内容 |
|---|---|
| [01 方案评估与关键决策](docs/01-方案评估与关键决策.md) | 定位、边界、ADR、分期、风险 |
| [02 需求范围与系统边界](docs/02-需求范围与系统边界.md) | 功能域、v1 范围、边界矩阵、角色、术语 |
| [03 总体架构与技术落地](docs/03-总体架构与技术落地.md) | 进程、请求链路、事务、读模型、幂等、安全 |
| [04 领域模型与数据设计](docs/04-领域模型与数据设计.md) | 聚合、表结构、状态机、不变量、事件 |
| [06 集成契约与事件设计](docs/06-集成契约与事件设计.md) | 事件规范、Gitea/PPM/it-solution/approver 契约 |
| [07 Temporal 工作流设计](docs/07-Temporal工作流设计.md) | 发布、冲刺时钟、缺陷计时、对账 |
| [05 指标与报表口径](docs/05-指标与报表口径.md) | 周期时间、吞吐、CFD、团队负载、性能基线 |
| [08 研发计划与里程碑](docs/08-研发计划与里程碑.md) | M0–M6 验收台账、证据、欠账与下一步 |
| [09 运维手册](docs/09-运维手册.md) | 启动顺序、定时任务、故障处理、备份与回滚 |
| [11 SaaS 共享租户与 RLS 改造方案](docs/11-SaaS共享租户与RLS改造方案.md) | 现状、目标模型、RLS 硬化、Keycloak Organizations、生命周期与分期 |
| [12 SaaS 上线与回滚手册](docs/12-SaaS上线与回滚手册.md) | 生产启用顺序、环境变量、Keycloak、监控、备份与回滚红线 |
| [13 SaaS 实施证据](docs/13-SaaS实施证据.md) | 提交序列、可复跑证据、剩余外部动作 |
| [14 AI Agent 研发成员 POC-1](docs/14-AI-Agent研发成员POC-1.md) | agent 服务身份、AGENT_DEV 角色、claim、API 与验收清单 |
| [15 AI Agent Runner POC-2](docs/15-AI-Agent-Runner-POC-2.md) | 参考 runner：领任务、心跳、执行、评论/工时、待评审 |
| [16 SDK 与 CLI 方案](docs/16-SDK与CLI方案.md) | Go SDK、devmaster CLI、认证、命令面、分阶段与验收 |
| [17 机器接入面](docs/17-机器接入面.md) | pump 写、graph-gateway 读、幂等与 UNKNOWN、验收边界 |
| [18 商会维度](docs/18-商会维度.md) | 企业身份、绑定与只读诊断：两个引用、四态、为何不拦写 |

原始需求：[docs/drafts/draft.md](docs/drafts/draft.md) ·
参考：[docs/drafts/jira-like-system-draft.md](docs/drafts/jira-like-system-draft.md)
