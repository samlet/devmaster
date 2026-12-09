#!/usr/bin/env python3
"""devmaster SaaS 双租户验收脚本（P4 联合验收的本仓部分）。

它不启动服务，也不依赖 Cloud Pivot；要求：
  * devmaster server 已启动，且打开了 platform listener；
  * DEVMASTER_PLATFORM_URL / DEVMASTER_PLATFORM_TOKEN；
  * DEVMASTER_OWNER_DATABASE_URL（清理/造数）；
  * DEVMASTER_RUNTIME_DATABASE_URL（NOBYPASSRLS 角色，证明 RLS）。

覆盖：两个租户开户 → 幂等重放/异 body 409 → 业务行隔离 → 无 GUC 0 行
→ 跨租户写被 RLS 拒绝 → 停用 → 导出 → 一次性下载 → 恢复。

用法：
  DEVMASTER_PLATFORM_URL=http://127.0.0.1:8292 \
  DEVMASTER_PLATFORM_TOKEN=... \
  DEVMASTER_OWNER_DATABASE_URL=postgres://devmaster_owner@127.0.0.1:5432/devmaster_dev?sslmode=disable \
  DEVMASTER_RUNTIME_DATABASE_URL=postgres://devmaster_app:...@127.0.0.1:5432/devmaster_dev?sslmode=disable \
  python3 scripts/saas_two_tenant_acceptance.py
"""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import urllib.error
import urllib.request
import uuid


def env(name: str) -> str:
    value = os.environ.get(name, "").strip()
    if not value:
        raise SystemExit(f"environment variable {name} is required")
    return value


def psql(url: str, sql: str) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-d", url],
        input=sql, capture_output=True, text=True,
    )


def query(url: str, sql: str) -> str:
    proc = psql(url, sql)
    if proc.returncode != 0:
        raise RuntimeError(proc.stderr.strip())
    return proc.stdout.strip()


def api(base: str, token: str, method: str, path: str, body: dict | None = None) -> tuple[int, dict]:
    data = None if body is None else json.dumps(body).encode()
    request = urllib.request.Request(
        base.rstrip("/") + path, data=data, method=method,
        headers={"Authorization": f"Bearer {token}", "Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(request, timeout=20) as response:
            raw = response.read()
            payload = json.loads(raw) if raw else {}
            return response.status, payload
    except urllib.error.HTTPError as exc:
        raw = exc.read()
        try:
            payload = json.loads(raw) if raw else {}
        except json.JSONDecodeError:
            payload = {"body": raw.decode(errors="replace")}
        return exc.code, payload


def provision(base: str, token: str, code: str, subject: str) -> tuple[str, str, str]:
    tenant_ref = "tenant_" + str(uuid.uuid4())
    provision_key = "sub-" + str(uuid.uuid4()) + "/1"
    body = {
        "tenantRef": tenant_ref,
        "provisionKey": provision_key,
        "code": code,
        "displayName": "验收租户 " + code,
        "subscriptionId": "sub-" + code,
        "companyRef": "ACC-" + code.upper(),
        "approverTenantId": "approver-" + code,
        "artifactOrgId": str(uuid.uuid4()),
        "admin": {"issuer": "https://idp.example.com/realms/orchard", "subjects": [subject]},
    }
    status, payload = api(base, token, "POST", "/platform/v1/tenants", body)
    if status != 201:
        raise RuntimeError(f"provision {code} failed: {status} {payload}")
    org_ref = payload["organizationRef"]
    replay_status, replay = api(base, token, "POST", "/platform/v1/tenants", body)
    if replay_status != 200 or replay.get("created") is not False or replay.get("organizationRef") != org_ref:
        raise RuntimeError(f"provision replay is not idempotent: {replay_status} {replay}")
    conflict_body = dict(body, code=code + "-other")
    conflict_status, _ = api(base, token, "POST", "/platform/v1/tenants", conflict_body)
    if conflict_status != 409:
        raise RuntimeError(f"same key different body should be 409, got {conflict_status}")
    return tenant_ref, org_ref, provision_key


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--base", default=env("DEVMASTER_PLATFORM_URL"))
    parser.add_argument("--token", default=env("DEVMASTER_PLATFORM_TOKEN"))
    parser.add_argument("--owner-url", default=env("DEVMASTER_OWNER_DATABASE_URL"))
    parser.add_argument("--runtime-url", default=env("DEVMASTER_RUNTIME_DATABASE_URL"))
    parser.add_argument("--keep", action="store_true", help="保留验收租户，便于排查")
    args = parser.parse_args()

    suffix = uuid.uuid4().hex[:8]
    code_a, code_b = "acc-a-" + suffix, "acc-b-" + suffix
    subject_a, subject_b = "acc-a-" + suffix, "acc-b-" + suffix
    tenant_ref_a, org_ref_a, _ = provision(args.base, args.token, code_a, subject_a)
    tenant_ref_b, org_ref_b, _ = provision(args.base, args.token, code_b, subject_b)
    org_a = query(args.owner_url, f"SELECT id FROM organizations WHERE code = '{code_a}';")
    org_b = query(args.owner_url, f"SELECT id FROM organizations WHERE code = '{code_b}';")
    print(f"PASS provision A={code_a} org={org_a}; B={code_b} org={org_b}")

    try:
        for org, key in ((org_a, "ACCA"), (org_b, "ACCB")):
            proc = psql(args.owner_url, f"""
                SELECT set_config('app.organization_id', '{org}', false);
                INSERT INTO products (id, organization_id, key, name)
                VALUES (gen_random_uuid(), '{org}', '{key}', '验收产品 {key}');
            """)
            if proc.returncode != 0:
                raise RuntimeError(proc.stderr.strip())

        counts = {}
        for label, org in (("A", org_a), ("B", org_b)):
            raw = query(args.runtime_url, f"SELECT set_config('app.organization_id', '{org}', false); SELECT count(*) FROM products;")
            counts[label] = raw.splitlines()[-1]
        no_guc = query(args.runtime_url, "SELECT count(*) FROM products;")
        if counts != {"A": "1", "B": "1"} or no_guc != "0":
            raise RuntimeError(f"RLS read probe failed: counts={counts} no_guc={no_guc}")
        print("PASS RLS read isolation: A=1 B=1 no-guc=0")

        cross = psql(args.runtime_url, f"""
            BEGIN;
            SELECT set_config('app.organization_id', '{org_a}', true);
            INSERT INTO products (id, organization_id, key, name)
            VALUES (gen_random_uuid(), '{org_b}', 'XORG', '跨租户');
            COMMIT;
        """)
        if cross.returncode == 0:
            raise RuntimeError("cross-tenant insert was not blocked by RLS")
        print("PASS cross-tenant insert blocked by RLS")

        status, payload = api(args.base, args.token, "POST", f"/platform/v1/tenants/{org_ref_a}/deactivate")
        if status != 200 or payload.get("status") != "SUSPENDED" or payload.get("changed") is not True:
            raise RuntimeError(f"deactivate failed: {status} {payload}")
        status, payload = api(args.base, args.token, "POST", f"/platform/v1/tenants/{org_ref_a}/deactivate")
        if status != 200 or payload.get("changed") is not False:
            raise RuntimeError(f"deactivate not idempotent: {status} {payload}")
        print("PASS suspend A (idempotent)")

        status, payload = api(args.base, args.token, "POST", f"/platform/v1/tenants/{org_ref_a}/export")
        if status != 200 or not payload.get("exportRef") or not payload.get("digest"):
            raise RuntimeError(f"export failed: {status} {payload}")
        export_ref = payload["exportRef"]
        status, _ = api(args.base, args.token, "GET", f"/platform/v1/exports/{export_ref}")
        if status != 200:
            raise RuntimeError(f"first export download failed: {status}")
        status, _ = api(args.base, args.token, "GET", f"/platform/v1/exports/{export_ref}")
        if status != 410:
            raise RuntimeError(f"second export download should be 410, got {status}")
        print("PASS export one-time download")

        status, payload = api(args.base, args.token, "POST", f"/platform/v1/tenants/{org_ref_a}/resume")
        if status != 200 or payload.get("status") != "ACTIVE":
            raise RuntimeError(f"resume failed: {status} {payload}")
        print("PASS resume A")
    finally:
        if not args.keep:
            for org in (org_a, org_b):
                psql(args.owner_url, f"""
                    SELECT set_config('app.organization_id', '{org}', false);
                    DELETE FROM products WHERE organization_id = '{org}';
                """)
            psql(args.owner_url, f"""
                DELETE FROM tenant_export_deliveries WHERE organization_id IN ('{org_a}', '{org_b}');
                DELETE FROM platform_tenant_audit_events WHERE organization_id IN ('{org_a}', '{org_b}');
                DELETE FROM platform_tenant_provisions WHERE organization_id IN ('{org_a}', '{org_b}');
                DELETE FROM platform_tenant_bindings WHERE organization_id IN ('{org_a}', '{org_b}');
                DELETE FROM organization_external_refs WHERE organization_id IN ('{org_a}', '{org_b}');
                DELETE FROM organization_members WHERE organization_id IN ('{org_a}', '{org_b}');
                DELETE FROM organizations WHERE id IN ('{org_a}', '{org_b}');
            """)
            print("cleaned acceptance tenants")
    print("PASS devmaster SaaS two-tenant acceptance")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception as exc:  # noqa: BLE001
        print(f"FAIL: {exc}", file=sys.stderr)
        sys.exit(1)
