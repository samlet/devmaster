# 15 AI Agent Runner POC-2：领任务、执行、回报

- 日期：2026-12-10
- 前置：[14 POC-1](14-AI-Agent研发成员POC-1.md)
- 目标：用参考 runner 证明 agent 能完成 `领取 → 执行 → 回报 → 待评审`，而不是只有 API。

## 1. 执行循环

```text
service account token
→ ListWorkItems(only_mine, TODO/OPEN)
→ ClaimWorkItem(lease)
→ StartAgentRun（agent_runs 台账）
→ RenewClaim 心跳
→ 执行命令/工具
→ AddComment + LogWork（可选）
→ Transition IN_PROGRESS → IN_REVIEW
→ FinishAgentRun(SUCCEEDED/FAILED)
→ ReleaseClaim
```

失败时：

```text
AddComment(失败原因) → ReleaseClaim → 非零退出
```

## 2. 参考实现

`backend/cmd/agent-runner`（使用 Go SDK `backend/client`）：

```bash
export DEVMASTER_AGENT_TOKEN='...'
make agent-runner AGENT_COMMAND='echo agent-runner-ok'

# 或直接指定工作项 / 租约
cd backend
go run ./cmd/agent-runner \
  -server 127.0.0.1:50091 \
  -item <work-item-uuid> \
  -command 'make test' \
  -lease 300 -renew 30s
```

参数：

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `-server` | `127.0.0.1:50091` | devmaster gRPC |
| `-command` | 必填 | 本地 `sh -c` 执行；必须显式 `-allow-shell`，生产应换成受控工具 |
| `-item` | 空 | 指定工作项；空则取第一个 assigned TODO/OPEN |
| `-lease` | 120 | claim 租约秒 |
| `-renew` | 30s | 心跳间隔 |
| `-timeout` | 5m | 命令超时 |
| `-run-key` | hash(item, command) | 幂等键；同 key 重入返回同一 run |
| `-new-run` | false | 同一 item/command 强制开新 run |
| `-no-worklog` | false | 不记工时 |
| `-allow-shell` | false | 允许 `sh -c`；默认关闭，生产应使用沙箱化工具 |

`agent_runs` 台账记录 `status/run_key/command/exit_code/summary/started_at/finished_at`；
评论/工时通过 `agent_run_id` 同组织外键关联到 run，同时保留 `[agent-run:<id>]` 文本便于人读。
工作项详情页会列出运行历史。

## 3. 本地实测

用真实 service account token 跑：

```text
agent run b80d528de7db4d39: item=c2a47a04... key=AGENT-2 status=TODO
claimed lease=331dc71e...
done: item=AGENT-2 status=IN_REVIEW
```

审计核对：

- `work_item_events`：`claimed` / `comment.added` / `transitioned` × 2 / `claim.released` 全部 `actor_type=AGENT`；
- `comments.author_type=AGENT`，正文带 `[agent-run:...]`；
- 人类之后可把 `IN_REVIEW` 推进到验证/完成，agent 不能自己 `DONE`。

## 4. 验收清单

- [x] agent 只领分配给自己的 TODO/OPEN。
- [x] claim 有 lease，心跳可续。
- [x] 成功后评论、进入 `IN_REVIEW`、释放 claim。
- [x] 失败时评论 + 释放 claim + 非零退出。
- [x] 事件审计 actor_type=AGENT。
- [ ] 生产把 `sh -c` 换成沙箱化工具；runner 目前只拿 devmaster token，不持有生产凭据。
- [ ] 长任务断点续跑：目前只做了 run_key 幂等与台账，命令本身仍是重启执行；
  真正的断点续跑需要工具级 checkpoint。
- [x] `agent_runs` 台账 + Web 运行历史。
- [x] 评论/工时通过 `agent_run_id` 同组织外键关联 run。
- [x] 稳定 run_key 重入：同 key 已完成时拒绝重跑，不产生第二条 run。

## 5. 边界

- runner 是参考实现，不是 devmaster 核心；不应把 shell 执行放进 server。
- 生产 agent 应在独立进程/沙箱运行，只拿 devmaster API token 和任务所需的最小工具权限。
- runner 默认拒绝 shell；必须显式 `-allow-shell`。子进程环境只透传
  `PATH/HOME/TMPDIR/LANG/LC_ALL/SHELL`，不会带上 `DEVMASTER_AGENT_TOKEN` 或生产凭据。
- `agent_runs` 已建；评论/工时已有 `agent_run_id` 外键。
