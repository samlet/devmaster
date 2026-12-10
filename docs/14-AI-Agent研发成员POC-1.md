# 14 AI Agent 作为研发成员的 POC-1：迁移、API 与验收

- 日期：2026-12-10
- 状态：POC-1 已实施（`0014_agent_actors.sql`，2026-12-10）
- 目标：让 agent 以**独立服务身份**领取工作项、提交进度，但不能审批、不能发布、不能越权分配。

## 0. 已落地清单

- 迁移：`0014_agent_actors.sql` + `0015_agent_assignee_type.sql`，已应用到 `devmaster_dev` / `devmaster_test`。
- 身份：`organization_members.principal_type`；`auth.Principal.Type`；`AGENT_DEV` 角色。
- 分配：`AssignWorkItemRequest.assignee_issuer`，gRPC 层用租户成员校验。
- 领取：`ClaimWorkItem` / `RenewClaim` / `ReleaseClaim`，`work_item_claims` 租约表（RLS）。
- 流转：agent 只能到 `IN_PROGRESS` / `IN_REVIEW`。
- 审计：事件 / 评论 / 工时落 `actor_type` / `author_type` 与 issuer；claim/release 写事件。
- `work_items.assignee_type` 落 `HUMAN|AGENT`，详情页显示 `[agent]` 徽标。
- 测试：`TestAgentClaim`（claim/renew/expiry/transition 边界）；`make check`、`make web-check`、`tenancy-inventory` 通过。
- 真实 agent 身份：orchard `devmaster-agent`（client_credentials + service account 加入 `saleshub-dev` Organization）已换到带 `organization` claim 的 token；`TestOrchardAgentTokenResolvesAgent` 验证 `Principal.Type=AGENT` 与 `AGENT_DEV`。
- 客户端声明：`deploy/keycloak/orchard-devmaster-agent-client.json`。
- 新租户/轮换：`scripts/agent_service_account.py`（admin 凭据从环境注入；创建 client、service account、加入 Organization、打印一次 secret）。

### 0.1 真实 gRPC 联验结果（2026-12-10）

用真实 orchard token 起 auth-enabled server，实际跑通：

```text
human token  CreateProduct / CreateWorkItem / AssignWorkItem(assignee_issuer)
human token  Transition -> TODO
agent token  ClaimWorkItem (lease_token 返回)
agent token  Transition -> IN_PROGRESS -> IN_REVIEW
agent token  Transition -> DONE 被拒（agent 只能到 IN_REVIEW）
agent token  AddComment
agent token  LogWork
```

审计核对：

- 事件 `claimed` / `transitioned` / `comment.added` 的 `actor_type=AGENT`、issuer 正确；
- `comments.author_type=AGENT`；
- `work_logs.author_type=AGENT`。

BFF/Web 的编辑表单已增加 `assignee_issuer`，HTTP PATCH 会校验本租户成员与 `AGENT_DEV`。

## 1. 结论与范围

devmaster 已有工作项、状态机、评论、工时、事件日志、租户 RLS 和 OIDC 认证，
agent 作为执行者不需要新造一套任务系统。POC-1 只补三件事：

1. **身份类型**：`organization_members.principal_type = HUMAN | AGENT`，agent 使用独立服务账号。
2. **受限角色**：新增 `AGENT_DEV`，权限小于 `DEV_MEMBER`。
3. **任务领取**：给 agent 一个带租约的 claim，避免多个 agent 重复执行。

### 非目标

- 不让 agent 持有 `RELEASE_APPROVER`、`DEV_ADMIN`、`DEV_LEAD`。
- 不让 agent 审批自己提交的版本，也不让 agent 直接发布。
- 不把 tenant id 写进 subject-registry；agent 身份仍是 `(issuer, sub)`。
- 不在 POC-1 做 agent 专属计费口径；工时先按 `MANUAL` 记录并标 `author_type=AGENT`。

## 2. 角色模型

| 角色 | 能做什么 | 不能做什么 |
| --- | --- | --- |
| `AGENT_DEV` | 读本租户工作项/评论/事件；claim 分配给自己的任务；评论；记工时；流转到 `IN_PROGRESS` / `IN_REVIEW` | 分配他人；`DONE`/`CLOSED`/`VERIFIED`；提交发布；审批；建产品/冲刺 |
| `DEV_MEMBER` | 现有研发写权限 | 审批（除非另有 `RELEASE_APPROVER`） |
| `DEV_LEAD` | 冲刺、发布提交 | 审批（四眼仍由 approver 做） |
| `RELEASE_APPROVER` | 发布审批 | 仍不能审批自己提交的版本 |

硬约束：

- `principal_type='AGENT'` 时 `roles` 只能是 `AGENT_DEV`。
- `principal_type='HUMAN'` 时不能持有 `AGENT_DEV`。
- agent 不能通过 API 把自己升级成人类角色。

## 2.1 新租户 service account

```bash
export KEYCLOAK_ADMIN_USER=...
export KEYCLOAK_ADMIN_PASSWORD=...
python3 scripts/agent_service_account.py \
  --client-id devmaster-agent-<tenant> \
  --org-alias <keycloak-org-alias>
```

已存在 client 轮换 secret：

```bash
python3 scripts/agent_service_account.py \
  --client-id devmaster-agent-<tenant> --org-alias <alias> --rotate
```

脚本会创建 client_credentials client、补 `organization` optional scope 与
`devmaster-api` audience mapper、把 service account 加入 Organization，并打印一次 secret。
secret 只应写入密钥管理，不要提交或写进命令历史。

## 3. 迁移 `0014_agent_actors.sql`

```sql
-- 1) 成员类型与 agent 角色
ALTER TABLE organization_members
    ADD COLUMN principal_type text NOT NULL DEFAULT 'HUMAN'
    CHECK (principal_type IN ('HUMAN', 'AGENT'));

ALTER TABLE organization_members
    DROP CONSTRAINT organization_members_roles_check;

ALTER TABLE organization_members
    ADD CONSTRAINT organization_members_roles_check CHECK (
        roles <@ ARRAY[
            'DEV_ADMIN', 'DEV_LEAD', 'DEV_MEMBER', 'DEV_VIEWER',
            'RELEASE_APPROVER', 'AGENT_DEV'
        ]::text[]
    );

ALTER TABLE organization_members
    ADD CONSTRAINT organization_members_agent_role_check CHECK (
        (principal_type = 'AGENT' AND roles <@ ARRAY['AGENT_DEV']::text[])
        OR
        (principal_type = 'HUMAN' AND NOT ('AGENT_DEV' = ANY (roles)))
    );

-- 2) 工作项 assignee 需要 issuer：同一个 sub 在不同 issuer 下不是同一个人
ALTER TABLE work_items
    ADD COLUMN assignee_issuer text;

ALTER TABLE work_items
    ADD CONSTRAINT work_items_assignee_issuer_check
    CHECK (assignee_issuer IS NULL OR assignee_id IS NOT NULL);

CREATE INDEX work_items_org_assignee_idx
    ON work_items (organization_id, assignee_issuer, assignee_id);

-- 3) 审计里能区分人/agent；历史行默认 HUMAN
ALTER TABLE work_item_events
    ADD COLUMN actor_type text NOT NULL DEFAULT 'HUMAN'
        CHECK (actor_type IN ('HUMAN', 'AGENT', 'SYSTEM')),
    ADD COLUMN actor_issuer text;

ALTER TABLE comments
    ADD COLUMN author_type text NOT NULL DEFAULT 'HUMAN'
        CHECK (author_type IN ('HUMAN', 'AGENT', 'SYSTEM')),
    ADD COLUMN author_issuer text;

ALTER TABLE work_logs
    ADD COLUMN author_type text NOT NULL DEFAULT 'HUMAN'
        CHECK (author_type IN ('HUMAN', 'AGENT', 'SYSTEM')),
    ADD COLUMN author_issuer text;

-- 4) claim 租约：一件工作项同时只能有一个有效 claim
CREATE TABLE work_item_claims (
    organization_id uuid NOT NULL,
    work_item_id    uuid NOT NULL,
    agent_issuer    text NOT NULL,
    agent_subject   text NOT NULL,
    lease_token     uuid NOT NULL DEFAULT gen_random_uuid(),
    expires_at      timestamptz NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (organization_id, work_item_id),
    CONSTRAINT work_item_claims_item_fk
        FOREIGN KEY (organization_id, work_item_id)
        REFERENCES work_items (organization_id, id) ON DELETE RESTRICT,
    CONSTRAINT work_item_claims_expiry_check
        CHECK (expires_at > created_at)
);

CREATE INDEX work_item_claims_expiry_idx
    ON work_item_claims (expires_at);

ALTER TABLE work_item_claims ENABLE ROW LEVEL SECURITY;
ALTER TABLE work_item_claims FORCE ROW LEVEL SECURITY;

CREATE POLICY work_item_claims_org ON work_item_claims
    USING (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid)
    WITH CHECK (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid);

-- 5) claim 事件进入 append-only 事件流
ALTER TABLE work_item_events
    DROP CONSTRAINT work_item_events_type_check;

ALTER TABLE work_item_events
    ADD CONSTRAINT work_item_events_type_check CHECK (event_type IN (
        'created', 'transitioned', 'assigned', 'updated', 'linked', 'unlinked',
        'comment.added', 'moved', 'claimed', 'claim.released', 'claim.expired'
    ));
```

> 实际迁移里保留了既有 `moved` 类型；新增 claim 事件后，事件流可按
> `claimed` / `claim.released` 过滤。

配套：

- `backend/migrations/atlas.sum` 更新。
- `scripts/grant-runtime.sql` 给 `devmaster_app` 授 `work_item_claims` 的
  `SELECT/INSERT/UPDATE/DELETE`；`devmaster_control` 不授。
- `scripts/seed-local-agent.sql` 只用于本地：登记一个 `principal_type='AGENT'` 成员，
  角色 `{AGENT_DEV}`，不提交真实 secret。

## 4. 身份与认证

### 4.1 服务账号

- 在 orchard 建 confidential client `devmaster-agent`，使用 client credentials。
- 把 service account user 加入对应 Keycloak Organization，使 access token 带
  `organization` claim；若 Keycloak 版本不支持 service account 加 Organization，
  POC 用专用 agent user + client credentials，仍按 `(issuer, sub)` 登记。
- token 的 `aud` 必须含 `devmaster-api`，与现有 verifier 一致。

### 4.2 Principal

`backend/internal/platform/auth/auth.go`：

```go
type Principal struct {
    Subject        string
    Issuer         string
    Type           string // HUMAN | AGENT
    OrganizationID uuid.UUID
    ...
}
```

`tenant.Member` 增加 `PrincipalType string`；`ResolveMember` 查询
`organization_members.principal_type`，返回给 auth。认证时：

- `principal.Type = member.PrincipalType`；
- agent 的 `Roles` 只能是 `AGENT_DEV`；
- 现有 `HasRole` 不变。

### 4.3 方法矩阵

新增 `AGENT_DEV` 到这些方法：

| 方法 | 规则 |
| --- | --- |
| `GetWorkItem` / `ListWorkItems` / `SearchWorkItems` | 只读，所有登录成员 |
| `ListComments` / `ListWorkItemEvents` | 只读 |
| `AddComment` | `Roles: ["DEV_MEMBER","AGENT_DEV"]` |
| `LogWork` | `Roles: ["DEV_MEMBER","AGENT_DEV"]` |
| `TransitionWorkItem` | `Roles: ["DEV_MEMBER","AGENT_DEV"]`，领域层再限制目标状态 |
| `ClaimWorkItem` / `RenewClaim` / `ReleaseClaim` | 新增，`Roles: ["AGENT_DEV"]` |
| `AssignWorkItem` | 不加 `AGENT_DEV`，只有人类成员可分配 |
| `SubmitRelease` / 审批类 | 不加 `AGENT_DEV` |

`TransitionWorkItem` 领域层：

- agent 只允许 `TODO/OPEN/REOPENED -> IN_PROGRESS`、`IN_PROGRESS -> IN_REVIEW`；
- agent 不能进入 `RESOLVED/VERIFIED/DONE/CLOSED`；
- 违反返回 `PermissionDenied`，错误文案说清“agent 只能提交到评审”。

## 5. API 变更

### 5.1 分配工作项

`proto/dev/v1/workitem.proto`：

```proto
message AssignWorkItemRequest {
  string id = 1;
  optional string assignee_id = 2;
  optional string assignee_issuer = 3; // 新增；agent 必填
  WriteOptions options = 4;
}

message WorkItem {
  // ...
  optional string assignee_id = 15;
  optional string assignee_issuer = 16;
  optional string assignee_type = 17; // HUMAN | AGENT
}
```

校验顺序：

1. `assignee_id` 为空 = 取消分配，允许。
2. `assignee_issuer` 为空 = 兼容旧的人类分配；只允许解析到 HUMAN 成员。
3. `assignee_issuer` 非空 = 必须解析到本租户 `ACTIVE` 成员；
   agent 必须有 `principal_type='AGENT'` 且角色含 `AGENT_DEV`；
   人类成员不能带 `AGENT_DEV`。
4. 跨租户/不存在 -> `NotFound` 或 `InvalidArgument`，不能静默写入。

### 5.2 claim

新增 RPC：

```proto
rpc ClaimWorkItem(ClaimWorkItemRequest) returns (ClaimWorkItemResponse);
rpc RenewClaim(RenewClaimRequest) returns (RenewClaimResponse);
rpc ReleaseClaim(ReleaseClaimRequest) returns (ReleaseClaimResponse);

message ClaimWorkItemRequest {
  string id = 1;
  int32 expected_version = 2;
  int32 lease_seconds = 3; // 60..3600
  WriteOptions options = 4;
}

message ClaimWorkItemResponse {
  WorkItem work_item = 1;
  string lease_token = 2;
  google.protobuf.Timestamp expires_at = 3;
}
```

语义：

- `ClaimWorkItem` 在事务里 `SELECT ... FOR UPDATE` 工作项；
- 校验 `assignee_issuer/assignee_id` 等于当前 agent；
- 有效 claim 已存在且未过期 -> `AlreadyExists`（幂等重试同一 lease 返回原 token）；
- 过期 claim 允许抢占，并写 `claim.expired` 事件；
- claim 成功写 `claimed` 事件，actor_type=AGENT；
- `RenewClaim` 只延长自己的未过期 lease；
- `ReleaseClaim` 删除 claim 并写 `claim.released`；
- claim 不自动改状态；agent 显式 `TransitionWorkItem` 到 `IN_PROGRESS`。

### 5.3 列表

`ListWorkItems` 增加可选过滤：

```proto
optional string assignee_issuer = ...;
bool only_mine = ...; // agent 常用：assignee = 当前 principal
```

BFF/Web 暂不新增 agent 专用页面；工作项详情显示 `assignee_type` 徽标（POC 可选）。

## 6. 审计与展示

- `work_item_events.actor_type` / `actor_issuer`：每次写事件时从 Principal 落库。
- `comments.author_type` / `author_issuer`：评论显示“agent”。
- `work_logs.author_type` / `author_issuer`：工时仍进现有汇总；是否计费另行决策。
- agent 的 claim/transition/comment 都出现在事件流，不能只写自己的日志。
- 运营/审计查询可按 `actor_type='AGENT'` 过滤。

## 7. 验收清单

### 7.1 身份

- [ ] service account token 通过 OIDC 验签，`aud` 含 `devmaster-api`。
- [ ] token 有 `organization` claim，且能解析到本地 `organizations`。
- [ ] `organization_members` 有 `(issuer, sub, principal_type='AGENT', roles={AGENT_DEV})`。
- [ ] 同一 token 不能访问未加入的租户。
- [ ] 把成员置 `SUSPENDED` 后，下一次请求被拒。

### 7.2 授权

- [ ] agent `ListWorkItems` 只看到本租户；无 GUC 时 0 行。
- [ ] agent 能 `ClaimWorkItem` 分配给自己的任务。
- [ ] agent 能 `AddComment`、`LogWork`。
- [ ] agent 能 `TransitionWorkItem` 到 `IN_PROGRESS`、`IN_REVIEW`。
- [ ] agent 不能 `TransitionWorkItem` 到 `DONE/CLOSED/VERIFIED`（403）。
- [ ] agent 不能 `AssignWorkItem`（403）。
- [ ] agent 不能 `SubmitRelease`、不能审批（403）。
- [ ] agent 不能 `CreateProduct`、`StartSprint`（403）。

### 7.3 分配校验

- [ ] 人类把工作项分配给 agent（带 `assignee_issuer`）成功。
- [ ] 缺少 `assignee_issuer` 分配给 agent 失败（400/404）。
- [ ] 分配给不存在/跨租户 principal 失败，且不落库。
- [ ] 旧的人类分配（无 issuer）仍然成功。
- [ ] agent 不能被写成 `HUMAN` 角色。

### 7.4 claim 并发

- [ ] 两个 agent 同时 claim 同一工作项：一个成功，另一个 `AlreadyExists`。
- [ ] 同一 agent 用同一幂等键重试：返回同一 lease，不重复写事件。
- [ ] lease 过期后可被另一个 agent 抢占，写 `claim.expired`。
- [ ] `ReleaseClaim` 后另一个 agent 可以 claim。
- [ ] claim 不改变工作项状态；只有 transition 改状态。

### 7.5 审计

- [ ] `work_item_events` 的 `actor_type='AGENT'`、`actor_issuer` 正确。
- [ ] `comments.author_type='AGENT'`、`work_logs.author_type='AGENT'`。
- [ ] 人类事件仍为 `HUMAN`，历史行默认值不破坏对账。
- [ ] 事件流能看到 claim/transition/comment 全链路。

### 7.6 回归

- [ ] `make check`、`make web-check` 通过。
- [ ] `make saas-acceptance` 通过（双租户 + RLS + 生命周期）。
- [ ] 现有 `reconcile` / `report-snapshot` / `snapshot` 不受影响。
- [ ] Web 工作项详情对 agent assignee 不报错（至少显示 id/类型）。

## 8. 实施顺序

1. **0014 迁移 + 成员类型 + AGENT_DEV**（小）
2. **Principal.Type + ResolveMember 返回类型 + 方法矩阵**（小）
3. **AssignWorkItem 校验 + proto 字段 + Web 显示**（中）
4. **claim 表 + 三个 RPC + 事件**（中）
5. **领域状态限制 + 审计列落库**（中）
6. **验收脚本 + 真栈跑一遍**（中）

POC-1 已按 1–4 落地；验收入口：

```bash
export DEVMASTER_ORCHARD_AGENT_TOKEN='...'
export DEVMASTER_RUN_INTEGRATION=1
export DEVMASTER_DATABASE_NAME=devmaster_test
make agent-acceptance
```

脚本 `scripts/agent_poc_acceptance.py` 串起真实 service account token 解析、
claim/transition 边界和 20 表 RLS 清单。

## 9. 风险与待确认

- **Keycloak service account 与 Organization**：已在本地 orchard 实测通过——
  `devmaster-agent` 的 service account user 加入 `saleshub-dev` Organization 后，
  client_credentials token 带 `organization={saleshub-dev:{id}}`，`TestOrchardAgentTokenResolvesAgent`
  解析为 `Principal.Type=AGENT`。生产仍需把 service account 加入目标 Organization 并轮换 secret。
- **工时计费**：agent 工时是否进入 PPM LABOR、是否折算成本，需要产品/财务确认；
  POC 先记录但不改变现有计费口径。
- **审批边界**：agent 可以“提交到评审”，但不能“验证/关闭”；`VERIFIED` 仍由人。
- **Web**：POC 以 gRPC/API 为主；控制台只做只读徽标，不做 agent 专用操作台。
- **运维 agent**：生产变更/事件不在 devmaster 权威范围内；POC-1 只覆盖研发执行，
  运维 agent 另起 POC，接 it-swarm/approver/artifact。
