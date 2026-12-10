SHELL := /bin/bash

DB_NAME ?= devmaster_dev
TEST_DB_NAME ?= devmaster_test
OWNER_ROLE ?= devmaster_owner
APP_ROLE ?= devmaster_app
PG_HOST ?= 127.0.0.1
PG_PORT ?= 5432
ATLAS_URL ?= postgres://$(OWNER_ROLE)@$(PG_HOST):$(PG_PORT)/$(DB_NAME)?sslmode=disable
ATLAS_TEST_URL ?= postgres://$(OWNER_ROLE)@$(PG_HOST):$(PG_PORT)/$(TEST_DB_NAME)?sslmode=disable
MIGRATIONS_DIR := backend/migrations
GRPC_PORT ?= 50091
HTTP_PORT ?= 8291

.PHONY: web-env status up down restart help tools proto proto-check db-create migrate migrate-test migrate-status \
        run relay worker consumer dev web-install web-dev web-build web-check \
        seed-check seed-dataset reconcile snapshot report-snapshot gitea-reconcile approver-bootstrap version-gate test-version-gate perf-baseline test test-integration lint build check clean \
        tenancy-inventory seed-local-tenant saas-acceptance saas-preflight

help:
	@echo "make tools            检查 go / buf / atlas"
	@echo "make db-create        建 owner/app 角色与 dev/test 库"
	@echo "make migrate          对 $(DB_NAME) 应用迁移并授权运行时角色"
	@echo "make migrate-test     对 $(TEST_DB_NAME) 应用迁移"
	@echo "make proto            生成 Go proto 代码"
	@echo "make run              起 server（gRPC $(GRPC_PORT) / HTTP $(HTTP_PORT)）"
	@echo "make relay            outbox → JetStream"
	@echo "make worker           Temporal worker"
	@echo "make consumer         消费 release.submitted 起发布工作流"
	@echo "make consumer         消费 release.submitted 起发布工作流"
	@echo "make dev              server + relay + worker 同起同停"
	@echo "make web-install      安装前端依赖（pnpm）"
	@echo "make status           全栈状态（基础设施 + 应用层）"
	@echo "make up               起应用层：Keycloak / registry / server / web"
	@echo "make down             停应用层（不动 PostgreSQL/NATS/Temporal）"
	@echo "make restart          down + up"
	@echo "make web-env          生成 web/.env.local（session secret 随机）"
	@echo "make web-dev          控制台 :3031"
	@echo "make web-build        控制台生产构建"
	@echo "make web-check        tsc --noEmit"
	@echo "make seed-check       校验数据包结构（不连库）"
	@echo "make seed-dataset     导入数据包（幂等，默认 m1-smoke）"
	@echo "make reconcile        事件折叠对账（需 ORGANIZATION_ID）"
	@echo "make reconcile-all    对所有 ACTIVE 组织逐租户对账"
	@echo "make snapshot         给进行中冲刺写当天燃尽快照"
	@echo "make snapshot-all     对所有 ACTIVE 组织逐租户写快照"
	@echo "make approver-bootstrap 发布发布审批流程定义到 approver"
	@echo "make gitea-reconcile  Gitea 提交对账（补齐 webhook 漏关联）"
	@echo "make gitea-reconcile-all 按 organization_repos 逐租户对账"
	@echo "make version-gate     部署前置校验（PRODUCT/VERSION）"
	@echo "make test-version-gate 版本门禁验收（需 server 在跑）"
	@echo "make perf-baseline    10 万项报表 P95 基线（需 server 在跑）"
	@echo "make report-snapshot  固化报表日快照（DAYS=1 日报 / DAYS=60 回填）"
	@echo "make report-snapshot-all 对所有 ACTIVE 组织逐租户跑快照"
	@echo "make test             buf lint + go test"
	@echo "make test-integration 真连 PG 的集成测试（-p 1）"
	@echo "make lint             go vet + buf lint"
	@echo "make build            编译全部进程"
	@echo "make check            lint + test（提交前跑这个）"
	@echo "make tenancy-inventory SaaS 租户/RLS 结构清单（只读）"
	@echo "make seed-local-tenant 本地组织 1 的测试用户成员关系（仅开发）"
	@echo "make saas-acceptance   双租户平台+RLS 验收（需 platform/DB 环境变量）"
	@echo "make saas-preflight    SaaS 上线前预检（迁移/RLS/角色/issuer/platform）"

tools:
	@command -v go >/dev/null || (echo "go not found" && exit 1)
	@command -v buf >/dev/null || (echo "buf not found" && exit 1)
	@command -v atlas >/dev/null || (echo "atlas not found" && exit 1)
	@echo "tools ok"

proto: tools
	buf lint
	buf generate

proto-check: proto
	git diff --exit-code -- backend/gen

db-create:
	./scripts/bootstrap-db.sh

migrate: db-create
	atlas migrate hash --dir "file://$(MIGRATIONS_DIR)"
	atlas migrate apply --dir "file://$(MIGRATIONS_DIR)" --url "$(ATLAS_URL)"
	psql -d $(DB_NAME) -v ON_ERROR_STOP=1 -q -f scripts/grant-runtime.sql

migrate-test: db-create
	atlas migrate hash --dir "file://$(MIGRATIONS_DIR)"
	atlas migrate apply --dir "file://$(MIGRATIONS_DIR)" --url "$(ATLAS_TEST_URL)"
	psql -d $(TEST_DB_NAME) -v ON_ERROR_STOP=1 -q -f scripts/grant-runtime.sql

migrate-status:
	atlas migrate status --dir "file://$(MIGRATIONS_DIR)" --url "$(ATLAS_URL)"

tenancy-inventory:
	python3 scripts/check_saas_tenancy_inventory.py --database-url $(DB_NAME)

saas-acceptance:
	python3 scripts/saas_two_tenant_acceptance.py

sdk-test:
	cd backend && go test ./client

cli-test:
	cd backend && go test ./cmd/devmaster

cli-build:
	cd backend && go build -o ../bin/devmaster ./cmd/devmaster

cli-e2e:
	@test -n "$$DEVMASTER_TOKEN" || { echo "需要 DEVMASTER_TOKEN"; exit 2; }
	cd backend && go run ./cmd/devmaster --org "$${DEVMASTER_ORG:-}" work list --mine

agent-runner:
	cd backend && go run ./cmd/agent-runner -allow-shell -command "$(AGENT_COMMAND)"

agent-runner-acceptance:
	scripts/agent_runner_acceptance.sh

agent-acceptance:
	python3 scripts/agent_poc_acceptance.py

saas-preflight:
	python3 scripts/saas_preflight.py

seed-local-tenant:
	psql -d $(DB_NAME) -v ON_ERROR_STOP=1 \
		-v issuer="$${DEVMASTER_AUTH_ISSUER:-http://127.0.0.1:18281/realms/devmaster}" \
		-v alice_sub="$${DEVMASTER_ALICE_SUB:-aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa}" \
		-v bob_sub="$${DEVMASTER_BOB_SUB:-bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb}" \
		-v company_ref="$${DEVMASTER_SUITE_COMPANY_REF:-C001}" \
		-v approver_tenant="$${DEVMASTER_APPROVER_TENANT_ID:-default}" \
		-v artifact_org="$${DEVMASTER_ARTIFACT_ORGANIZATION_ID:-00000000-0000-0000-0000-000000000001}" \
		-f scripts/seed-local-tenant.sql

status:
	./scripts/dev-stack.sh status

up:
	./scripts/dev-stack.sh up

down:
	./scripts/dev-stack.sh down

restart:
	./scripts/dev-stack.sh restart

run:
	cd backend && go run ./cmd/server -config configs/local.example.yaml

relay:
	cd backend && go run ./cmd/relay -config configs/local.example.yaml

worker:
	cd backend && go run ./cmd/worker -config configs/local.example.yaml

consumer:
	cd backend && go run ./cmd/consumer -config configs/local.example.yaml

# 四个进程同起同停：任一退出即整体退出，避免"半边活着"的假象。
dev:
	@trap 'kill 0' EXIT INT TERM; \
	( cd backend && go run ./cmd/server -config configs/local.example.yaml ) & \
	( cd backend && go run ./cmd/relay  -config configs/local.example.yaml ) & \
	( cd backend && go run ./cmd/worker   -config configs/local.example.yaml ) & \
	( cd backend && go run ./cmd/consumer -config configs/local.example.yaml ) & \
	wait

web-install:
	pnpm --dir web install

# 首次生成 web/.env.local：session secret 随机，其余取本地默认值。
# 不把密钥写进 Makefile 或仓库——.env.local 已被 gitignore。
web-env:
	@if [ ! -f web/.env.local ]; then \
		{ \
			echo 'DEVMASTER_API_URL=http://127.0.0.1:8291'; \
			echo 'DEVMASTER_BFF_SECRET=devmaster-local-bff-secret-0123456789'; \
			echo "DEVMASTER_SESSION_SECRET=$$(openssl rand -hex 32)"; \
			echo 'DEVMASTER_OIDC_ISSUER=http://127.0.0.1:18281/realms/devmaster'; \
			echo 'DEVMASTER_OIDC_CLIENT_ID=devmaster-web'; \
			echo 'DEVMASTER_OIDC_REDIRECT_URI=http://127.0.0.1:3031/api/auth/callback'; \
		} > web/.env.local; \
		echo "已生成 web/.env.local（session secret 为随机值，不进仓库）"; \
	fi

web-dev: web-env
	pnpm --dir web dev

# dev 与 build 写同一个 .next：同时跑会互相覆盖 chunk，报 "Cannot find module './xxx.js'"。
web-build: web-env
	@if lsof -nP -iTCP:3031 -sTCP:LISTEN >/dev/null 2>&1; then \
		echo "3031 上有 dev 服务器在跑，build 会覆盖同一个 .next；先 make down" >&2; \
		exit 1; \
	fi
	pnpm --dir web build

web-check:
	pnpm --dir web typecheck

DATASET ?= assets/datasets/m1-smoke
ORGANIZATION_ID ?= 00000000-0000-0000-0000-000000000001

seed-check:
	cd backend && go run ./cmd/importer -dataset ../$(DATASET) -dry-run

seed-dataset:
	cd backend && go run ./cmd/importer -dataset ../$(DATASET) -config configs/local.example.yaml

reconcile:
	cd backend && go run ./cmd/reconcile -organization-id $(ORGANIZATION_ID) -config configs/local.example.yaml

reconcile-all:
	cd backend && go run ./cmd/reconcile -all-active -config configs/local.example.yaml

snapshot:
	cd backend && go run ./cmd/snapshot -organization-id $(ORGANIZATION_ID) -config configs/local.example.yaml

snapshot-all:
	cd backend && go run ./cmd/snapshot -all-active -config configs/local.example.yaml

approver-bootstrap:
	./scripts/approver-bootstrap.sh

gitea-reconcile:
	cd backend && go run ./cmd/gitea-reconcile -organization-id $(ORGANIZATION_ID) -config configs/local.example.yaml

gitea-reconcile-all:
	cd backend && go run ./cmd/gitea-reconcile -all-active -config configs/local.example.yaml

PRODUCT ?= HOSP
VERSION ?= 1.0.0

version-gate:
	cd backend && go run ./cmd/version-gate -product $(PRODUCT) -version $(VERSION)

test-version-gate:
	./scripts/test-version-gate.sh

REPORT_SNAPSHOT_DAYS ?= 1
report-snapshot:
	cd backend && go run ./cmd/report-snapshot -organization-id $(ORGANIZATION_ID) -days $(REPORT_SNAPSHOT_DAYS) -config configs/local.example.yaml

report-snapshot-all:
	cd backend && go run ./cmd/report-snapshot -all-active -days $(REPORT_SNAPSHOT_DAYS) -config configs/local.example.yaml

PERF_ITEMS ?= 100000
perf-baseline:
	cd backend && go run ./cmd/perfbaseline -config configs/local.example.yaml -items $(PERF_ITEMS)

# 证据存证自检：对真实 artifact 写一份证据并回读校验字节一致。
# 需要 artifact content-api 与 Keycloak 在跑（见 docs/09-运维手册.md）。
evidence-check:
	cd backend && go run ./cmd/evidence-check -config configs/local.example.yaml

test-evidence:
	./scripts/test-evidence.sh

test: tools
	buf lint
	cd backend && go test ./...

test-integration: migrate-test
	cd backend && DEVMASTER_RUN_INTEGRATION=1 DEVMASTER_DATABASE_NAME=$(TEST_DB_NAME) \
		go test -p 1 ./... -count=1

lint: tools
	buf lint
	cd backend && go vet ./...

build: tools
	buf lint
	cd backend && go build ./...

check: lint test

clean:
	cd backend && go clean ./...
