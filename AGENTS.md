# AGENTS.md — 给 AI 协作代理的项目约定

这份文件写给在这个仓里干活的 AI 代理（也包括三个月后忘了细节的人）。
它只讲**这个项目特有的东西**：不写通用编程常识，也不重复 README 里的产品介绍。

产品定位、需求边界见 [README.md](README.md) 与 [docs/02](docs/02-需求范围与系统边界.md)。

## 1. 一句话理解这个项目

devmaster 是**研发执行的事实源**：工作项、冲刺、版本、工时。它不拥有项目、账、部署、生产事件。

三条可追溯链是全部价值所在，任何改动都应该问一句「它让哪条链更通还是更断」：

```text
链 A 影响面   BUG → 影响版本 → 部署 → 客户
链 B 投入产出 工时 → PPM(LABOR) → FI → 项目毛利
链 C 交付合规  版本 → approver 审批 → artifact 证据 → 部署
```

## 2. 技术栈与目录

```text
backend/          Go 1.27 · gRPC(buf) + net/http · ent · PostgreSQL 18(RLS) · Temporal · NATS JetStream
backend/client/   Go SDK（devmaster.Client）
backend/cmd/devmaster/ CLI（人类 + agent）
web/              Next.js 15 · React 19 · 无 UI 库（手写 CSS）
proto/dev/v1/     契约唯一来源；backend/gen/go 是生成物，不要手改
docs/01–16        设计与裁决。01 评估、04 模型、06 契约、08 里程碑、10 控制台、11–16 SaaS/Agent/CLI
scripts/          运维脚本（dev-stack / keycloak-dev / bootstrap-db / saas_* / agent_* …）
deploy/keycloak/  devmaster realm 与 orchard devmaster-web / devmaster-agent / devmaster-cli client 声明
deploy/cloud-pivot/ 共享租户登记清单 / adapter release 模板
```

**四层结构**（后端）：`domain`（纯逻辑，不 import 传输层）→ `application`（用例）→ `adapter/postgres`（持久化）→ `transport/{grpc,http}`。

## 3. 常用命令

```bash
make status                 # 全栈状态（基础设施 + 应用层）
make up / make down         # 起停应用层（Keycloak/registry/server/web），不动基础设施
make check                  # buf lint + go vet + go test（提交前必跑）
make test-integration       # 真连 PG
make web-check              # tsc --noEmit
make web-env                # 首次生成 web/.env.local（session secret 随机）
make saas-acceptance        # 双租户平台 + RLS 验收（需平台/DB 环境变量）
make saas-preflight         # 上线前检查（迁移/RLS/角色/issuer/platform health）
```

登录控制台用 `./scripts/keycloak-dev.sh info` 查看测试账号。

## 4. 硬约定（违反会被测试或生产环境挡住）

### 4.1 领域错误必须翻译成人话

领域层用 `apperr.Kind*` 表达语义，传输层翻译成 HTTP/gRPC 码。**唯一索引冲突也要翻译**——
`sprints_one_active_idx` 曾经返回 `internal error`，用户对着它猜不出「你得先结束上一个冲刺」。

写新端点时先问：**这个操作有哪些唯一索引/前置条件会拦？**

### 4.2 写操作的身份一律取自会话

控制台的 `/api/*`（读和写）都走 BFF HMAC v2 签名，覆盖
`ts + method + path + query + sha256(body) + organization`；`actor` 与角色**放在 body 里**
（签名覆盖 body，改不动；header 不参与签名，放身份等于留一个可篡改的口子）。

客户端传什么都覆盖不了 `submitted_by` / `author_id`。

### 4.3 append-only 的表不能删

`work_item_events`、`work_logs` 有触发器拒绝 `UPDATE/DELETE`。
**造演示数据前先想清楚怎么收场**——这两张表一写就收不回来。

可删的：`comments`、`work_item_links`、`release_records`、`versions`、`sprints`。

### 4.4 前端无 JS 优先

除看板拖拽（`app/board/draggable-board.tsx`）外，所有页面都是 server component + 原生 `<form>` + 303 回跳。
写操作走 `app/api/**/route.ts` 的 BFF 通道，签名在服务端完成。

加新页面时默认不要 `"use client"`。

### 4.5 状态机与校验由后端给

前端不复制状态机：工作项的可流转目标由 `GET /api/work-items` 的 `next_statuses` 返回，
来自领域 `AllowedTransitions`。硬编码在前端，状态机一改界面就骗人。

### 4.6 契约变更走 proto

改 `proto/dev/v1/*.proto` → `make proto` → 生成物入库。不要手改 `gen/go`。

## 5. 机器接入面（2026-12-11 起）

本仓有两条给外部组件的接入面，细则见 [docs/17](docs/17-机器接入面.md)：

- **写**：pump 的目标 `devmaster/work-item` 调契约形 CLI（`operations` /
  `submit` / `status`），身份是**操作者本人的会话**。不新开机器写身份——
  `AGENT_DEV` 建不了工作项，伪造 HUMAN 机器主体会让审计分不清人。
- **读**：Business Graph Gateway 转发 `graph-ui` 人员令牌读
  `EngineeringSceneService`。`auth.client_allowlists` 按 `azp` 只放开这一个
  只读 RPC；验签只认 `aud`，所以白名单是"读场景的会话不能写"的唯一保证。

新增 op / 新场景时：op 只进 `cmd/devmaster/intent.go` 的 `opRegistry`；
新 RPC 必须登记 `MethodRules`（覆盖率测试盯着）；新增只读接入方先问
"要不要进 client_allowlists"。

## 5a. 商会维度（2026-12-11 起）

本仓的租户可以被 Chamber 识别为**某个会员企业的一个部署**，细则见
[docs/18](docs/18-商会维度.md)，跨仓裁决见 chamber
`docs/design/chamber-org-dimension-v1.md`。

- 两个引用，**不能互推**：`chamberOrganizationRef`（商会组织，`chamber:<ns>:<uuid>`）
  与 `chamberMemberRef`（本企业 `org_ref`，如 `ACME-PAPER`），分别落在
  `organization_external_refs` 的 `chamber` / `chamber_member` 两个 system 上。
- **全有全无**：开户时只给一条直接 `400`；读取侧 `ChamberBinding` 只有一条时返回
  `ErrNotFound`，调用方必须 fail-closed——半套绑定第一次调准入才失败，最难排查。
- **只做粒度校验**：`organization_ref` 是 Chamber 签发的不透明值，本仓不解析内部
  uuid、不据此推导权限。
- **不复制** Chamber 的会员状态/资质/信用，也不把商会塞进 `organization_id` 轴
  （那是数据所有权，21 张表 FORCE RLS 的谓词）。
- **诊断不拦写**：`/api/chamber/registration` 只读，返回 `VALID` / `INVALID` /
  `UNKNOWN` / `UNBOUND` 四态。`INVALID` 与 `UNKNOWN` 不能归并——前者找人，后者查网。
  **没有任何写路径读这个结论**：企业内研发不该因商会状态停摆，商会也不能成为本仓
  的可用性依赖（chamber 红线 7）。
- 用的是 Chamber 的**窄** RPC `EvaluateDeploymentIdentity`，不是
  `EvaluateProviderAdmission`（后者要 Cloud Pivot 租户、CERTIFIED 能力认证、行业标准
  与信用门槛，是"派单"语义）。
- 桩在 `backend/internal/platform/chamber/chamberv1/`，是只声明一个方法的**手工窄桩**，
  生成自 chamber `5434627`。chamber 改签名时要重新生成；不一致会以 `Unimplemented`
  在第一次调用时暴露。
- 仍未做：反向登记（开户不会自动去 Chamber 提交资质）、多商会
  （`organization_external_refs` 主键 `(organization_id, system)` 限死一个）。
  两个缺口都在 docs/18 §6 登记。

## 6. 已知的坑（踩过的）

| 坑 | 表现 | 处理 |
|---|---|---|
| 本机沙箱注入 `NODE_OPTIONS` | `next dev` 启动即退出，报 `safe-delete` / `.next` 删除失败 | `env -u NODE_OPTIONS make web-dev`（`make up` 已内置） |
| JSX 兄弟元素 | 往 `{cond ? (...) : (...)}` 的 else 分支插新元素，报「must have one parent element」 | 把 `: (` 改成 `: null}`，让元素平级 |
| Keycloak 内置 scope | realm import 时 `profile`/`email`/`roles` 尚未创建，引用被**静默忽略**，登录报 `Invalid scopes` | 在 realm JSON 的 `clientScopes` 里显式定义 |
| `go run` / `pnpm` 派生子进程 | 杀父进程后端口仍被占 | 先 `pkill -P <pid>` 再杀父（`dev-stack.sh` 已处理） |
| 造数据用错产品 | HOSP 已有 ACTIVE 冲刺，用它验证「开始新冲刺」必然撞唯一约束 | 验证脚本要选没有 active 冲刺的产品 |
| dev 与 build 混跑 | `next dev` 在跑时执行 `next build`，两者写同一个 `.next`，互相覆盖 chunk，报 `Cannot find module './574.js'` | `make down` → `rm -rf web/.next` → `make up`；`make web-build` 已加端口检查会直接拒绝 |
| 幂等记录与业务写不同事务 | 客户端超时落在业务提交之后会丢记录，同键重提再写一次（2026-12-11 修：落记录脱离请求取消） | 并发同键与"提交后崩溃"仍可双写；彻底修需把记录并入业务事务（docs/17 §2.3） |
| 新建库起不来：runtime role can CREATE in public | schema 权限是每库一份，迁移只跑一次 | `grant-runtime.sql` 已补 `REVOKE CREATE`；新库跑完迁移后重跑它 |

## 7. 提交约定

- Conventional Commits 前缀 + 中文正文；正文说清**为什么**，不只是改了什么。
- 提交前跑 `make check`（后端）+ `make web-check`（前端）。
- 一次提交一个主题。跨仓改动（devmaster + artifact + subject-registry）各自提交，
  在提交信息里互相引用 hash。

## 8. 跨仓依赖

`backend/go.mod` 有两个本地 replace：

```text
github.com/xiaofeiwu/artifact          => ../../artifact
github.com/xiaofeiwu/subject-registry  => ../../../portals/subject-registry
```

**克隆时需把 artifact 放在 devmaster 同级、subject-registry 放在 `~/portals/` 下**，
否则 `go build` 直接失败。这是有意的：两个仓的契约就是编译期依赖，不该靠复制粘贴同步。

## 9. 验收口径

「测试绿」不等于「能用」。这个项目的历次 bug 都在**真栈**里才暴露：

- 只跑单测会漏掉：唯一约束、RLS、CAS 冲突、JSON 字段名不匹配、Keycloak 配置。
- 涉及写链路的改动，至少跑一次 `make up` + 浏览器操作 + 查库核对。
- 报表类改动用 `make perf-baseline` 看 P95，别只看功能对不对。

---

## 租户与身份(必读)

本仓参与 PLaaS 多租户体系。**先认清两件事不是一回事**:

| | 人身份 | 租户身份 |
|---|---|---|
| 回答 | 这个外部 id 是**谁** | 这次请求属于**哪个租户** |
| 权威源 | subject-registry(锚点)+ IdP | 本仓控制面成员关系 |
| 作用域 | **跨租户全局** | 租户内 |

**人身份不分租户**:同一个锚点可以同时是租户 A 的员工和租户 B 的顾问。
给身份表加 `tenant_id` 会制造两份"同一个人",并让"跨租户存在"无法表达。

## 本仓的租户键

**SaaS 共享租户 P0–P4 已完成（2026-12-10）；方案见
[docs/11](docs/11-SaaS共享租户与RLS改造方案.md)，上线见
[docs/12](docs/12-SaaS上线与回滚手册.md)，证据见 [docs/13](docs/13-SaaS实施证据.md)。**

- 认证用 OIDC JWT(`Auth.Issuer`)。本地是 devmaster realm;SaaS 目标是
  orchard Organizations(D1)。
- 人身份:验签后的 `sub` 去 subject-registry 查锚点,
  **必须带与登记时相同的 issuer**(`SubjectIssuer` 应取 token 的 issuer,不能写死配置)。
- **RLS 已存在**:当前 21 张表 `ENABLE` + `FORCE ROW LEVEL SECURITY`,
  策略读 `app.organization_id`;运行时角色 `devmaster_app` 非 owner、非 superuser、
  `NOBYPASSRLS`,启动时会校验角色与策略。
- **SaaS 控制面已建根与成员**:有 `organizations` / `organization_members` /
  `organization_external_refs` / `organization_repos`;平台开户/停用/恢复/导出/席位 API 已建（`/platform/v1/tenants`、`/export`、`/usage`）；Gitea webhook 已按 `organization_repos` 逐租户解析；PPM company_ref、approver tenant_id、artifact owner org 已逐组织解析；notify intent 已加 `tenant_ref`；批处理 `report-snapshot` / `snapshot` / `reconcile` / `gitea-reconcile` 都支持 `-all-active`（控制面枚举 + 逐租户 runtime）。
  Cloud Pivot 侧已登记 devmaster product / adapter release / shared runtime target，并用真实
  `sharedtenant.Client` 与平台 `EnsureSharedTenantComponent` 路径验证开户落库；完整商业/身份控制面
  工作流（tenant/billing/subscription/enrollment/worker）仍待联验。
  本仓双租户验收入口 `make saas-acceptance`，上线预检 `make saas-preflight`；运营 CLI
  `cmd/tenant-admin`（状态变更走 platform API）；`DEVMASTER_ENV=production` 强制 orchard issuer、
  platform addr/token、BFF secret ≥32。
  不要把产品契约联验当成生产已启用；生产 TLS/监控/备份仍按 docs/12 推进。
- 数据库按用途拆 DSN:`runtime`(业务)、`control`(租户根/成员)、`relay`(outbox,唯一 BYPASSRLS)。
  进程启动会拒绝 superuser/BYPASSRLS/owner 的运行角色；gRPC 写方法按 `MethodRules.Write`
  在组织非 ACTIVE 时拒绝，HTTP 写端点由 `tenantGuard` 做同样检查。
- 平台 API：`/platform/v1/tenants`、`/deactivate`、`/suspend`（别名）、`/resume`、`/export`、
  `/exports/{ref}`、`/usage`、`/health`；静态 Bearer，生产必须 TLS。
- 租户键:RLS 用 `organization_id`(uuid);跨系统用 `organizations.code`;
  人身份仍跨租户全局。
- `recipientForApprover` 依次用 `approver` 与 `keycloak` 两个 source 查同一字符串——
  这是两套命名空间,只有 keycloak 来源需要 issuer。

## 红线

1. **不要把租户 id 存进身份目录。** subject-registry 是身份目录,不是成员关系表。
2. **不要用租户 id 构造人身份的键。** 人身份键只有 `(issuer, sub)` /
   `(source_system, external_id)`;把 tenant 拼进去,同一个人在不同租户里会变成两个锚点。
3. **不要把本地 id 冒充 OIDC sub。** 本地 id 用 `MANUAL` 登记且不带 issuer。
4. **租户声明必须与成员关系交叉校验**,不能只信 claim,也不能只查成员表。
   P1 已落地:每个请求用 `(organization_id, issuer, subject)` 查 `organization_members`;
   不要退回到只信 JWT 的 organization/org_ids claim。
5. **跨租户读取必须显式标注**,并在审计脚本的排除清单里登记理由。

### 本仓特有的坑

- `ResolveSubject` 是**按三元组** `(sourceSystem, issuer, externalID)` 解析。
  少传 issuer 会解析不到(OIDC 别名),或错误命中(空 issuer 的存量行)。
- 跨仓联调时:`keycloak` source 的别名由各接入方用自己的 issuer 登记,
  devmaster 只能查到**与自己 issuer 相同**的那些。

## 验证

```bash
make check
make web-check
python3 scripts/check_saas_tenancy_inventory.py --database-url devmaster_dev --fail-on-known
make saas-preflight
make saas-acceptance
# 跨仓租户隔离审计(直接查运行中的库)
bash ~/apps/plaas/scripts/tenancy-audit.sh --only <本仓>
```

注意:本机连接用户是 superuser,**superuser 永远绕过 RLS**。
要证明隔离真实生效,必须 `SET ROLE` 到 NOBYPASSRLS 角色(见
`plaas/docs/03-local-env-prerequisites.md` §3)。

## 详细文档

- `~/apps/plaas/docs/04-identity-vs-tenancy.md` — 身份与租户的边界、各仓现状、红线
- `~/apps/plaas/docs/01-tenancy-contract.md` — TenantKey 契约(多种形态)
- `~/apps/plaas/docs/02-tenancy-maturity-matrix.md` — 各仓实测档位
