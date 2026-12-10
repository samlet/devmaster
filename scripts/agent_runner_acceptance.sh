#!/usr/bin/env bash
# agent-runner 真栈验收：创建 -> 分配 -> TODO -> runner -> IN_REVIEW。
#
# 需要：
#   DEVMASTER_HUMAN_TOKEN / DEVMASTER_AGENT_TOKEN
#   DEVMASTER_ORG / DEVMASTER_PRODUCT_ID / DEVMASTER_AGENT_SUBJECT
#   DEVMASTER_SERVER（可选，默认 127.0.0.1:50091）
set -euo pipefail

: "${DEVMASTER_HUMAN_TOKEN:?需要 DEVMASTER_HUMAN_TOKEN}"
: "${DEVMASTER_AGENT_TOKEN:?需要 DEVMASTER_AGENT_TOKEN}"
: "${DEVMASTER_ORG:?需要 DEVMASTER_ORG}"
: "${DEVMASTER_PRODUCT_ID:?需要 DEVMASTER_PRODUCT_ID}"
: "${DEVMASTER_AGENT_SUBJECT:?需要 DEVMASTER_AGENT_SUBJECT}"
SERVER="${DEVMASTER_SERVER:-127.0.0.1:50091}"
ISSUER="${DEVMASTER_AGENT_ISSUER:-http://localhost:8184/realms/orchard}"

cd "$(dirname "$0")/../backend"
TITLE="runner acceptance $(date +%s)"
CREATE=$(DEVMASTER_TOKEN="$DEVMASTER_HUMAN_TOKEN" go run ./cmd/devmaster \
  --server "$SERVER" --org "$DEVMASTER_ORG" \
  work create --product "$DEVMASTER_PRODUCT_ID" --type TASK --title "$TITLE")
echo "$CREATE"
KEY=$(printf '%s\n' "$CREATE" | sed -n 's/^key=\([^ ]*\).*/\1/p')
if [ -z "$KEY" ]; then
  echo "无法解析工作项 key" >&2
  exit 1
fi

DEVMASTER_TOKEN="$DEVMASTER_HUMAN_TOKEN" go run ./cmd/devmaster \
  --server "$SERVER" --org "$DEVMASTER_ORG" \
  work assign "$KEY" --member "$DEVMASTER_AGENT_SUBJECT" --issuer "$ISSUER" >/dev/null
DEVMASTER_TOKEN="$DEVMASTER_HUMAN_TOKEN" go run ./cmd/devmaster \
  --server "$SERVER" --org "$DEVMASTER_ORG" \
  work transition "$KEY" --to TODO >/dev/null

DEVMASTER_AGENT_TOKEN="$DEVMASTER_AGENT_TOKEN" go run ./cmd/agent-runner \
  -server "$SERVER" -item "$KEY" -command 'echo runner-acceptance' \
  -allow-shell -no-worklog

JSON=$(DEVMASTER_TOKEN="$DEVMASTER_HUMAN_TOKEN" go run ./cmd/devmaster \
  --server "$SERVER" --org "$DEVMASTER_ORG" work get "$KEY" --json)
STATUS=$(printf '%s' "$JSON" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("status"))')
if [ "$STATUS" != "5" ] && [ "$STATUS" != "IN_REVIEW" ] && [ "$STATUS" != "WORK_ITEM_STATUS_IN_REVIEW" ]; then
  echo "runner 后状态不是 IN_REVIEW: $STATUS" >&2
  exit 1
fi
echo "PASS: $KEY -> IN_REVIEW"
