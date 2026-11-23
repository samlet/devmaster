# suite/labor-work/v1 — 用工劳务统一词汇契约

> 生产者：devmaster / engagement / talents / workforce（四生产者共用一个 schema）
> 消费者：PPM（`LABOR_EVENTS` 流，subject `labor.>`）
> 设计依据：`~/apps/plaas/docs/18-project-lifecycle-suite.md` §4.3
> 信封式样：humanres 式样（套件新契约统一标准）；与 C-A 的差异仅为 source_node 是多生产者枚举

## 事件

| event_type | 语义 |
|---|---|
| `labor.work.logged.v1` | 用工劳务发生（payloads/labor.work.logged.v1.schema.json） |
| `labor.work.reversed.v1` | 红冲更正（payloads/labor.work.reversed.v1.schema.json） |

多载荷约定：单事件契约用 `payload.schema.json`（见 C-A）；多事件契约用
`payloads/<event_type>.schema.json`，门禁按 fixture 的 event_type 取对应载荷 schema。

## 金额纪律（头等红线）

**事件里永远没有金额。** 金额由 PPM 按 `labor_rates`（organization × grade_code ×
生效期间）折算；缺职级、缺费率、原单未到时暂存 `LABOR_RATE_MISSING` /
`LABOR_REVERSAL_TARGET_MISSING`，**不按 0 计**（dev.v1 C9 既有纪律的套件化）。

红冲净额为零：PPM 取原成本的相反数，不按当前费率重算——否则费率调整后冲不净。

## 与 dev.v1.work.* 的关系（迁移纪律）

devmaster 的 `dev.v1.work.logged/reversed` 是已交付链路（PPM C9）。本契约冻结后：

1. P1 接线期：devmaster 双发 `dev.v1.work.*` 与 `labor.work.*`（语义等价），
   PPM 消费者从 dev.v1 切换到 labor.> 后，`dev.v1.work.*` 退役，PPM 侧钉住的
   `envelope.dev.v1.schema.json` 副本随退役移除；
2. engagement / talents / workforce 作为新生产者直接只发 `labor.work.*`；
3. 切换完成前两条词汇并存，消费端不得双计（按 work_record_ref 命名空间隔离：
   devmaster 的 dev.v1 与 labor.work 使用同一 work_record_ref 空间，天然互斥）。

## 消费端判据

- 幂等：`event_id` 持久登记（唯一）；PPM 业务反查键是 `work_record_ref`
  （落 `actual_costs.source_event_id`）；
- 红冲定位：`reversal_of` = 原 `work_record_ref`；
- 缺 `project_code`：跳过不入项目成本（内部杂活），但仍记个人工时统计；
- 人员关联：优先 `person_anchor_id`（C-G 落地后），缺省按 `(source_node, person_ref)`。

## 版本规则

- `schema_version` 破坏性变更 +1；载荷字段只允许收紧（同 C-A）；
- 本目录由 PPM 仓 `scripts/contract-check.py` 门禁覆盖。

## 生产者镜像

生产者仓（devmaster / engagement / talents / workforce）持本目录逐字节副本 +
`UPSTREAM.sha256`；副本更新必须整目录替换。
