# 16 SDK 与 CLI 方案

- 日期：2026-12-10
- 状态：P0 + P1 部分已实现（2026-12-10）
- 目标：让人类和 agent 不必手写 gRPC/grpcurl，就能安全地读写工作项、领取任务、提交进度。
- 前置：[14 POC-1](14-AI-Agent研发成员POC-1.md)、[15 POC-2 Runner](15-AI-Agent-Runner-POC-2.md)

## 0. P0 已落地

- `backend/client`：连接、StaticToken/ClientCredentials、组织 metadata、工作项/claim/run/评论/工时、错误映射。
- `backend/cmd/devmaster`：auth login/status/logout、work list/get/create/assign/transition/comment/log、agent claim/renew/release/runs/run。
- `deploy/keycloak/orchard-devmaster-cli-client.json`：public client + device grant；已同步到 local-idp 并 apply。
- CLI 的 agent `run` 使用 SDK 完成 claim → run → 评论/工时 → IN_REVIEW → release。
- 本地用真实 token 实测：work list/create/assign/transition/comment/log、agent claim/run/runs 均通过。
- device authorization 请求已实测；完整浏览器授权需人工打开 verification URI。
- `make sdk-test`、`make cli-test`、`make cli-build`、`make cli-e2e` 已接入。

### 0.1 P1 已落地

- CLI 增加 `work search`、`product list`、`sprint list --product`、`versions list --product`。
- 凭据存储改为 **OS keyring 优先**，不可用时回退 `~/.config/devmaster/credentials.json` 0600；
  `DEVMASTER_NO_KEYRING=1` 可强制文件模式。
- `cmd/agent-runner` 已改用 Go SDK，跑通 claim → run → 评论 → IN_REVIEW → release。
- 真实 token 实测 resource 命令与 SDK runner。
- **完整 device login 已实测**：CLI 拿到 token、Keycloak 登录/consent 完成、
  `auth status` 显示 subject 与组织；凭据写入 OS keyring（无文件回退）。
- 每个 work/agent/resource 命令增加独立 `--json`，不再只依赖全局开关。
- `.goreleaser.yaml` + `deploy/homebrew/devmaster.rb` 模板 + `scripts/install-devmaster.sh`。
- `make agent-runner-acceptance` 用真栈跑 建单 → 分配 → TODO → runner → IN_REVIEW。

## 1. 结论

先做 **Go SDK + Go CLI**，不做多语言并行。

```text
backend/client/        Go SDK（薄封装，复用 proto 生成类型）
backend/cmd/devmaster/ CLI（人类 + agent 共用）
```

理由：

- 服务端已经是 Go + gRPC，复用 `backend/gen/go/dev/v1` 没有跨语言序列化成本；
- agent runner 已经是 Go，先让 runner 改用 SDK，能立刻验证 SDK 是否够用；
- CLI 和 SDK 同仓同版本，proto 变更不会出现“SDK 落后服务端”；
- 其他语言等 API 稳定后再从 proto 生成，不先维护多套手写客户端。

**非目标（P0）**：

- 不做 Python/TypeScript SDK；
- 不把 platform 租户管理 API 放进 CLI；
- 不替代 Web BFF；CLI 直接走 gRPC；
- 不做交互式 TUI。

## 2. 目录与模块

```text
backend/
  client/                    # Go SDK，package devmaster
    client.go                # 连接、认证、组织、超时
    token.go                 # TokenSource 接口与实现
    workitems.go             # 工作项读写
    claims.go                # claim/renew/release
    runs.go                  # agent run
    comments.go              # 评论
    worklogs.go              # 工时
    errors.go                # gRPC status → 类型化错误
    pagination.go            # 分页 helper
  cmd/devmaster/             # CLI
    main.go
    auth.go
    work.go
    agent.go
    config.go
    output.go
deploy/keycloak/
  orchard-devmaster-cli-client.json
```

P0 把 SDK 放在 `backend/client`，模块路径：

```text
github.com/xiaofeiwu/devmaster/backend/client
```

P2 如果出现外部 Go 消费者，再拆成独立 `sdk/go` module；现在拆模块只会让
`gen/go` 的依赖关系更绕。

## 3. SDK 设计

### 3.1 入口

```go
client, err := devmaster.New(devmaster.Config{
    Address:          "127.0.0.1:50091",
    TokenSource:      devmaster.StaticToken(token),
    OrganizationCode: "saleshub-dev",
    Timeout:          10 * time.Second,
    TLS:              nil, // 生产传 *tls.Config
})
```

`TokenSource`：

```go
type TokenSource interface {
    Token(ctx context.Context) (string, error)
}
```

内置：

- `StaticToken(string)`：CI / agent 环境变量；
- `ClientCredentials{TokenURL, ClientID, ClientSecret, Scopes}`：agent 自动换 token；
- `CachedTokenSource`：缓存到过期前 30 秒，供 CLI 使用。

### 3.2 资源方法

P0 只覆盖 agent 闭环需要的：

```go
// 工作项
client.WorkItems.List(ctx, ListOptions{OnlyMine: true, Statuses: []...})
client.WorkItems.Get(ctx, id)
client.WorkItems.GetByKey(ctx, "AGENT-1")
client.WorkItems.Create(ctx, CreateInput{...})
client.WorkItems.Update(ctx, id, UpdateInput{...})
client.WorkItems.Assign(ctx, id, AssignInput{AssigneeID, AssigneeIssuer})
client.WorkItems.Transition(ctx, id, TransitionInput{To, Comment, ExpectedVersion})

// claim
client.Claims.Claim(ctx, id, leaseSeconds)
client.Claims.Renew(ctx, id, leaseToken, leaseSeconds)
client.Claims.Release(ctx, id, leaseToken)

// run
client.Runs.Start(ctx, id, leaseToken, runKey, command)
client.Runs.Finish(ctx, runID, status, exitCode, summary)
client.Runs.List(ctx, workItemID)

// 评论 / 工时
client.Comments.Add(ctx, workItemID, body, agentRunID)
client.Comments.List(ctx, workItemID)
client.WorkLogs.Log(ctx, workItemID, minutes, date, note, agentRunID)
```

P1 再加 Product/Sprint/Version/Board/Report。

### 3.3 幂等与版本

SDK 不隐藏 `WriteOptions`，而是提供显式 helper：

```go
opts := devmaster.WriteOptions{
    IdempotencyKey: "agent-run:" + runID + ":comment",
    ExpectedVersion: item.Version,
}
```

规则：

- 创建/更新/流转/评论/工时都必须带 `IdempotencyKey`；
- `Update/Transition/Assign` 必须带 `ExpectedVersion`；
- claim/renew/release 不需要版本，但需要 `leaseToken`；
- SDK 不自动生成随机幂等键——随机键会让重试变成重复副作用。

### 3.4 错误

gRPC status 映射为：

```go
type Error struct {
    Code    ErrorCode // UNAUTHENTICATED / PERMISSION / CONFLICT / NOT_FOUND / RETRYABLE / INVALID / INTERNAL
    Message string
    Retryable bool
    FieldViolations []FieldViolation
}
```

helper：

```go
devmaster.IsNotFound(err)
devmaster.IsConflict(err)
devmaster.IsPermission(err)
devmaster.IsRetryable(err)
```

CLI 据此决定退出码与是否重试。

### 3.5 组织

每个请求带 metadata：

```text
x-organization-code: <alias>
```

`Config.OrganizationCode` 为空时：

- token 只有一个组织：服务端自动选；
- token 有多个组织：服务端返回 `Unauthenticated`，SDK 包装成
  “需要 `--org` 或 `DEVMASTER_ORG`”。

SDK 不猜组织。

## 4. CLI 设计

### 4.1 二进制

```text
devmaster
```

`dm` 作为安装时的可选短别名；代码里不维护两套命令。

### 4.2 认证

#### 人类：device authorization grant

```bash
devmaster auth login --issuer http://localhost:8184/realms/orchard \
  --client-id devmaster-cli
```

流程：

```text
POST /protocol/openid-connect/auth/device
→ 打印 verification_uri + user_code
→ 轮询 token endpoint
→ access/refresh token
→ refresh token 存 OS keyring；无 keyring 时 ~/.config/devmaster/credentials.json 0600
```

`auth status` 显示 issuer/subject/组织/过期时间；`auth logout` 删除本地凭据。

#### Agent / CI

```bash
# 方式 A：直接注入 access token
export DEVMASTER_TOKEN=...

# 方式 B：client credentials（推荐给长期 agent）
export DEVMASTER_CLIENT_ID=devmaster-agent
export DEVMASTER_CLIENT_SECRET=...
export DEVMASTER_TOKEN_URL=http://localhost:8184/realms/orchard/protocol/openid-connect/token
```

`DEVMASTER_TOKEN` 优先；两者都没有时命令直接失败，不弹浏览器。

#### 组织

```bash
devmaster --org saleshub-dev work list
# 或
export DEVMASTER_ORG=saleshub-dev
```

### 4.3 命令面（P0）

```bash
devmaster auth login|status|logout

devmaster work list [--mine] [--status TODO,OPEN] [--json]
devmaster work get <KEY|UUID> [--json]
devmaster work create --product <UUID> --type TASK --title ...
devmaster work assign <KEY> --member <issuer>|<subject>
devmaster work transition <KEY> --to IN_REVIEW --comment ... [--version N]
devmaster work comment <KEY> --body ...
devmaster work log <KEY> --minutes 30 [--date 2026-12-10]

devmaster agent claim <KEY> --lease 300
devmaster agent renew <KEY> --token <lease> --lease 300
devmaster agent release <KEY> --token <lease>
devmaster agent run [--item <KEY>] --run-key <key> --command ...   # 包 POC-2 runner 的 SDK 版
devmaster agent runs <KEY>

devmaster version
```

P1 再加 `work search`、`sprint`、`version`、`product`。

另有**契约形**三个命令（2026-12-11 起，供 pump 这类提交泵调用；见
[docs/17](17-机器接入面.md)）：

```text
devmaster operations [--json]
devmaster submit --op <op> --file F --key K [--yes] [--json]
devmaster status --op <op> --key K [--json]
```

`submit` 不带 `--yes` 时只做本地严格解析，**在读凭据与拨号之前**退出 6；
pump 的 `validate` 走这条路（零请求、零凭据）。首个 op 是 `work-item.create`。

### 4.4 输出

默认人类表格。`--json` 输出的是**原始 proto 消息 / 数组**（`encoding/json`），
不是 `{data, meta}` 信封——早期草案里的信封与 `--quiet` 都没有落地，以代码为准。
契约形命令的 `--json` 输出回执 JSON：

```json
{"ok": true, "workItem": {"key": "HOSP-7", "id": "<uuid>", "status": "BACKLOG"}}
```

### 4.5 退出码

两套词表，按命令族区分：

**既有命令**（`work` / `agent` / `product` / `sprint` / `versions`）：

| 码 | 含义 |
| --- | --- |
| 0 | 成功 |
| 2 | 用法错误 |
| 3 | 未认证/凭据过期 |
| 4 | 权限不足（角色/agent 边界） |
| 5 | 冲突（版本/claim/幂等） |
| 6 | 不存在 |
| 7 | 可重试（网络/服务不可用） |
| 1 | 其他 |

既有命令**没有"结局未知"这一格**：7 混着"可能已提交"和"确定没提交"。
要三态语义请用契约形命令。

**契约形命令**（`submit` / `status` / `operations`）：

| 码 | 含义 |
| --- | --- |
| 0 | COMMITTED |
| 2 | PERMANENT（用法/本地错/意图问题；stderr 是结构化 JSON 信封） |
| 4 | UNKNOWN（连接/超时/取消/内部——写可能已生效） |
| 6 | 确认门：不带 `--yes`，零请求零凭据，本地校验通过 |

stderr 信封：`{"error":{"category","code","message","outcomeKnown"}}`；
`code` 用 gRPC 码名（`Aborted` / `NotFound` …）或本地码
（`USAGE` / `LOCAL` / `NO_CREDENTIALS` / `BAD_INTENT` / `MISSING_KEY`）。
同键异体是 `Aborted`。agent 脚本按退出码决定下一步，不靠解析文案。

### 4.6 安全

- token 不通过命令行参数传递（避免 `ps` 泄漏）；只读 env/keyring/文件；
- 日志与错误默认脱敏，不打印 token/secret；
- 契约形 `submit` 的确认门是"不带 `--yes` 就不发"；既有命令没有交互确认
  （早期草案里的 `--yes` / `--dry-run` 只落在契约形这一族里）；
- CLI 不提供 `DONE/CLOSED` 给 agent 角色；服务端仍会拒绝；
- 配置文件不存 secret，只存 server/issuer/client_id/org/output。

## 5. Keycloak client

新增 public client `devmaster-cli`：

- `publicClient=true`
- `standardFlowEnabled=false`
- `directAccessGrantsEnabled=false`
- `attributes."oauth2.device.authorization.grant.enabled"=true`
- `optionalClientScopes=["organization"]`
- audience mapper `devmaster-api`
- 无 secret

声明文件：`deploy/keycloak/orchard-devmaster-cli-client.json`。

agent 继续用现有 `devmaster-agent`（client_credentials）。

## 6. 配置

`~/.config/devmaster/config.yaml`：

```yaml
server: 127.0.0.1:50091
issuer: http://localhost:8184/realms/orchard
client_id: devmaster-cli
org: saleshub-dev
output: table
```

环境变量优先：

```text
DEVMASTER_SERVER
DEVMASTER_TOKEN
DEVMASTER_ORG
DEVMASTER_CLIENT_ID / DEVMASTER_CLIENT_SECRET / DEVMASTER_TOKEN_URL
```

## 7. 版本与兼容

- SDK 跟服务端同仓同版本；proto 只做 additive 变更；
- CLI `devmaster version` 输出：CLI 版本、git commit、proto 版本；
- 删除/重命名 RPC 必须走 deprecation：
  1. 新字段/RPC 并存；
  2. 旧字段标 `deprecated`；
  3. 至少一个 minor 版本后再删。
- 生成物入库，SDK 不手改 `gen/go`。

## 8. 测试与验收

### SDK

- `bufconn` 假服务端单测：组织 metadata、幂等键、版本冲突、错误映射；
- 真栈集成：human token 建/分配，agent token claim/comment/log/transition；
- TLS 连接测试。

### CLI

- golden 输出：`work list --json`、`work get`、错误退出码；
- 假 SDK 测 `--dry-run`/`--yes`/`--json`；
- 真栈 e2e：
  ```text
  devmaster auth login（或 DEVMASTER_TOKEN）
  devmaster work create/assign
  devmaster agent claim/run
  devmaster work get --json
  ```
- 安全：token 不出现在 argv；配置文件权限 0600；日志无 secret。

### 验收命令

```bash
make sdk-test
make cli-test
make cli-build
make cli-e2e        # 需要本地 server + DEVMASTER_TOKEN
```

## 9. 分阶段

### P0（建议先做）

- `backend/client`：连接、TokenSource、WorkItems（List/Get/GetByKey/Create/Assign/Transition）、Claims、Runs、Comments、WorkLogs、错误、分页；
- `backend/cmd/devmaster`：auth login/status/logout、work list/get/create/assign/comment/log/transition、agent claim/renew/release/run/runs；
- `devmaster-cli` Keycloak client 声明；
- 单测 + 本地 e2e；
- `backend/cmd/devmaster agent run` 用 SDK 完成与 agent-runner 相同的闭环；
  `cmd/agent-runner` 已迁移到 SDK。

### P1

- work search、product/sprint/versions；
- keyring（已做，含文件回退）、refresh token 自动续期；
- `--json` 全命令、`--dry-run`、退出码；
- goreleaser：darwin/linux amd64/arm64。

### P2

- 独立 `sdk/go` module（外部消费者）；
- 从 proto 生成 Python/TypeScript 客户端（如确有需求）；
- CLI 插件机制（租户/运维命令）。

## 9.1 分发

```bash
# 源码安装
scripts/install-devmaster.sh

# 发布（本机未安装 goreleaser，配置已入库）
goreleaser release --clean

# 生成的 Homebrew formula 由 goreleaser 更新到 homebrew-tap
```

`.goreleaser.yaml` 构建 darwin/linux amd64/arm64，`main.cliVersion`/`main.cliCommit`
通过 ldflags 注入；`deploy/homebrew/devmaster.rb` 只是占位模板，正式校验和以
goreleaser 产物为准。

## 10. 风险

| 风险 | 处理 |
| --- | --- |
| SDK 直接暴露 proto 类型，后续字段变化影响调用方 | P0 接受；P1 再评估是否加稳定 DTO |
| device grant 在 Keycloak 版本/客户端配置上不可用 | 先本地实测；失败则退化为 authorization code + localhost 回调 |
| keyring 在 CI/容器不可用 | 自动回退 0600 文件；agent 用 env token |
| CLI 误操作 | 默认确认 + `--dry-run`；agent 角色服务端已限权 |
| SDK 与服务端版本漂移 | 同仓同版本；`version` 打印 proto 版本 |
