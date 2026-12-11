# 12 SaaS 上线与回滚手册

- 日期：2026-12-09
- 适用：`docs/11` 的 P5 灰度/生产启用
- 原则：**回滚不关 RLS、不回退数据面 schema；只回退进程与开关。**

## 1. 上线前必须就绪

| 项 | 要求 |
| --- | --- |
| 数据库 | PostgreSQL 18；`devmaster_owner` / `devmaster_app` / `devmaster_control` / `devmaster_relay` 四个角色 |
| 迁移 | `backend/migrations` 最新版本 = 库内 `atlas_schema_revisions` 版本 |
| RLS | `make tenancy-inventory` + `--fail-on-known` 通过 |
| IdP | orchard realm 可 discovery；`devmaster-web` client 已配 `organization` scope 与 audience `devmaster-api` |
| 平台面 | `DEVMASTER_PLATFORM_ADDR`、`DEVMASTER_PLATFORM_TOKEN`；非 loopback 必须 TLS |
| 控制台 | BFF secret ≥32；session secret ≥32；OIDC issuer/client/redirect 正确 |
| 外部映射 | 开户时带 `companyRef` / `approverTenantId` / `artifactOrgId`；缺失时对应链 fail-closed |
| 商会绑定 | 可选：开户时带 `chamberOrganizationRef` + `chamberMemberRef`（**全有全无**，缺一条直接 400）。只做粒度校验、不解析内部 uuid |
| 商会诊断 | 可选：`DEVMASTER_CHAMBER_*` 全套（含 `deployment:read` 机器凭据）。只读诊断，**不拦写**；未配置时端点 503；缺项则启动失败。见 [docs/18](18-商会维度.md) §5.2 |
| 证据 | `make check`、`make web-check`、`make saas-acceptance`、`make saas-preflight` |

## 2. 环境变量

```text
# 数据库（生产必须显式四套，不能回退单 DSN）
DEVMASTER_RUNTIME_DATABASE_URL=postgres://devmaster_app:...@db/devmaster?sslmode=require
DEVMASTER_CONTROL_DATABASE_URL=postgres://devmaster_control:...@db/devmaster?sslmode=require
DEVMASTER_RELAY_DATABASE_URL=postgres://devmaster_relay:...@db/devmaster?sslmode=require
DEVMASTER_MIGRATION_DATABASE_URL=postgres://devmaster_owner:...@db/devmaster?sslmode=require

# 身份
DEVMASTER_AUTH_ISSUERS  # 用 YAML auth.issuers 配 orchard；不要再用 devmaster realm 作为 SaaS 权威
DEVMASTER_AUTH_ENABLED=true

# 平台面
DEVMASTER_PLATFORM_ADDR=0.0.0.0:8292
DEVMASTER_PLATFORM_TOKEN=...
DEVMASTER_PLATFORM_TLS_CERT_FILE=/etc/devmaster/platform.crt
DEVMASTER_PLATFORM_TLS_KEY_FILE=/etc/devmaster/platform.key
DEVMASTER_PLATFORM_EXPORT_DIR=/var/lib/devmaster/exports

# 控制台
DEVMASTER_BFF_SECRET=...
DEVMASTER_SESSION_SECRET=...
DEVMASTER_OIDC_ISSUER=https://idp.example.com/realms/orchard
DEVMASTER_OIDC_CLIENT_ID=devmaster-web
DEVMASTER_OIDC_SCOPES=openid profile email organization
DEVMASTER_OIDC_REDIRECT_URI=https://devmaster.example.com/api/auth/callback
```

`DEVMASTER_ENV=production` 会拒绝：`auth.enabled=false`、`artifact.enabled=false`、缺 runtime/control/relay URL、缺至少一个 `organizations=true` 的 issuer、platform addr/token 缺失、BFF secret 不足 32、TLS 证书/私钥只配一半。

## 3. Keycloak（orchard）落地步骤

1. 在 orchard 建 confidential client `devmaster-web`：声明见 `deploy/keycloak/orchard-devmaster-client.json`（已同步到 local-idp `realms/orchard/clients/devmaster-web.json`）；Authorization Code + PKCE S256；redirect 指向控制台回调。
2. 把 `organization` 加入 default/optional client scopes；给 client 挂 audience mapper，使 access token 的 `aud` 含 `devmaster-api`。
3. 为每个租户建 Keycloak Organization（alias = `organizations.code`），加入初始管理员。
4. Cloud Pivot 开户时把 `keycloak.organizationId` / `alias`、`admin.subjects` 传给 devmaster；devmaster 只登记本地成员与映射。
5. 首登验证：token 有 `organization: {alias: {id}}`；无本地成员应被拒绝；多组织必须选一个。

## 3.1 Cloud Pivot 登记

产品适配清单在 `deploy/cloud-pivot/devmaster-shared-tenant.json`：`isolation=SHARED_TENANT`、平台端点、tenant_key、SSO、开户请求字段、席位与隔离证据。Cloud Pivot 侧的 `ProductAdapterRelease` 与 `shared_runtime_target` 以它为输入登记。

Adapter release 模板见 `deploy/cloud-pivot/devmaster-shared-adapter-release.example.json`；登记前把 release id、productId、applicationSpecId、sourceCommit、artifactDigest、contractDigest 换成真实值。本地端点只接受 loopback + 显式端口，生产必须 https。

## 4. 启用顺序

```text
1) 停旧进程 → 应用迁移（atlas migrate apply + grant-runtime.sql）
2) 建/校验四角色；确认 runtime 无 CREATE/owner/BYPASSRLS
3) make saas-preflight（迁移/RLS/角色/issuer/platform health）
4) 起 server（runtime+control，platform listener）
5) 起 worker（runtime+control）与 relay（relay DSN）
6) 起 web（orchard OIDC / BFF 新签名）
7) 用 platform API 开一个灰度租户；跑 make saas-acceptance
8) 灰度租户登录 → 建产品/工作项 → 停用 → 只读 → 恢复 → 导出
```

顺序不能反：**先迁移与角色，再起进程**；先起旧进程会因 outbox/inbox RLS 缺少 relay 角色而失败。

## 5. 回滚

| 场景 | 动作 |
| --- | --- |
| 新版本进程异常 | 回退到上一个镜像/二进制；**不要**关 RLS、不要回退 schema |
| 平台面异常 | `DEVMASTER_PLATFORM_ADDR` 置空或摘掉 listener；已开户租户不清洗 |
| 控制台登录异常 | 回退 web 与 BFF；保留旧 session cookie 兼容期只对开发态 |
| relay 角色异常 | 先恢复 `devmaster_relay` 的 `SELECT/UPDATE outbox` 与 BYPASSRLS，再排进程 |
| 单个租户故障 | 用 platform `deactivate` 置只读；不要删库、不要删租户 |
| 数据损坏 | 实例级 PITR 恢复；单租户交付走导出，不承诺单租户 PITR |

**禁止**：`ALTER TABLE ... DISABLE ROW LEVEL SECURITY` 作为回滚手段；用 superuser 长期跑运行进程；把 `DEVMASTER_DATABASE_URL` 指向 owner 当作“临时修复”。

## 5.1 运营只读命令

```bash
cd backend
go run ./cmd/tenant-admin list -config configs/local.yaml
go run ./cmd/tenant-admin show -config configs/local.yaml -code devmaster-local
go run ./cmd/tenant-admin usage -config configs/local.yaml -ref org_<uuid>
go run ./cmd/tenant-admin suspend -ref org_<uuid> \
  -platform-url http://127.0.0.1:8292 -platform-token "$DEVMASTER_PLATFORM_TOKEN"
go run ./cmd/tenant-admin resume -ref org_<uuid> \
  -platform-url http://127.0.0.1:8292 -platform-token "$DEVMASTER_PLATFORM_TOKEN"
```

`list/show/usage` 只读 control DSN；`suspend/resume` 走平台 API，审计归平台面，CLI 不直接改库。

## 6. 监控与告警

| 信号 | 阈值（初始） |
| --- | --- |
| RLS `WITH CHECK` 拒绝 | 任意持续出现即查（正常路径应为 0） |
| 停用租户写拒绝（HTTP） | `devmaster_tenant_write_denied_total` 持续增长说明有客户端未处理 403 |
| 无租户上下文请求 | 任意出现即告警（`organization is required` / `missing X-BFF-Organization`） |
| platform API 5xx | >0 持续 5 分钟 |
| relay 延迟 | pending > 100 或最老事件 > 5 分钟 |
| 停用生效时延 | 平台审计 SUSPEND → 业务首个 403 的时间 > 30 秒 |
| 导出失败 | 任意 5xx 或 digest 不匹配 |
| 席位漂移 | 本地成员数 vs Keycloak Org 成员数差异 > 0 |

## 7. 备份与恢复演练

- 共享库做实例级全量 + PITR；恢复后必须重跑 `make tenancy-inventory` 与双租户 RLS 探针。
- 单租户导出：`POST /platform/v1/tenants/{ref}/export` → 一次性下载；30 分钟过期，二次 410。
- 演练记录：恢复目标时间、RTO、恢复后 RLS 矩阵结果、导出 digest 复算结果。

## 8. 已知剩余项（上线前确认）

- Cloud Pivot 侧 adapter release / shared_runtime_target 登记与联合联验。
- 批处理的全 ACTIVE 组织调度：`report-snapshot` / `snapshot` / `reconcile` 已支持 `-all-active`；`gitea-reconcile` 也支持 `-all-active`（按 `organization_repos` 逐租户）。
- artifact/approver/PPM/notify 对端是否已按 `organization_external_refs` 的引用读取。
- 生产 TLS、证书轮换、平台 token 轮换。
- `docs/11` §10 的 D5 导出保留期、D4 在途发布语义需产品/财务最终确认。
