# 13 SaaS 实施证据与交接

- 日期：2026-12-10
- 对应方案：[11 SaaS 共享租户与 RLS 改造方案](11-SaaS共享租户与RLS改造方案.md)
- 上线手册：[12 SaaS 上线与回滚手册](12-SaaS上线与回滚手册.md)

## 1. 提交序列

| 阶段 | devmaster commit | 内容 |
| --- | --- | --- |
| 方案 | `dc351d3` | 共享租户与 RLS 方案 V1 |
| P0 | `aae334c` | 修正文档漂移；RLS 结构清单 |
| P1 | `95c02d0` | 租户根/成员/双 issuer/Web 组织上下文 |
| P2 | `c432dbf` | RLS 硬化、四角色/四 DSN、outbox/inbox 收口 |
| P2 | `7c999b5` | 停用租户写只读 |
| P3 | `adf0938` | 开户/停用/恢复平台 API |
| P3 | `6699f40` | 导出/一次性下载/席位 |
| P4 | `dcc9b59` | Gitea webhook 按 repo 解析租户 |
| P4 | `8119b9f` | PPM company_ref 按租户 |
| P4 | `86a5ceb` | approver tenant_id 按租户 |
| P4 | `003dc26` | artifact owner org 按租户 |
| P4 | `f04889e` | notify intent tenant_ref |
| P4 | `08fcd00` | 双租户平台+RLS 验收脚本 |
| P5 | `b48321a` | 上线预检脚本 |
| P5 | `fd17df2` | 上线/回滚手册；批处理显式租户 |
| P4 | `26eb05d` / `ac26384` / `f027a4e` | report-snapshot / snapshot / reconcile / gitea-reconcile `-all-active` |
| P5 | `d0e3206` | orchard devmaster-web client 声明 |
| P5 | `410b934` | 真实 orchard token 租户解析测试 |
| P5 | `4c3cde7` | 生产配置门禁 |
| P5 | `248deec` / `a0dc703` | 运营 CLI list/show/usage/suspend/resume |
| P5 | `652666d` | 停用租户写拒绝指标 |
| P4 | `9be92aa` / `60575f8` | Cloud Pivot 登记清单 / adapter release 模板 |
| 测试 | `8e75eef` / `2e72618` | outbox/inbox RLS 行为矩阵；导出 digest 可复算 |

跨仓：
- local-idp `49b62e4`：`realms/orchard/clients/devmaster-web.json`
- cloud-pivot `925d032`：接受 devmaster 共享档 adapter release 的契约测试

## 2. 可复跑证据

```bash
make check
make web-check
python3 scripts/check_saas_tenancy_inventory.py --database-url devmaster_dev --fail-on-known
make saas-preflight DEVMASTER_DATABASE_URL=...
make saas-acceptance   # 需 platform/owner/runtime 环境变量
```

结果（2026-12-09/10 本机）：

- 迁移版本 `0014`；`tables=28 with_org=27 rls=20 forced=20`。
- runtime 角色：非 superuser、NOBYPASSRLS、非 owner、无 public CREATE。
- 真实 orchard token：`aud=devmaster-api`、`azp=devmaster-web`、`organization={saleshub-dev:{id}}`；`TestOrchardTokenResolvesTenant` 通过。
- 双租户验收：开户幂等 → A=1/B=1/无 GUC=0 → 跨租户写被 RLS 拒 → 停用幂等 → 导出 200/二次 410 → 恢复。
- 导出 digest 对 `data` 原始字节重算一致。
- outbox/inbox：app 无 GUC 0 行；relay 可跨租户读 outbox；app UPDATE outbox 42501；relay 读 inbox 42501。
- server 以 runtime+control 双 DSN 启动；relay 以 relay 角色启动；平台 listener 健康检查通过。

### 2.1 Cloud Pivot 客户端真实联验（cloud-pivot `43c2c85` / `ea41b33`）

用 Cloud Pivot 仓 `internal/sharedtenant.Client` 直连 devmaster 平台面（自签 TLS）跑通：

```text
provision（真实 Cloud Pivot 客户端）→ 重放 Replayed=true 同 org
→ suspend /suspend → resume /resume
→ export 返回 counts + generatedAt + digest/bytes
```

测试代码在 cloud-pivot `internal/sharedtenant/devmaster_live_test.go`，需 `DEVMASTER_PLATFORM_URL/TOKEN`，默认跳过。

平台真实开户落库路径也已联验（cloud-pivot `ea41b33`）：从已登记的 devmaster target/profile/plan/price 造订阅/订单/发票，走 `Store.EnsureSharedTenantComponent` 调 devmaster，`shared_tenant_bindings` 落为 `READY`、`product_organization_ref` 非空。

为兼容 Cloud Pivot 最小契约，devmaster 平台面补了：
- 请求无 `code` 时从 `tenantRef` 派生（`tenant_<uuid>` → `tenant-<uuid>`）；
- `/platform/v1/tenants/{ref}/suspend` 作为 deactivate 别名；
- `credentialRef` 只在首次开户响应出现，重放不带（Cloud Pivot 据此判定 Replayed）；
- export 响应补 `generatedAt` / `bytes`。

### 2.2 Cloud Pivot 登记结果（本地 `cloud_pivot_dev_joint`）

在 Cloud Pivot 仓实际执行了登记链：

```text
product-registration: devmaster → d0000000-0000-4000-8000-000000000001
product-app-spec:     devmaster → a0000000-0000-4000-8000-0000000000d1
catalog:              pool c...001 / plan c...002 / SHARED_TENANT profile c...003
shared-adapter-release: e0000000-0000-4000-8000-000000000001
shared-runtime target:  64bbe14a-45e2-486f-a6e0-ba306ecb80b5
                        base_url=https://127.0.0.1:8293 max_tenants=10
```

`product_adapter_releases` 的 contract=`chamber-shared-tenant/v1`、isolation 含 `SHARED_TENANT`；
`shared_runtime_targets` 已按 `verifySharedAdapter` 的目录/档位/产品码三方校验通过。

## 3. 尚未完成的动作（需要外部环境/决策）

| 项 | 需要谁 | 说明 |
| --- | --- | --- |
| Cloud Pivot 真实登记 | 平台运营 | 用真实 productId/applicationSpecId/release id/commit/digest 登记 adapter release 与 shared_runtime_target |
| 双租户联合联验 | 平台 + devmaster | Cloud Pivot 开户 → 登录 → 写业务 → 停用 → 恢复 → 导出 |
| 生产 TLS | 运维 | platform listener、web、DB 全部 TLS；轮换证书 |
| 关闭 direct grant | IdP 管理员 | orchard `devmaster-web` 生产关闭 `directAccessGrantsEnabled` |
| 监控接线 | 运维 | `devmaster_tenant_write_denied_total`、RLS 错误日志、relay 延迟、platform 5xx |
| 备份恢复演练 | 运维 | 实例级 PITR + 恢复后 RLS 矩阵 |
| HOSP-6 漂移 | 产品/研发 | `reconcile -all-active` 检出当前态 IN_PROGRESS、事件折叠 TODO；需业务确认后修数据 |

## 4. 明确未做/边界

- 不做 schema-per-tenant、独立库/实例、Citus、跨租户报表。
- 不承诺共享库单租户 PITR；单租户交付走导出。
- 运行角色永不放 `BYPASSRLS`；唯一例外是 `devmaster_relay`，且只授 outbox。
- 回滚不关闭 RLS、不回退 schema。
