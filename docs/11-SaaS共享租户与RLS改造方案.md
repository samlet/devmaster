# 11 SaaS 共享租户与 RLS 改造方案（V1）

- 日期：2026-12-09
- 状态：**P0–P3 已实施；P4 基本完成；P5 预检脚本已落地（2026-12-09）**。§1 描述的是 P0 前的基线，最新落地范围见下方“实施进度”。
- 前置阅读：[03 总体架构](03-总体架构与技术落地.md)、[04 领域模型](04-领域模型与数据设计.md)、[06 集成契约](06-集成契约与事件设计.md)
- 上线手册：[12 SaaS 上线与回滚](12-SaaS上线与回滚手册.md)
- 实施证据：[13 SaaS 实施证据](13-SaaS实施证据.md)
- Cloud Pivot 登记清单：`deploy/cloud-pivot/devmaster-shared-tenant.json`；adapter release 模板：`deploy/cloud-pivot/devmaster-shared-adapter-release.example.json`（Cloud Pivot 侧 `925d032` 已加契约测试接受 devmaster 声明）
- 实施进度：
  - **P0 已完成**：AGENTS/docs 漂移修正；`scripts/check_saas_tenancy_inventory.py` 结构清单；`make tenancy-inventory`。
  - **P1 已完成**：`0010_tenancy_control.sql`（organizations / organization_members / external_refs / repos）；auth 双 issuer + 本地成员校验；Web session 带组织、组织选择/切换；BFF 签名覆盖 method/path/query/body/organization；所有 `/api/*` 读面也签名。
  - **P2 已完成**：四角色/四 DSN、复合外键、`product_counters`/outbox/inbox 纳入 RLS、schema CREATE 收权、启动角色+策略校验；gRPC 写方法与 HTTP 写端点对 SUSPENDED/ARCHIVED 返回只读拒绝。
  - **P3 已完成**：`0013_platform_tenant.sql`；`/platform/v1/tenants` 开户幂等、deactivate/resume、审计；`/export` 生成版本化导包、`GET /exports/{ref}` 一次性核销、`/usage` 席位；平台面独立 listener + 静态 Bearer。
  - **P4 进行中**：Gitea webhook 已按 `organization_repos` 找租户、secret_ref 从环境解析，未知 repo 404；PPM `company_ref`、approver `tenant_id`、artifact `owner org` 已按 `organization_external_refs` 逐组织解析（开户可带 `companyRef` / `approverTenantId` / `artifactOrgId`，缺失时对应链路 fail-closed）；notify 的 intent 已加 `tenant_ref`（与接入方 `tenant` 分离），dedupe key 按租户隔离；批处理已提供 `report-snapshot` / `snapshot` / `reconcile` 的 `-all-active`（控制面枚举 + 逐租户 runtime）；`gitea-reconcile` 也支持 `-all-active`（按 organization_repos 逐租户）；Cloud Pivot 联合验收、备份恢复仍待做；本仓双租户验收脚本 `scripts/saas_two_tenant_acceptance.py` 已跑通（开户/RLS/停用/导出/恢复）。P5 预检 `scripts/saas_preflight.py`（迁移版本/RLS 清单/角色/issuer discovery/platform health）已在本地通过。生产配置门禁已要求至少一个 `organizations=true` issuer、platform addr/token、BFF secret ≥32。orchard client 声明在 `deploy/keycloak/orchard-devmaster-client.json`，并已复制到 local-idp `realms/orchard/clients/devmaster-web.json`；实测 token `aud=devmaster-api`、`azp=devmaster-web`、`organization={saleshub-dev:{id}}`；`TestOrchardTokenResolvesTenant` 用真实 token 跑通 discovery → organization claim → organizations 映射 → organization_members 角色。
- 外部参考：
  - cloud-pivot：[docs/design/shared-tenant-v1.md](../../../portals/cloud-pivot/docs/design/shared-tenant-v1.md)
  - tu：[docs/design-saas-shared-tenant-v1.md](../../tu/docs/design-saas-shared-tenant-v1.md)
  - PLaaS：[01-tenancy-contract.md](../../plaas/docs/01-tenancy-contract.md)、[04-identity-vs-tenancy.md](../../plaas/docs/04-identity-vs-tenancy.md)

## 0. 结论

1. **RLS 不是从零开始。** 仓里已有 16 张表 `ENABLE` + `FORCE ROW LEVEL SECURITY`，策略读 `app.organization_id`；运行时角色 `devmaster_app` 非 owner、非 superuser、`NOBYPASSRLS`；`InOrgTx` 在每个事务内用 `set_config(..., true)` 设置组织。实测：不设 GUC 查到 0 行，设组织 1 查到 3 个产品，设不存在的组织查到 0 行（§1.1）。
2. **真正缺的是 SaaS 控制面。** 没有 `organizations` 表（[04](04-领域模型与数据设计.md) 设计了，但迁移从未建）；没有成员关系与租户内角色；没有生命周期；没有平台开户/停用/恢复/导出契约；控制面与运行面共用一个 DSN、一个角色。
3. **Keycloak 已接，但租户模型还是旧的。** 后端用 go-oidc 验 JWT，控制台用 Keycloak 授权码 + PKCE；本地 `make up` 起的是 `:18281` 的专用 `devmaster` realm。该 realm 用用户属性 `org_ids`，**不是 Organizations**；`orchard` 才开了 Organizations（13 个组织）。SaaS 应迁到 orchard Organizations，并做双 issuer 过渡。
4. **目标形态：** 单套 devmaster + 单套 PostgreSQL 服务多个租户；`organization_id` 是 RLS 键，`organizations.code` 是跨系统租户键；Cloud Pivot 只负责订阅、计费与生命周期编排，devmaster 自己证明隔离。

一句话给评审：**这不是“给表加个 tenant_id”的项目，而是把已有的组织隔离升级成可开户、可停用、可导出、可证明的共享租户产品。**

## 1. 当前事实（以代码和实库为准）

### 1.1 已经有的

**RLS 覆盖（实库 `devmaster_dev`）**

| 表 | `organization_id` | RLS | 备注 |
| --- | --- | --- | --- |
| `products` | 有 | `ENABLE` + `FORCE` | `UNIQUE (organization_id, key)` |
| `work_items` | 有 | `ENABLE` + `FORCE` | `UNIQUE (organization_id, key)`；`UNIQUE (organization_id, id)` |
| `work_item_events` | 有 | `ENABLE` + `FORCE` | append-only 触发器 |
| `work_item_links` | 有 | `ENABLE` + `FORCE` | 唯一键缺 `organization_id` |
| `comments` | 有 | `ENABLE` + `FORCE` | |
| `boards` | 有 | `ENABLE` + `FORCE` | |
| `sprints` | 有 | `ENABLE` + `FORCE` | |
| `sprint_scope_events` | 有 | `ENABLE` + `FORCE` | |
| `sprint_snapshots` | 有 | `ENABLE` + `FORCE` | |
| `versions` | 有 | `ENABLE` + `FORCE` | |
| `release_records` | 有 | `ENABLE` + `FORCE` | |
| `work_item_commits` | 有 | `ENABLE` + `FORCE` | 已有同组织复合外键 |
| `work_logs` | 有 | `ENABLE` + `FORCE` | 已有同组织复合外键；append-only 触发器 |
| `repo_sync_cursors` | 有 | `ENABLE` + `FORCE` | |
| `report_daily_snapshots` | 有 | `ENABLE` + `FORCE` | |
| `idempotency_keys` | 有 | `ENABLE` + `FORCE` | 幂等键实际拼了组织 UUID，见 `idempotency.go` |
| `outbox_events` | 有 | **未开** | relay 跨组织扫描 |
| `inbox_events` | 有 | **未开** | consumer 写入；relay/排障会读 |
| `product_counters` | **无** | **未开** | 按 `product_id` 计数，创建前先校验产品属于本组织 |

**实测证据**

```text
$ psql -U devmaster_app -d devmaster_dev -c "select count(*) from products;"
0
$ psql -U devmaster_app -d devmaster_dev -c \
    "select set_config('app.organization_id','00000000-0000-0000-0000-000000000001',true);
     select count(*) from products;"
3
$ psql -U devmaster_app -d devmaster_dev -c \
    "select set_config('app.organization_id','00000000-0000-0000-0000-0000000000aa',true);
     select count(*) from products;"
0
```

- 策略形状统一为：
  ```sql
  USING (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid)
  WITH CHECK (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid)
  ```
- `devmaster_app`：`rolsuper=f`、`rolbypassrls=f`；所有表 owner 是 `devmaster_owner`。
- 事务边界：`backend/internal/platform/database/database.go` 的 `InOrgTx`；代码中共 73 处调用（不含测试）。
- 组织声明：gRPC 拦截器读 `org_id` 或 `org_ids[0]`；HTTP 读 `X-Organization-Id`，开发态可回退到 `demo_organization_id`。
- Outbox：业务写入与事件同事务；relay 用 `FOR UPDATE SKIP LOCKED` 领取。
- 工作流：`ReleaseInput.OrganizationID` 随工作流传递；活动侧用 `InOrgTx`。
- 幂等：`idempotency_keys` 的 `key` 实际是 `<organizationID>:<scope>:<key>`，跨租户不会撞。

**结论：** 按 PLaaS 成熟度矩阵的口径，本仓是 `forced` 档（16 张表），不是 `off`；组织级隔离的应用层与数据库层骨架已经成立。现在要补的是“SaaS 层”，不是重写 RLS。

### 1.2 Keycloak 现状（回答“OIDC 用了吗”）

**用了，但有三层要分清：**

| 层 | 现状 |
| --- | --- |
| 后端 OIDC 验签 | `internal/platform/auth` 使用 `go-oidc`，按 `Auth.Issuer` 做 discovery，按 `Auth.Audience` 校验；生产 `auth.enabled=false` 启动即拒绝 |
| 控制台登录 | `web/lib/oidc.ts`：Keycloak 授权码 + PKCE S256，client `devmaster-web`，默认 issuer `:18281/realms/devmaster` |
| 本地实例 | `make up` 启动 `scripts/keycloak-dev.sh`，在 `:18281` 起专用 Keycloak 26.7.4；`local-idp` 管理的共享实例在 `:8184`，里面也有 `devmaster` realm |

**本地两套 realm 的差异（实测）**

| 项 | `:18281` 专用（仓库 `deploy/keycloak/realm-devmaster.json`） | `:8184` 共享（local-idp 实例） |
| --- | --- | --- |
| realm | `devmaster` | `devmaster` |
| `organizationsEnabled` | 未声明（默认 false） | `false` |
| 组织声明 | 用户属性 `org_ids`，由 `devmaster-context` mapper 输出 | 同一个 mapper，但 alice/bob **没有 `org_ids` 属性** |
| client | `devmaster-web` | `devmaster-web`；无 `devmaster-service` |
| 用户 | alice/bob，带 `org_ids` | alice/bob，`attributes=null` |
| 与代码默认值 | web 默认 `:18281`；后端默认 issuer `:8180`（该实例未启动） | 共享实例，当前未被 `make up` 使用 |

**orchard 才是 Organizations 的样板：**

- `:8184/realms/orchard` 已开 `organizationsEnabled=true`，有 13 个组织（`saleshub-dev`、`fixture-a`、`cp-*` 等）。
- `sheets` 也在同一实例，`organizationsEnabled=false`；用户提到的三个 realm 里，只有 `orchard` 是 Organizations。
- 用 `local-idp token --realm orchard --client saleshub-bff --user saleshub-tester --scope 'openid organization:saleshub-dev'` 换出的令牌里，claim 形状是：
  ```json
  "organization": {"saleshub-dev": {"id": "e13172a0-350e-49d9-926c-7f7ad3c14bd3"}}
  ```
  即 **alias → {id}**，不是数组。这个形状决定了后端解析代码。
- devmaster realm 的 `org_ids` 是“用户属性数组”，一个用户可以有多个组织，但**没有组织成员关系、没有组织内角色、没有组织生命周期**；它只是 claim，不是租户权威源。

### 1.3 已有但还不是 SaaS 的部分

| 能力 | 现状 | 判断 |
| --- | --- | --- |
| 组织隔离 | `organization_id` + RLS | 可复用，不重做 |
| 租户根 | 没有 `organizations` 表；`organization_id` 是裸 UUID | 缺主数据、缺 code、缺生命周期 |
| 租户身份 | 来自 JWT claim；无本地成员关系校验 | 违反 PLaaS 红线“租户声明必须与成员关系交叉校验” |
| 角色 | Keycloak realm 角色（`DEV_ADMIN` 等），跨组织全局 | 同一人在租户 A 是 lead、租户 B 是 viewer 无法表达 |
| 控制台租户上下文 | session 只存 `sub/name/email/roles`，无组织 | 读面靠开发态默认组织；生产写面会 `missing X-Organization-Id` |
| 控制面/运行面 | server/worker/relay/consumer 共用一个 DSN、一个 `devmaster_app` | 无法做最小权限；relay 天然跨租户 |
| 生命周期 | 无开户/停用/恢复/导出/席位 | Cloud Pivot 无法接入 |
| 外部集成 | Gitea/artifact/approver/suite 都是单租户配置 | 多租户会串数据或全部失败 |
| 证据 | 无 RLS 覆盖测试、无跨租户矩阵、无租户级审计 | “测试绿”不等于隔离成立 |

### 1.4 真正的缺口（按阻塞程度排序）

| ID | 缺口 | 后果 | 证据 |
| --- | --- | --- | --- |
| **G1** | 没有 `organizations` 表与状态机 | 无法表达 ACTIVE/SUSPENDED/ARCHIVED；无法按 code 跨系统对齐；无法开户 | `to_regclass('public.organizations')` 为空；[04](04-领域模型与数据设计.md) 第 36 行只写在文档里 |
| **G2** | 没有 `organization_members`；角色来自 realm | 只信 claim；同一个人无法在不同租户有不同角色；成员被移出组织后旧 token 仍可写 | `auth.go` 直接取 `org_ids[0]` + `realm_access.roles` |
| **G3** | 控制台没有租户上下文；HTTP 读面信任 `X-Organization-Id` | 生产控制台写入失败；读面若暴露到非可信网络可跨组织读 | `web/lib/session.ts` 无 org；`server.go:507` 信任 header；`server.go:173` 注释要求网关注入但仓里没有网关 |
| **G4** | 控制面/运行面/relay 共用 DSN 与角色；无启动角色校验 | superuser/owner 误配时 RLS 静默失效；relay 能读所有租户 outbox；运行角色有 DELETE 授权，且对 `public` 有 CREATE | server/worker/relay/consumer 都 `database.Open(cfg.Database)`；`grant-runtime.sql` 给全表 DML；实测 `has_schema_privilege('devmaster_app','public','CREATE')=t` |
| **G5** | 没有平台 API（开户/停用/恢复/导出/席位）与审计 | Cloud Pivot 无法把 devmaster 当共享产品交付 | 无 `/platform/v1` 路由、无 platform 表 |
| **G6** | 外部集成是单租户配置 | Gitea webhook 全部落到同一组织；artifact/approver/suite 的 tenant/company_ref 全租户共用 | `Gitea.OrganizationID`；`Artifact.TenantID`；`Approver.TenantID`；`Suite.CompanyRef` |
| **G7** | 跨组织引用未被复合外键约束 | 知道 UUID 就能把工作项挂到别组织的产品/版本/冲刺；RLS 只保护“行”，不保护“引用” | 大多数 FK 只引用 `id`；`work_item_links_unique` 缺 org |
| **G8** | 没有 RLS 覆盖门禁与租户级观测 | 新表/新查询漏 org 谓词不会被发现；RLS 拒绝率、无上下文失败不可见 | 无 `check_*tenancy*` 脚本；日志只带 organization_id |
| **G9** | 文档与代码漂移 | 后续代理按文档做错决策 | [AGENTS.md](../AGENTS.md) 第 147 行“无 RLS、无租户列”；[03](03-总体架构与技术落地.md) 第 201 行“relay/consumer 独立 BYPASSRLS 角色”未实现 |
| **G10** | 业务表的人员标识只存 `sub`，不存 issuer | 双 issuer 过渡期同一 `sub` 可能被误认；审计无法区分来源 | `reporter_id` / `assignee_id` / `author_id` / `actor_id` 都是 text |

### 1.5 文档漂移，先纠正

- [AGENTS.md](../AGENTS.md) 第 140–147 行说“单部署，无 SaaS 租户维度；无 RLS、无租户列”。**RLS 和组织列实际存在**；这句应改为“有组织级 RLS，但没有 SaaS 租户控制面”，并链接本文。
- [03](03-总体架构与技术落地.md) 第 42 行说“组织注入从 token 取，拒绝前端传入”；实际 HTTP 面从前端 header 取。
- [03](03-总体架构与技术落地.md) 第 201 行说 relay/consumer 用独立 `BYPASSRLS` 角色；实际三个进程都用 `devmaster_app`，outbox/inbox 只是没开 RLS 才没坏。
- [04](04-领域模型与数据设计.md) 第 36 行设计了 `organizations` 表，但迁移里没有。
- PLaaS 的 [`02-tenancy-maturity-matrix.md`](../../plaas/docs/02-tenancy-maturity-matrix.md) 当前**没有 devmaster 行**；P0 应把本仓登记进去（`tenancy-audit.sh` 加目标），否则跨仓审计会漏掉这 16 张 RLS 表。

**处理原则：P0 先改文档，避免“按文档改代码”产生第二套事实。** 本文以代码和实库为准。

## 2. 目标模型与不变量

### 2.1 目标关系

```text
Cloud Pivot tenant_ref / subscription
  │  只负责：订阅、计费、生命周期编排
  ▼
orchard Keycloak Organization（alias = 租户 code）
  │  只负责：人身份 (issuer, sub)、组织成员关系
  ▼
devmaster organizations（id uuid, code, status）
  ├─ organization_members（issuer, subject, roles）   ← 本地授权依据
  ├─ products / work_items / sprints / versions / ...  ← organization_id + RLS
  └─ organization_external_refs（artifact / approver / ppm / notify / gitea）
```

- **人身份跨租户全局**：subject-registry 的锚点不变；同一人可以属于多个租户。
- **租户身份租户内有效**：`organizations.code` 是跨系统对齐键；`organization_id` 是 RLS 键。
- **平台只编排**：Cloud Pivot 不碰 devmaster 的库；隔离由 devmaster 的 RLS + 成员关系证明。

### 2.2 必须始终成立

| 编号 | 不变量 |
| --- | --- |
| I-1 | 租户与操作者由服务端从已验签令牌或 BFF 签名解析，**不信任请求体/客户端 header 的租户声明** |
| I-2 | 每条租户业务行都有直接 `organization_id`；不靠父链推导 |
| I-3 | 父子引用、链接、事件、工时、发布必须同组织（复合外键或服务层校验） |
| I-4 | 缺租户上下文时业务仓储直接报错；不允许回退到“全部组织”或固定组织 |
| I-5 | RLS fail-closed：GUC 缺失或为空时无行可见，`WITH CHECK` 拒绝跨组织写入 |
| I-6 | 运行角色非 owner、非 superuser、`NOBYPASSRLS`；relay 是唯一受控的跨租户角色 |
| I-7 | Outbox/Inbox 是租户事实的一部分；运行角色只能看本组织，relay 才能跨组织 |
| I-8 | 停用/恢复/导出有幂等键、审计与明确的状态机；停用不等于删数据 |
| I-9 | 每阶段可独立部署与回滚；回滚不得通过关闭 RLS 恢复旧行为 |
| I-10 | 任何跨租户扫描/绕过必须在代码中显式标注，并登记到审计脚本白名单 |

## 3. 数据模型

### 3.1 `organizations`（租户根，控制面）

```sql
CREATE TABLE organizations (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    code               text NOT NULL UNIQUE,        -- Keycloak org alias / 跨仓租户键
    name               text NOT NULL,
    status             text NOT NULL DEFAULT 'ACTIVE'
                       CHECK (status IN ('ACTIVE', 'SUSPENDED', 'ARCHIVED')),
    keycloak_issuer    text,                        -- 生产必填；legacy 可为空
    keycloak_org_id    uuid,
    keycloak_org_alias text,
    plan               text NOT NULL DEFAULT 'standard',
    purge_after        timestamptz,                 -- ARCHIVED 后的清理时间，可空
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT organizations_code_shape
        CHECK (code ~ '^[a-z0-9][a-z0-9-]{1,62}$'),
    CONSTRAINT organizations_kc_org_unique
        UNIQUE (keycloak_issuer, keycloak_org_id)
);
```

- **不放 RLS**：它是控制面表，由 `devmaster_control` 访问；运行角色无任何权限。
- `code` 从 Keycloak Organization alias 派生，**不在各仓手填**；同一 org 在 artifact/approver/PPM/notify 用同一个 code。
- alias 视为**不可变**：改名等于换租户键，会让跨系统映射全断；必须走受控迁移，不能直接改 Keycloak。
- alias 统一小写、连字符；开通时若 alias 不符合 `code` 形状，拒绝开户而不是产品侧改名。
- 现有单租户数据的 `code` 由部署配置 `DEVMASTER_TENANT_CODE` 指定（本地默认 `devmaster-local`），不拿产品 key 猜。

### 3.2 `organization_members`（租户内角色）

```sql
CREATE TABLE organization_members (
    organization_id uuid NOT NULL REFERENCES organizations (id) ON DELETE RESTRICT,
    issuer          text NOT NULL,
    subject         text NOT NULL,
    anchor_id       text,                           -- subject-registry 锚点，可空，异步补
    roles           text[] NOT NULL DEFAULT '{}',
    status          text NOT NULL DEFAULT 'ACTIVE'
                    CHECK (status IN ('ACTIVE', 'SUSPENDED')),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (organization_id, issuer, subject)
);
CREATE INDEX organization_members_subject_idx
    ON organization_members (issuer, subject);
```

- **角色落在本地成员关系**，不再用 Keycloak realm 角色做租户授权。
- `roles` 取值仍为 `DEV_ADMIN` / `DEV_LEAD` / `DEV_MEMBER` / `DEV_VIEWER` / `RELEASE_APPROVER`；加 CHECK 限定集合。
- Keycloak Organizations 成员关系是“登录时能进哪个租户”的权威源；本表是“进租户后能做什么”的授权源。两者必须同时成立（I-1 + PLaaS 红线 4）。
- 成员被移出时：先改 Keycloak，下一次登录 claim 里就没有该 org；本表置 `SUSPENDED`。旧 token 在有效期内仍可能带 org claim，所以本表状态必须逐请求校验，不能只信 claim。

### 3.3 外部系统映射（控制面）

```sql
CREATE TABLE organization_external_refs (
    organization_id uuid NOT NULL REFERENCES organizations (id) ON DELETE RESTRICT,
    system          text NOT NULL,                  -- artifact / approver / notify / ppm / gitea
    external_id     text NOT NULL,
    secret_ref      text,                           -- 只存引用，不落明文
    updated_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (organization_id, system),
    UNIQUE (system, external_id)
);

CREATE TABLE organization_repos (
    organization_id    uuid NOT NULL REFERENCES organizations (id) ON DELETE RESTRICT,
    repo_full_name     text NOT NULL UNIQUE,        -- Gitea owner/repo
    webhook_secret_ref text NOT NULL,
    active             boolean NOT NULL DEFAULT true,
    PRIMARY KEY (organization_id, repo_full_name)
);
```

- 现有单租户配置（`artifact.tenant_id`、`approver.tenant_id`、`suite.company_ref`、`notify.tenant`）在 P1 回填成 org 1 的映射；P4 改成逐组织查询。
- **查不到映射必须 fail-closed**，不能回退到默认组织。默认组织是跨租户泄露的常见来源。

### 3.4 平台生命周期表

```sql
CREATE TABLE platform_tenant_provisions (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_ref      text NOT NULL,                  -- Cloud Pivot tenant_ref
    provision_key   text NOT NULL,                  -- <subscription_id>/1
    request_hash    bytea NOT NULL,
    organization_id uuid NOT NULL REFERENCES organizations (id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_ref, provision_key)
);

CREATE TABLE platform_tenant_bindings (
    tenant_ref         text PRIMARY KEY,
    organization_id    uuid NOT NULL UNIQUE REFERENCES organizations (id),
    subscription_id    text,
    state              text NOT NULL DEFAULT 'READY'
                       CHECK (state IN ('READY', 'NEEDS_ATTENTION')),
    credential_hash    bytea,                       -- 只存 SHA-256，永不回读明文
    credential_version integer NOT NULL DEFAULT 0,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE tenant_export_deliveries (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid NOT NULL REFERENCES organizations (id),
    digest          bytea NOT NULL,                 -- 整个 data 文档的 SHA-256
    counts          jsonb NOT NULL,
    body_ref        text NOT NULL,                  -- 对象存储/受控文件引用，不把大正文塞库
    expires_at      timestamptz NOT NULL,
    redeemed_at     timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE platform_tenant_audit_events (
    id              bigserial PRIMARY KEY,
    organization_id uuid,
    action          text NOT NULL,                  -- PROVISION / SUSPEND / RESUME / EXPORT / CREDENTIAL_ROTATE
    actor           text NOT NULL,                  -- 平台操作者/服务身份
    request_hash    bytea,
    payload         jsonb NOT NULL DEFAULT '{}'::jsonb,
    occurred_at     timestamptz NOT NULL DEFAULT now()
);
```

四张表全部是控制面，**不开 RLS**，只授 `devmaster_control`；运行角色无权限。

### 3.5 角色、DSN 与策略

| 角色 | 权限 | 用途 | DSN |
| --- | --- | --- | --- |
| `devmaster_owner` / `devmaster_migrator` | 表 owner、DDL | 迁移、受控 break-glass | `DEVMASTER_MIGRATION_DATABASE_URL` |
| `devmaster_control` | `organizations`、`organization_members`、`organization_external_refs`、`organization_repos`、四张 platform 表 | 登录/租户解析、平台 API、导出编排 | `DEVMASTER_CONTROL_DATABASE_URL` |
| `devmaster_app`（建议别名 `devmaster_runtime`） | 业务表 DML，非 owner、`NOBYPASSRLS` | server/worker/consumer 的业务事务 | `DEVMASTER_RUNTIME_DATABASE_URL` |
| `devmaster_relay` | 仅 `outbox_events` 的 `SELECT/UPDATE`；`BYPASSRLS` | outbox relay | `DEVMASTER_RELAY_DATABASE_URL` |

配置规则：

- 开发/测试：允许只配 `DATABASE_URL`，回退到单角色；启动时打印警告。
- 生产：必须显式配 migration/control/runtime/relay 四套；缺一拒绝启动。
- RLS 是隔离兜底，不是加密：能执行任意 SQL 的角色仍可 `SET app.organization_id` 换租户。应用层的 `organization_id` 谓词、参数化查询与最小权限必须同时保留；不要把 RLS 当成 SQL 注入的替代品。
- 启动校验 `devmaster_app`：可登录、非 superuser、无 `BYPASSRLS`、不是当前 schema 内业务表 owner、`has_schema_privilege('public','CREATE')=false`。任一不满足拒绝启动。
- **实测 `devmaster_app` 通过 `PUBLIC` 继承了对 `public` 的 `CREATE`**（直接授权只有 `U`），所以 P2 必须先 `REVOKE CREATE ON SCHEMA public FROM PUBLIC`，否则新加的启动校验会直接拒绝。这也是“先把校验加上、再修权限”的顺序不能反的原因。
- 启动校验策略：用 `pg_policies` 收集每张表的 GUC 名，要求所有租户表只读 `app.organization_id`；新增表漏策略时启动失败（参考 PLaaS `pgpolicy.VerifyGUCs`）。

策略统一保持现有形状，不引入 `app.bypass_rls` 业务分支：

```sql
ALTER TABLE <tenant_table> ENABLE ROW LEVEL SECURITY;
ALTER TABLE <tenant_table> FORCE ROW LEVEL SECURITY;
CREATE POLICY <table>_org_isolation ON <tenant_table>
  USING (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid)
  WITH CHECK (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid);
```

### 3.6 复合外键与唯一键（P2 的核心工作）

现有大部分外键只引用父表 `id`。RLS 只约束“这一行的 organization_id”，**不约束外键指向的行属于哪个组织**；UUID 不可猜只是降低了概率，不是隔离。

需要补的约束（示意，迁移时用 `NOT VALID` + `VALIDATE` 降低锁表时间）：

| 子表 | 新外键 | 父表需要 |
| --- | --- | --- |
| `work_items` | `(organization_id, product_id)` | `products (organization_id, id)` |
| `work_items` | `(organization_id, parent_id)` | `work_items (organization_id, id)` |
| `work_items` | `(organization_id, sprint_id)` | `sprints (organization_id, id)` |
| `work_items` | `(organization_id, version_id)` / `(organization_id, affects_version_id)` | `versions (organization_id, id)` |
| `work_item_events` | `(organization_id, work_item_id)` | `work_items (organization_id, id)` |
| `work_item_links` | `(organization_id, from_id)` / `(organization_id, to_id)` | 同上 |
| `comments` | `(organization_id, work_item_id)` | 同上 |
| `boards` | `(organization_id, product_id)` | `products (organization_id, id)` |
| `sprints` | `(organization_id, board_id)` | `boards (organization_id, id)` |
| `sprint_scope_events` | `(organization_id, sprint_id)` / `(organization_id, work_item_id)` | `sprints` / `work_items` |
| `sprint_snapshots` | `(organization_id, sprint_id)` | `sprints` |
| `versions` | `(organization_id, product_id)` | `products` |
| `release_records` | `(organization_id, version_id)` | `versions` |
| `report_daily_snapshots` | `(organization_id, product_id)` | `products` |
| `work_logs` | `(organization_id, reversal_of)` | `work_logs (organization_id, id)` |

同时：

- `work_item_links_unique` 改为 `(organization_id, from_id, to_id, link_type)`。
- 父表补 `UNIQUE (organization_id, id)`：`products` / `boards` / `sprints` / `versions` / `work_items`（已有）/ `work_logs`。
- `product_counters` 增加 `organization_id`，回填自 `products`，加 FK + RLS；或者直接改为 `(organization_id, product_id)` 复合主键。
- `outbox_events` 唯一键从 `event_id` 改为 `(organization_id, event_id)`，避免两个租户的确定性 event_id 冲突被 `ON CONFLICT DO NOTHING` 静默吞掉。
- `inbox_events` 唯一键从 `(source_system, event_id)` 改为 `(organization_id, source_system, event_id)`。
- `idempotency_keys` 主键从 `key` 改为 `(organization_id, key)`（当前复合 key 已含 org，改造是显式化，不是行为变化）。
- 所有 `ON CONFLICT` 目标随唯一键一起改；漏改会在运行时 `42P10`，不是静默通过。

### 3.7 Outbox / Inbox

现状：两张表有 `organization_id` 但没开 RLS，运行角色能读所有租户的事件 payload。这在一个进程服务多租户时是真实的数据暴露面。

目标：

1. 两张表都开 `ENABLE` + `FORCE RLS`，策略同业务表。
2. `devmaster_app` 只授：
   - `outbox_events`：`SELECT, INSERT`（业务事务写事件；`FindByEventID` 读本组织）；
   - `inbox_events`：`SELECT, INSERT, UPDATE`（consumer 写状态）；
   - 都不给 `DELETE`。
3. 新建 `devmaster_relay`：`BYPASSRLS`，只授 `outbox_events` 的 `SELECT, UPDATE`；不授任何业务表。
4. 在租户审计脚本里登记 `devmaster_relay` 为**唯一允许跨租户**的运行角色，并写明理由。
5. relay 的 `PendingCount` / `ClaimBatch` 继续全局扫描；这是显式的跨租户路径（I-10）。

为什么不把 relay 改成逐租户调度：outbox 是全局队列，逐租户 `SKIP LOCKED` 会让空闲租户拖慢全局吞吐；devmaster 的量级不值得为它引入控制面枚举。用专用 relay 角色是更小的改动。tu 选择逐租户，是因为它的 worker 同时要处理业务循环；两者不矛盾。

### 3.8 状态守卫

`organizations.status` 的语义：

| 状态 | 读 | 写 | 登录 | 导出 | 说明 |
| --- | --- | --- | --- | --- | --- |
| `ACTIVE` | 允许 | 允许 | 允许 | 允许 | 正常 |
| `SUSPENDED` | 允许 | **拒绝** | 允许 | 允许 | 只读；停用不等于删数据 |
| `ARCHIVED` | 受控（已有会话只读） | **拒绝** | 拒绝新会话 | 允许（平台导出） | 注销保留期；Worker 跳过新业务 |

实现：

- 在 HTTP/gRPC 入口解析出租户后，从 `devmaster_control` 读 `organizations` 与 `organization_members`，把 `OrganizationStatus` 注入 context；缓存 5 秒，停用传播目标 < 30 秒。
- 写服务入口统一调用 `tenant.RequireActive(ctx)`；不要在每个 handler 里手写 if。
- 写方法清单（P2 逐项登记）：
  - `ProductService/CreateProduct`
  - `WorkItemService/{Create,Update,Transition,Assign,AddComment,AddLink,RemoveLink}`
  - `SprintService/{Create,Update,Start,Close,AddSprintItems,RemoveSprintItems,SnapshotSprint}`
  - `BoardService/MoveWorkItem`
  - `VersionService/{CreateVersion,UpdateVersion,AssignVersionItems,SubmitRelease}`
  - `WorkLogService/{LogWork,ReverseWorkLog}`
  - HTTP BFF 对应端点；Gitea webhook 写路径；consumer 的 release 启动。
- 读方法不拒绝 `SUSPENDED`，但 `ARCHIVED` 是否需要拒绝登录由产品决定；建议允许只读导出、拒绝新会话。

## 4. 身份与 Keycloak

### 4.1 目标：orchard Organizations

| 项 | 目标 |
| --- | --- |
| 人身份 realm | `orchard`（与 tu/Cloud Pivot 同一平面） |
| 租户权威 | Keycloak Organization（alias = `organizations.code`） |
| 浏览器 client | `devmaster-web`（confidential 或 public + PKCE；回调 `/api/auth/callback`） |
| API audience | `devmaster-api`（给机器/服务令牌） |
| 组织 scope | `organization`（Keycloak 26 内置） |
| 角色 | 不在 Keycloak 建租户角色；本地 `organization_members.roles` |
| 席位 | 从 Keycloak Organization 成员数读，不按本地成员表计费 |

落地要求：把 `organization` 加入 `devmaster-web` 的 default 或 optional client scopes（否则 claim 不出现）；给 client 挂 audience mapper，让 access token 的 `aud` 含 `devmaster-api`。

**claim 形状（实测）：**

```json
{
  "iss": "http://localhost:8184/realms/orchard",
  "aud": ["saleshub-api", "account"],
  "sub": "fc579e00-...",
  "organization": {
    "saleshub-dev": {"id": "e13172a0-350e-49d9-926c-7f7ad3c14bd3"}
  },
  "scope": "openid email organization:saleshub-dev profile"
}
```

这是 `saleshub-bff` 的实测样本，`aud` 是 `saleshub-api`；devmaster 要拿到 `devmaster-api`，需要在自己的 client 上挂 audience mapper。后端要按 **alias → {id}** 解析，不能假设数组。一个用户属于多个组织时，`organization` 里会有多个 key；此时必须要求显式选择，不能像现在这样取 `org_ids[0]`。

### 4.2 后端解析流程

```text
Authorization: Bearer <token>
  │
  ├─ 1. 取未验签的 iss，选择对应 verifier（orchard / devmaster legacy）
  ├─ 2. 验签、aud、exp；得到 (issuer, sub)
  ├─ 3. 解析 organization claim（新）或 org_id/org_ids（legacy）
  ├─ 4. 确定请求租户：
  │      - claim 里恰好 1 个 org → 用它
  │      - 多个 org → 必须带 x-organization-code，且 ∈ claim
  │      - 0 个 → 拒绝（不要回退到默认组织）
  ├─ 5. 查 organizations：keycloak_issuer + keycloak_org_id（或 alias）
  │      - 不存在 → 拒绝
  │      - status=ARCHIVED → 只允许导出/只读；按方法决定
  ├─ 6. 查 organization_members：(org, issuer, sub) 且 ACTIVE
  │      - 不存在 → PermissionDenied
  │      - roles 来自本表，不来自 realm_access
  └─ 7. 注入 Principal{Issuer, Subject, OrganizationID, OrganizationCode, Roles, Status}
```

- 第 4 步是关键：**不要把“第一个 org”当默认**。多组织用户必须明确选择；Web 的 org 切换会重新走这一步。
- 第 6 步是 PLaaS 红线 4 的落地：claim 证明“IdP 认为他在这个组织”，本表证明“这个产品授予他什么角色”；两者都成立才放行。
- `Principal` 增加 `Issuer`；`subjectregistry.ResolveSubject` 用 `principal.Issuer`，不能用全局 `cfg.Auth.Issuer`。否则 orchard 与 devmaster 两个 realm 的同一 sub 会被当成同一个人（PLaaS 已记录的真实缺陷）。
- **人员标识**：SaaS 目标只启用 orchard 一个 issuer，`sub` 是 UUID，`organization_members` 以 `(issuer, subject)` 为键。若过渡期必须双 issuer 并存，事件/审计表要补 `actor_issuer`，禁止只按 `sub` 关联；不要用租户 id 拼身份键。

### 4.3 Web 会话、组织选择与 BFF 签名

**现状问题：**

- `web/lib/session.ts` 只存 `sub/name/email/roles`，没有 org。
- `web/lib/bff.ts` 的签名只覆盖 `ts + body`，不覆盖 query 与 org；后端 `organizationFrom` 却从 header 取 org。这等于“身份在签名里，租户在签名外”。
- 读面（GET `/api/*`）完全不签名；生产只能靠网络隔离。

**目标：**

1. session 增加 `issuer`、`organizationId`、`organizationCode`、`organizationName`；`roles` 改为当前组织的角色。
2. 登录回调：
   - 解析 `organization` claim；
   - 0 个 → 登录失败并提示“未加入任何租户”；
   - 1 个 → 调后端 `POST /api/auth/context`（BFF 签名）换取本地成员关系与角色，写 session；
   - 多个 → 跳 `/select-org`，列出 claim 里的组织；用户选择后调后端校验并写 session。
3. 组织切换：
   - `POST /api/auth/org` 只接受 org code；
   - BFF 用 session 的 `(issuer, sub)` + code 调后端校验成员关系；
   - 成功后更新 session；失败不改变当前组织。
4. BFF 签名升级为：
   ```text
   HMAC(secret, ts + "\n" + method + "\n" + path + "\n" + query + "\n"
        + body_sha256 + "\n" + organization_id)
   ```
   - 所有 `/api/*`（health/metrics/webhook 除外）都要求签名；
   - 后端从**已验签的上下文**取 org，删除对 `X-Organization-Id` 的信任；
   - 读面也签名，避免“读接口裸奔”。
5. 生产环境 `defaultOrganizationID` 必须为 nil；开发态显式 `DEVMASTER_DEV_ORG`，并在启动日志里打印警告。

BFF 仍然是“服务端到服务端”的信任边界：浏览器不持有 access token，org 由服务端会话决定。这样既保留现有架构，又把租户放回签名覆盖范围。

### 4.4 双 issuer 过渡

不能一步把所有人切到 orchard：subject-registry 的别名键是 `(source_system, issuer, external_id)`，换 issuer 会让存量 `keycloak` 别名解析不到。

过渡方案：

| 阶段 | 行为 |
| --- | --- |
| T0 | 后端支持 issuer 列表；`Principal.Issuer` 动态；`SubjectIssuer` 用 token 的 issuer |
| T1 | 新用户/新租户走 orchard；老用户仍可用 devmaster realm 登录（本地/过渡） |
| T2 | 给 orchard 主体登记 `keycloak` 别名（新 issuer），不修改老别名；双读 |
| T3 | 老 realm 只保留只读/回滚；确认无流量后下线 |

配置示意：

```yaml
auth:
  enabled: true
  issuers:
    - issuer: https://idp.example.com/realms/orchard
      audience: devmaster-api
      organizations: true
    - issuer: http://127.0.0.1:18281/realms/devmaster
      audience: devmaster-service
      legacy: true
```

- Web 在 SaaS 环境只配 orchard；本地开发可继续用 devmaster。
- 后端同时接受两个 issuer，但**每个 issuer 只认自己的 audience**；不能用 orchard 的 token 配 devmaster 的 audience。
- 迁移脚本只做“登记新别名 + 对账”，不批量改写 subject-registry。

### 4.5 机器身份

- `devmaster-api` client：`client_credentials`，service account，audience `devmaster-api`。
- service account 默认不是 Organization 成员；如果机器调用需要租户上下文，用两种方式之一：
  1. 为每个租户建一个 client，挂该租户的 `organization` claim（适合少量租户）；
  2. 用平台签发的短效 token，带 `organization` claim（适合多租户）。
- 当前 Gitea webhook 用 HMAC，不用 OIDC；importer 用本地 CLI + manifest org。P4 再决定是否需要按租户签发机器凭据。
- Cloud Pivot 调 devmaster 的平台 API 用静态 Bearer，不走 OIDC；这是平台面，不是租户面。

## 5. SaaS 生命周期与平台契约

### 5.1 平台 API

独立 HTTP listener，`DEVMASTER_PLATFORM_ADDR` 为空则不挂载；非 loopback 必须配 TLS。认证为静态 Bearer（`DEVMASTER_PLATFORM_TOKEN`，常数时间比较）；未配置 token 时所有端点 503，不降级放行。

| 方法 | 路径 | 作用 |
| --- | --- | --- |
| `POST` | `/platform/v1/tenants` | 开户（幂等） |
| `POST` | `/platform/v1/tenants/{ref}/deactivate` | 停用（只读） |
| `POST` | `/platform/v1/tenants/{ref}/resume` | 恢复 |
| `POST` | `/platform/v1/tenants/{ref}/export` | 生成导包，返回 ref + digest |
| `GET` | `/platform/v1/exports/{ref}` | 一次性下载（核销） |
| `GET` | `/platform/v1/tenants/{ref}/usage` | 席位/用量事实 |

`{ref}` 用 `org_<uuid>`，与 Cloud Pivot 的 `product_organization_ref` 同形；同时返回 `code` 供跨系统对齐。

### 5.2 开户幂等

请求最小集：

```json
{
  "tenantRef": "tenant_<uuid>",
  "code": "acme",
  "displayName": "Acme",
  "plan": "standard",
  "admin": {
    "issuer": "https://idp.example.com/realms/orchard",
    "subjects": ["<keycloak-sub>"]
  },
  "keycloak": {
    "organizationId": "<kc-org-uuid>",
    "alias": "acme"
  }
}
```

- `Idempotency-Key` 或 `provision_key` = `<subscription_id>/1`；同键同 body 返回同一 `organizationRef`；同键异 body 返回 409。
- 开户事务（control DB）：
  1. 校验平台 token、请求形状、`code` 形状；
  2. 查 `platform_tenant_provisions`：命中且 hash 相同 → 返回原结果；hash 不同 → 409；
  3. 校验 Keycloak org（若由平台创建，则核对 alias/id；若由 devmaster 创建，则幂等创建）；
  4. 插入 `organizations`（ACTIVE）、`organization_members`（初始管理员，`DEV_ADMIN`）、`platform_tenant_bindings`、`platform_tenant_provisions`、审计；
  5. 返回 `organizationRef`、`code`、`status`、`created`。
- **初始管理员不能为空**：拒绝“开户成功但没人能登录”的契约。
- **不加载演示业务**：不建产品、不建 sprint、不建工作项；初始管理员登录后自己建。

### 5.3 停用 / 恢复

- 停用：`organizations.status = SUSPENDED`，写审计；幂等（已是 SUSPENDED 返回 `changed=false`）。
- 恢复：`status = ACTIVE`，写审计；幂等。
- 顺序：**先调产品，后改订阅**（cloud-pivot §6）。反过来的话订阅已显示停用而产品还在接受写入，是最糟的状态。
- 停用期间：
  - 拒绝新业务写（§3.8 清单）；
  - 允许读、登录、导出、受控对账；
  - 已在途的 ReleaseWorkflow：建议允许完成审批/发布（它是停用前已承诺的事实），但拒绝新的 `SubmitRelease`；用审计记录“停用时仍有在途发布”。这个语义需要在 P3 前确认（见 §10）。
  - **实现注意：** 统一 `RequireActive` 会把在途工作流的 activity 也拒掉。若 D4 选“允许完成”，必须给 `ApproveRelease` / `MarkReleaseTagged` / `PublishRelease` 一个显式的 in-flight 例外（按 release 创建时间早于停用时间 + workflow 已启动判定），并写审计；不能靠关闭守卫实现。
- 注销：先导出，再 `ARCHIVED`，保留期满后清理；`purge_after` 到点由受控任务删除，不做即时硬删。

### 5.4 导出

- 导出域：`organizations`（元数据）、`organization_members`、`products`、`work_items`、`work_item_events`、`work_item_links`、`comments`、`boards`、`sprints`、`sprint_scope_events`、`sprint_snapshots`、`versions`、`release_records`、`work_logs`、`work_item_commits`、`repo_sync_cursors`、`report_daily_snapshots`。
- 明确排除：平台凭据、`organization_external_refs.secret_ref` 指向的密钥、BFF/服务 secret、环境变量、`idempotency_keys`、`outbox/inbox`（运维记录，不是租户业务事实）。
- 格式：
  ```json
  {
    "version": 1,
    "exportedAt": "2026-12-09T14:00:00Z",
    "organizationRef": "org_<uuid>",
    "code": "acme",
    "counts": {"products": 3, "work_items": 120, "...": 0},
    "digest": "sha256:...",
    "data": {"...": []}
  }
  ```
  `digest` 覆盖 `data` 的规范化 JSON；`counts` 不得使用缺失/负数。
- 行数上限：每域 50,000 行；超限返回 409 `export_too_large`，转人工离线导出，不截断。
- 交付：`POST /export` 只生成记录与 `body_ref`，返回 `exportRef` + `digest`；`GET /exports/{ref}` 在事务内核销 `redeemed_at` 后返回正文，重复下载 410，过期（默认 30 分钟）410。
- 导出正文落在受控对象存储/目录：按 org 前缀隔离、静态加密、到期删除；DB 只存引用与摘要。
- 导出读取必须逐组织 `InOrgTx`，不能用一个全局连接扫全表；导出任务本身用 control + runtime 两套连接。

### 5.5 席位与用量

- 席位以 **Keycloak Organization 成员数**为准（cloud-pivot §7）；devmaster 不按本地成员表计费。
- `GET /usage` 返回：
  ```json
  {"seats": 12, "activeSeats": 10, "products": 3, "workItems": 120, "observedAt": "..."}
  ```
  `seats` 从 Keycloak Admin API 读（只读 service account，缓存 5 分钟）；`activeSeats` 可结合登录/操作活跃度，先只做成员数。
- 本地 `organization_members` 与 Keycloak 成员数定期对账；差异告警，不自动改计费。

### 5.6 审计

- `platform_tenant_audit_events` 只增不改：开户、停用、恢复、导出、凭据轮换、容量拒绝。
- 业务写已有 `work_item_events` / `work_logs` append-only；平台面动作单独审计，不混入业务事件。
- 日志字段：`organization_id`、`organization_code`、`platform_action`、`actor`、`request_hash`；不打印 secret/token。

### 5.7 Cloud Pivot 侧登记

devmaster 要成为共享档产品，Cloud Pivot 侧至少要有：

1. **ProductAdapterRelease** 声明 `isolation` 含 `SHARED_TENANT`，并声明 `tenancy.provision` / `deactivate` / `export` 指向 §5.1 的路径。
2. **shared_runtime_targets** 登记 devmaster 实例：`product_id`、`adapter_release_id`、`base_url` / `token_url`、`credential_ref`、`max_tenants`。
3. 开户幂等键用 `<subscription_id>/1`；对端 4xx 不自动重试，5xx/超时才重试；重试必须带同一键。
4. 席位从 Keycloak Organization 成员数计；Cloud Pivot 负责计费，devmaster 只提供 `usage`。
5. 若 devmaster 要进 `orchard-suite`，还需补 suite profile 的六仓对齐；否则按通用 shared-tenant 接入即可（见 D3）。

验收以 Cloud Pivot 的 `shared-tenant` 联验为准：开户 → 登录 → 写业务 → 停用 → 只读 → 恢复 → 导出，两个租户交叉。

### 5.8 运营面

- 运营命令/后台：列出租户、状态、席位、最近一次平台动作；强制停用/恢复；触发导出；查看绑定与审计。先做最小 CLI，不急着做 UI。
- Runbook：开户卡在 `WAITING_EXTERNAL`、Keycloak org 与本地 `code` 漂移、relay 延迟、导出过大、停用未生效。
- SLA/合同：共享实例、实例级备份、故障影响面包含同实例其他租户；单租户交付走导出（cloud-pivot §8 的同一口径）。


## 6. Worker 与外部集成

### 6.1 Worker / 批处理 / relay

| 进程 | 现状 | 目标 |
| --- | --- | --- |
| `worker` | 活动用 `InOrgTx`；ReleaseWorkflow 带 org | 活动入口加 `RequireActive`；SUSPENDED 时新活动拒绝，在途按 §5.3 语义 |
| `consumer` | 从事件取 org，启动工作流 | 校验事件 org 与 release 记录一致；拒绝 `ARCHIVED`；写 inbox 用 org tx |
| `relay` | 全局扫描 outbox，用 `devmaster_app` | 改用 `devmaster_relay`（BYPASSRLS，仅 outbox）；监控租户维度延迟 |
| `report-snapshot` / `reconcile` / `snapshot` / `gitea-reconcile` | 已要求 `-organization-id` | 保留逐组织；新增“枚举 ACTIVE 组织”的调度器时用 control 连接，再逐组织 runtime |
| `importer` | manifest 带 org | 校验 org 存在且 ACTIVE；导入前做成员/权限校验 |

原则：**控制面枚举、运行面逐租户**。任何新增全库扫描必须先登记白名单，否则 inventory 脚本失败。

### 6.2 Gitea

现状：`Gitea.OrganizationID` 是单个配置，所有 webhook 都落到这个组织；`gitea-reconcile` 也默认它。

目标：

1. `organization_repos` 按 `repo_full_name` 映射组织与 webhook secret。
2. webhook 先按 `payload.repository.full_name` 查 binding（control 连接），再用该 binding 的 secret 验 HMAC；验过后用 binding 的 org 执行。
3. 未知 repo → 404，不落默认组织。
4. `gitea-reconcile` 改为按 binding 逐组织跑；`Gitea.Owner/Repo` 仅保留为 legacy 单租户模式。
5. webhook secret 用 `secret_ref`（文件/密钥管理），不落明文配置。

### 6.3 artifact / approver / notify / suite

| 集成 | 现状 | 目标 |
| --- | --- | --- |
| artifact | `Artifact.TenantID` / `OrganizationID` 单值 | 按 `organization_external_refs(system='artifact')` 取；缺失 fail-closed |
| approver | `Approver.TenantID` 单值 | 按 org 取 `tenant_id`；缺失 fail-closed |
| notify | `Notify.Tenant = "devmaster"`（接入方命名空间） | 保留 integrator，但 dedupe key / recipient 加 `tenant_ref` 或 org code；跨仓改 notify 契约（PLaaS 已登记该债务） |
| suite labor | `Suite.CompanyRef = "C001"` 单值 | 按 org 取 `company_ref`；缺失 fail-closed；PPM `labor_company_org` 需能按租户登记 |
| subject-registry | 全局身份目录，无租户维度 | 不改表；只把 issuer 变成动态；新别名按 issuer 登记 |

**所有外部映射的共同规则：查不到就失败，不回落默认组织。** 失败要在发布/工时写入前发生，不能“先写业务再发现没映射”。

### 6.4 发布链的租户一致性

- `ReleaseWorkflow` 输入已带 `OrganizationID`；启动前校验 release/version 都属于该 org。
- 证据存证（artifact）与审批（approver）都用同一 org 的映射；任一缺失，发布停在 `PENDING`，不产生“发布了但没证据”。
- 通知收件人：`user:<anchor>` 用动态 issuer 解析；`role:RELEASE_APPROVER` 是组织内角色，不是 realm 角色；跨租户不共享收件箱。

## 7. 分期计划

> 估算为单人粗略人日，含自测，不含跨仓联调等待。

| 阶段 | 内容 | 出口（必须可验证） | 估算 |
| --- | --- | --- | --- |
| **P0 基线** | 修文档漂移；冻结租户键与 IdP 决策；写 inventory/RLS 检查脚本骨架；列出所有全库扫描与单租户配置；登记 PLaaS 成熟度矩阵 | 每张表、每条全局扫描、每个外部 tenant 配置都有归属；未知项为零 | 1–2 |
| **P1 租户根与身份** | `organizations` / `organization_members` / `organization_external_refs` / `organization_repos`；现有 org 回填；动态 issuer + 成员校验；Web session 带 org；BFF 签名覆盖 org；org 选择/切换 | 双 issuer 登录；无成员关系拒绝；多组织必须选择；控制台读写都带 org；旧单租户回归全绿 | 8–12 |
| **P2 RLS 硬化** | 四角色/四 DSN；启动角色校验；复合外键与唯一键；`product_counters`；outbox/inbox RLS + relay 角色；状态守卫；policy 覆盖门禁 | 真实 `devmaster_app` 下双租户矩阵通过；缺 GUC 0 行；跨组织写被拒；relay 仍能投递；旧回归全绿 | 8–12 |
| **P3 生命周期** | 平台 API、幂等开户、停用/恢复、导出、席位、审计；Cloud Pivot stub 联调 | 开户幂等；停用只读；恢复；导出一次性下载 + digest；审计完整 | 8–12 |
| **P4 集成与联合验收** | Gitea 映射；artifact/approver/ppm/notify 映射；worker/批处理；双租户端到端；备份恢复演练 | 两租户从开户到发布全链路；无默认组织回落；Cloud Pivot 联验通过 | 8–12 |
| **P5 灰度上线** | 生产开关、TLS、token、监控告警、回滚演练 | 灰度租户通过；RLS 拒绝率/无上下文告警为 0；回滚不需要关 RLS | 3–5 |

**关键依赖：** P1 的成员关系是 P2 状态守卫与 P3 开户的前提；P2 的 outbox 角色切换必须与 relay 发布同轮；P3 的导出依赖 P1 的 org 元数据；P4 的跨仓改动（notify/PPM/artifact/approver）不阻塞 P1–P3，但阻塞“全链路共享上线”。

**建议的交付顺序：** 先做 P0 + P1 的“身份/租户上下文”，再做 P2 的“证明隔离”，最后做 P3/P4 的“能卖”。不要先写平台 API 再补成员关系，否则开户出来的租户没人能正确授权。

## 8. 验收矩阵

### 8.1 RLS / 角色

| 编号 | 场景 | 期望 |
| --- | --- | --- |
| RLS-1 | `devmaster_app` 不设 `app.organization_id` 查业务表 | 0 行；写 `WITH CHECK` 失败 |
| RLS-2 | 设组织 A / 组织 B | 各自只看到自己的行；交叉读 0 行 |
| RLS-3 | 角色属性 | 非 superuser、`NOBYPASSRLS`、非 owner、无 `CREATE` on public |
| RLS-4 | 策略覆盖 | 所有含 `organization_id` 的表都有 `ENABLE+FORCE` 和策略；白名单只有 outbox/inbox/product_counters（改造后清零） |
| RLS-5 | 跨组织外键 | 用 A 的 org 插入引用 B 的 product/version/sprint 的行 → FK 拒绝 |
| RLS-6 | relay | `devmaster_relay` 能 claim 所有 org 的 outbox；`devmaster_app` 不能读别 org 的 outbox |

### 8.2 身份 / 成员关系

| 编号 | 场景 | 期望 |
| --- | --- | --- |
| ID-1 | orchard token 的 org claim + 本地成员存在 | 放行；角色来自本地成员表 |
| ID-2 | claim 有 org、本地成员不存在/已停用 | `PermissionDenied`；不落默认组织 |
| ID-3 | 用户属于两个 org、未选择 | 拒绝并提示选择；不能取第一个 |
| ID-4 | 成员被移出后旧 token 未过期 | 下一次请求拒绝（逐请求查成员关系） |
| ID-5 | 两个 issuer 的同一 sub | 解析为两个身份；subject-registry 别名不串 |
| ID-6 | 无 BFF 签名 / org 不在签名内 | 401；不能靠改 header 换租户 |

### 8.3 生命周期

| 编号 | 场景 | 期望 |
| --- | --- | --- |
| LC-1 | 同 `provision_key` 同 body 重放 | 返回同一 `organizationRef`、`created=false` |
| LC-2 | 同 key 异 body | 409 |
| LC-3 | 开户后立即停用 | 写接口拒绝；读/导出仍可用；审计两条 |
| LC-4 | 重复停用/恢复 | 幂等，`changed=false` |
| LC-5 | 导出 | digest 可复算；`GET` 一次后 410；过期 410 |
| LC-6 | 平台 token 未配置 | 所有 `/platform/v1/*` 503 |

### 8.4 集成 / 运维

| 编号 | 场景 | 期望 |
| --- | --- | --- |
| INT-1 | Gitea 未知 repo webhook | 404；不落任何组织 |
| INT-2 | artifact/approver/ppm 映射缺失 | 发布/工时写入前失败；不产生半条事实 |
| INT-3 | 停用期间在途 release | 行为与 §5.3 决策一致；有审计 |
| OPS-1 | 共享库备份恢复到临时库 | 恢复后 RLS 仍生效；跨租户矩阵通过 |
| OPS-2 | 监控 | RLS `WITH CHECK` 失败、无上下文请求、平台 5xx、relay 租户延迟有告警 |
| PERF-1 | 双租户压测 | P95 不因 RLS/成员查询显著劣化；成员查询有缓存 |

### 8.5 要新增的检查脚本

```bash
# 结构：每张租户表有 org 列/RLS；每条全局扫描有白名单
python3 scripts/check_saas_tenancy_inventory.py --strict

# 真实角色矩阵：runtime/control/relay 各自连接，双租户读写断言
python3 scripts/check_tenant_rls.py

# 平台生命周期：开户幂等/停用/恢复/导出
python3 scripts/check_platform_tenant_lifecycle.py

# Cloud Pivot 联合矩阵：复用 Cloud Pivot/tu 侧的 shared-tenant 验收脚本（跨仓，不在本仓）
```

静态清单通过不等于隔离成立；**只认真实 PostgreSQL + 真实运行角色 + 双租户进程矩阵**。

## 9. 风险与不做什么

### 9.1 主要风险

| 风险 | 说明 | 缓解 |
| --- | --- | --- |
| issuer 迁移 | 换 orchard 会让存量 subject-registry 别名解析不到 | 双 issuer + 新别名登记 + 对账；不改老别名 |
| 共享 realm 漂移 | `:8184` 的 devmaster realm 已与仓库 JSON 漂移（无 org_ids、orgs 关闭） | 不要把共享实例当生产；P0 冻结 realm 声明归属，纳入 local-idp |
| relay 切换 | outbox 开 RLS 后 relay 若仍用 runtime 角色会停 | 先建 `devmaster_relay` 并灰度，再开 RLS；同轮发布 |
| BFF 签名升级 | 控制台所有请求都要改，漏一个就 401 | 先双写兼容（旧签名只读），再切强制；e2e 覆盖全部路由 |
| 复合外键迁移 | 大表加约束可能锁表 | `NOT VALID` + `VALIDATE`；先单租户数据验证 |
| 外部集成默认值 | 漏映射时回落到默认 org 会串数据 | 代码层禁止默认；启动/请求时 fail-closed |
| 共享实例爆炸半径 | 一个库/一个进程服务所有租户；实例级备份无法只恢复一个租户 | 合同写明；单租户交付走导出；容量/噪声邻居监控 |
| 席位漂移 | Keycloak 成员与本地成员表不一致 | 定期对账 + 告警；计费只认 Keycloak |
| 导出体积/PII | 单租户数据可能很大；含人员标识 | 行数上限 + 人工离线；导出权限单独审计 |

### 9.2 不做

- **schema-per-tenant / database-per-tenant**：共享档的目标形态就是单库多租户；独立库是另一档，不在本文打开。
- **Citus / 分片**：当前量级不需要，先把隔离证明做对。
- **给运行角色（`devmaster_app`）`BYPASSRLS`：不做。** 唯一例外是独立的 `devmaster_relay`，且只授 outbox。
- **信任 `X-Organization-Id`**：租户必须来自验签令牌或已签名的 BFF 上下文。
- **每租户一个 Keycloak realm**：用 Organizations；realm 数量爆炸会拖垮运维。
- **把租户 id 存进 subject-registry**：人身份跨租户全局，成员关系留在本仓/Keycloak。
- **跨租户报表/并表**：共享档不承诺；需要时另立设计。
- **硬删租户**：先导出、再 ARCHIVED、保留期满清理；删除必须有审计与双人复核。

## 10. 待决策

| # | 决策 | 建议 | 影响 |
| --- | --- | --- | --- |
| D1 | SaaS 人身份用 orchard Organizations，还是在 devmaster realm 开 Organizations | **orchard** | 与 Cloud Pivot/tu 同平面；否则要维护第二套租户权威 |
| D2 | Keycloak Organization 由谁创建 | **Cloud Pivot 创建，devmaster 校验** | 平台持有 IdP 管理凭据；产品不长期持管理员密码 |
| D3 | devmaster 作为 Cloud Pivot 的通用 shared-tenant 产品，还是 orchard-suite 成员 | 先按**通用 shared-tenant** 接入 | 不阻塞；若进 suite，再补 suite profile 契约 |
| D4 | 停用期间在途 ReleaseWorkflow | **允许完成，拒绝新提交** | 需要产品/财务确认“停用前已承诺的发布”是否算数 |
| D5 | 导出范围与保留期 | 业务事实全量、运维/密钥排除；下载 30 分钟 | 影响合同与支持流程 |
| D6 | 角色命名：保留 `devmaster_app` 还是新建 `devmaster_runtime` | 保留 `devmaster_app` 作为 runtime，减少改动 | 新角色只加 control/relay |
| D7 | Gitea 按租户建 repo，还是共享 repo + 分支映射 | 按租户 repo + `organization_repos` | 影响 webhook/权限模型 |
| D8 | 席位是否只按 Keycloak 成员数 | 是；本地成员表不参与计费 | 与 Cloud Pivot 计费口径对齐 |

## 11. 附录：实测命令与文件

### 11.1 RLS / 角色

```bash
# 表级 RLS 状态
psql -d devmaster_dev -c "
  select relname, relrowsecurity, relforcerowsecurity
    from pg_class c join pg_namespace n on n.oid = c.relnamespace
   where n.nspname='public' and c.relkind='r' order by 1;"

# 角色属性
psql -d devmaster_dev -c "
  select rolname, rolsuper, rolbypassrls from pg_roles
   where rolname like 'devmaster%';"

# 运行角色实测（无 GUC / 组织 A / 不存在组织）
psql -U devmaster_app -d devmaster_dev -c "select count(*) from products;"
psql -U devmaster_app -d devmaster_dev -c \
  "select set_config('app.organization_id','00000000-0000-0000-0000-000000000001',true);
   select count(*) from products;"
```

> 本机默认连接用户是 superuser，**superuser 永远绕过 RLS**。上面的断言必须用 `devmaster_app` 这类 `NOBYPASSRLS` 角色执行；不要用 `psql -d devmaster_dev` 的默认用户证明隔离。

### 11.2 Keycloak

```bash
# 共享实例 realm 列表与 Organizations 开关
curl -s -H "Authorization: Bearer $TOKEN" \
  http://localhost:8184/admin/realms |
  jq -r '.[] | [.realm, .organizationsEnabled] | @tsv'

# orchard 组织
curl -s -H "Authorization: Bearer $TOKEN" \
  "http://localhost:8184/admin/realms/orchard/organizations?max=100" | jq -r '.[].alias'

# 组织限定 token 的 claim 形状
cd ~/apps/local-idp
./local-idp token --realm orchard --client saleshub-bff --user saleshub-tester \
  --scope 'openid organization:saleshub-dev'
```

### 11.3 关键文件

| 事实 | 位置 |
| --- | --- |
| RLS 事务边界 | `backend/internal/platform/database/database.go` |
| OIDC 验签与组织解析 | `backend/internal/platform/auth/auth.go` |
| HTTP 租户 header | `backend/internal/transport/http/server.go` |
| 控制台会话 | `web/lib/session.ts` |
| BFF 签名 | `web/lib/bff.ts` |
| Keycloak realm 声明 | `deploy/keycloak/realm-devmaster.json` |
| 本地 Keycloak 启动 | `scripts/keycloak-dev.sh` |
| 运行时授权 | `scripts/grant-runtime.sql` |
| 角色与库创建 | `scripts/bootstrap-db.sh` |
| 单租户外部配置 | `backend/configs/local.yaml`（artifact/approver/gitea/suite/notify） |

---

**评审问题（请优先回答 §10 的 D1–D4）**：IdP 归属、Keycloak Organization 创建方、产品接入档位、停用期在途发布语义。这四项决定之后，P1 才能冻结接口与迁移顺序。
