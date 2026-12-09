#!/usr/bin/env python3
"""devmaster SaaS 上线前预检（P5）。

检查“能证明隔离与平台面依赖就绪”的最小集合：
  * 迁移账本版本与 backend/migrations 最新文件一致；
  * tenancy-inventory 在真实库上通过（含 RLS/角色/例外）；
  * runtime/control/relay 角色属性符合预期；
  * 每个 --issuer 的 OIDC discovery 可达且 issuer 匹配；
  * 给了 --platform-url 时，平台面 /platform/v1/health 可用；
  * --production 时额外要求 BFF secret、platform token、HTTPS。

用法：
  DEVMASTER_DATABASE_URL=postgres://devmaster_owner@127.0.0.1:5432/devmaster_dev?sslmode=disable \
  python3 scripts/saas_preflight.py --issuer http://localhost:8184/realms/orchard
"""

from __future__ import annotations

import argparse
import glob
import json
import os
import re
import subprocess
import sys
import urllib.error
import urllib.request


def psql(url: str, sql: str) -> tuple[int, str, str]:
    proc = subprocess.run(
        ["psql", "-X", "-q", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-d", url],
        input=sql, capture_output=True, text=True,
    )
    return proc.returncode, proc.stdout.strip(), proc.stderr.strip()


def latest_migration() -> str:
    files = glob.glob("backend/migrations/[0-9][0-9][0-9][0-9]_*.sql")
    versions = sorted({re.match(r".*/(\d{4})_", path).group(1) for path in files})
    return versions[-1] if versions else ""


def check_issuer(issuer: str) -> str | None:
    url = issuer.rstrip("/") + "/.well-known/openid-configuration"
    try:
        with urllib.request.urlopen(url, timeout=10) as response:
            payload = json.loads(response.read())
    except (urllib.error.URLError, json.JSONDecodeError) as exc:
        return f"{issuer}: discovery failed: {exc}"
    if payload.get("issuer") != issuer.rstrip("/"):
        return f"{issuer}: discovery issuer={payload.get('issuer')!r}"
    return None


def check_platform(url: str, token: str) -> str | None:
    request = urllib.request.Request(
        url.rstrip("/") + "/platform/v1/health",
        headers={"Authorization": f"Bearer {token}"},
    )
    try:
        with urllib.request.urlopen(request, timeout=10) as response:
            if response.status != 200:
                return f"platform health status={response.status}"
    except urllib.error.HTTPError as exc:
        return f"platform health HTTP {exc.code}"
    except urllib.error.URLError as exc:
        return f"platform health failed: {exc}"
    return None


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--database-url", default=os.environ.get("DEVMASTER_DATABASE_URL", ""))
    parser.add_argument("--runtime-role", default="devmaster_app")
    parser.add_argument("--control-role", default="devmaster_control")
    parser.add_argument("--relay-role", default="devmaster_relay")
    parser.add_argument("--issuer", action="append", default=[])
    parser.add_argument("--platform-url", default=os.environ.get("DEVMASTER_PLATFORM_URL", ""))
    parser.add_argument("--platform-token", default=os.environ.get("DEVMASTER_PLATFORM_TOKEN", ""))
    parser.add_argument("--production", action="store_true")
    args = parser.parse_args()

    problems: list[str] = []
    if not args.database_url:
        problems.append("--database-url (or DEVMASTER_DATABASE_URL) is required")
    else:
        expected = latest_migration()
        code, out, err = psql(args.database_url,
                              "SELECT version FROM atlas_schema_revisions.atlas_schema_revisions ORDER BY version DESC LIMIT 1;")
        if code != 0:
            problems.append(f"migration ledger unreadable: {err}")
        elif out != expected:
            problems.append(f"migration version={out} expected={expected}")
        else:
            print(f"PASS migration version={out}")

        code, out, err = psql(args.database_url, f"""
            SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = '{args.runtime_role}';
            SELECT rolbypassrls FROM pg_roles WHERE rolname = '{args.relay_role}';
            SELECT 1 FROM pg_roles WHERE rolname = '{args.control_role}';
        """)
        rows = [row for row in out.splitlines() if row]
        if code != 0 or len(rows) != 3:
            problems.append(f"role check failed: {err or out}")
        else:
            superuser, bypass = rows[0].split("|")
            relay_bypass = rows[1]
            if superuser != "f" or bypass != "f":
                problems.append(f"runtime role {args.runtime_role} super={superuser} bypass={bypass}")
            if relay_bypass != "t":
                problems.append(f"relay role {args.relay_role} must have BYPASSRLS")
            if not problems:
                print(f"PASS roles runtime={args.runtime_role} control={args.control_role} relay={args.relay_role}")

        inventory = subprocess.run(
            [sys.executable, "scripts/check_saas_tenancy_inventory.py",
             "--database-url", args.database_url, "--fail-on-known"],
            capture_output=True, text=True,
        )
        if inventory.returncode != 0:
            problems.append("tenancy inventory failed:\n" + (inventory.stdout + inventory.stderr).strip())
        else:
            print("PASS tenancy inventory")

    for issuer in args.issuer:
        issue = check_issuer(issuer)
        if issue:
            problems.append(issue)
        else:
            print(f"PASS issuer {issuer}")

    if args.production:
        if args.issuer == []:
            problems.append("production requires at least one --issuer")
        if len(os.environ.get("DEVMASTER_BFF_SECRET", "")) < 32:
            problems.append("DEVMASTER_BFF_SECRET must be at least 32 chars in production")
        if not args.platform_url.startswith("https://"):
            problems.append("platform url must be https in production")
        if not args.platform_token:
            problems.append("platform token is required in production")

    if args.platform_url:
        issue = check_platform(args.platform_url, args.platform_token)
        if issue:
            problems.append(issue)
        else:
            print(f"PASS platform health {args.platform_url}")

    if problems:
        for problem in problems:
            print(f"FAIL: {problem}", file=sys.stderr)
        return 1
    print("PASS SaaS preflight")
    return 0


if __name__ == "__main__":
    sys.exit(main())
