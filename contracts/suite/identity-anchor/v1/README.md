# suite/identity-anchor/v1 — 身份锚点套件使用标准

> 服务权威：subject-registry（`portals/subject-registry/proto/subject/v1/subject.proto` 是 wire 真相源）
> 本契约：套件标准的 JSON 钉住形态（非 Go 消费方、fixtures、文档断言用），语义与 proto v1 对齐
> 消费方：套件七仓（PPM / approver / artifact / humanres / workforce / engagement / talents）
> 设计依据：`~/apps/plaas/docs/18-project-lifecycle-suite.md` §4.6、§6.1

## 操作对

| fixture 命名 | schema | 语义 |
|---|---|---|
| `resolve.*.request/result.json` | `request.resolve.schema.json` / `result.resolve.schema.json` | 解析外部 id；未登记 = `found:false`，**不是错误** |
| `bind.*.request/result.json` | `request.bind.schema.json` / `result.bind.schema.json` | 显式登记别名；幂等键回放 `replayed:true` |
| `revoke.*.request/result.json` | `request.revoke.schema.json` / `result.revoke.schema.json` | 撤销别名（必须给理由）；锚点保留 |

fixture 命名约定：`<op>.<case>.<kind>.json`（kind ∈ request/result），门禁据此路由到
`<kind>.<op>.schema.json`。

## 套件使用标准（各消费方接入时必须遵守）

1. **首登建档**：浏览器应用首登按 `(issuer, sub)` 以 `OIDC_SUB` Bind 建档/挂接
   （talents/engagement/humanres 的 `user_identities(issuer,subject)` 与本锚点并行存在：
   本地表服务本会话，锚点服务跨系统引用）；
2. **人事登记**：humanres / workforce / engagement / talents 把人员/员工/工人档登记进锚点用
   `HR_SYNC`（issuer 留空）；PPM 的 `labor.work.*` 事件在 C-G 落地后填 `person_anchor_id`；
3. **降级不猜**：`found:false` 时调用方走自己的降级路径（角色通知等），不得计入故障率，
   不得凭姓名/手机号/证件摘要自动合并主体（humanres 红线同款）；
4. **冲突人工介入**：`ALREADY_EXISTS`（外部 id 已指向别的活跃锚点）必须人工处理，禁止自动改绑；
5. **recipient_id 约定**：`"user:<anchor_id>"`——换 IdP 后 anchor 不变，频控/退订记录不失效；
   禁用 Keycloak `sub` 直接充当锚点；
6. **身份键红线**：键只有 `(source_system, external_id[, issuer])`；**tenant_id 永不进身份键**
   （跨租户存在才可见，pm/artifact AGENTS.md 同款）。

## 版本规则

- 语义变更（如新增 Merge 操作——同一自然人跨系统锚点合并，须人工核验证据）走 v2，
  单独发版并与 artifact 核验证据引用（`content_id:revision_id`）配套设计；
- 本目录由 PPM 仓 `scripts/contract-check.py` 门禁覆盖（RPC 风格：fixture 后缀路由）。

## 镜像

七仓持本目录逐字节副本 + `UPSTREAM.sha256`；副本更新必须整目录替换。
