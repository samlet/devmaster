#!/usr/bin/env python3
"""SaaS 租户结构清单检查（devmaster）。

目的：把“哪些表受 RLS 保护、哪些是显式例外、运行角色是否真的受限”
变成一条可复跑的检查，而不是每次靠 grep 迁移文件猜。

检查项：
  1. 所有带 organization_id 的表必须 ENABLE + FORCE RLS，且有策略读 app.organization_id；
  2. 没有 organization_id 的表必须显式登记为控制面/已知例外，不能悄悄漏租户列；
  3. 运行角色必须可登录、非 superuser、无 BYPASSRLS、不是业务表 owner；
  4. 已知债务（outbox/inbox/product_counters 未收口、运行角色仍有 CREATE/DELETE）
     默认只报告，不阻塞；--fail-on-known 时一并失败，用于 P2 收口验收。

用法：
  python3 scripts/check_saas_tenancy_inventory.py
  python3 scripts/check_saas_tenancy_inventory.py --strict
  python3 scripts/check_saas_tenancy_inventory.py --fail-on-known
  DEVMASTER_DATABASE_URL=postgres://... python3 scripts/check_saas_tenancy_inventory.py

连接方式：显式 --database-url，或 libpq 环境变量（PGHOST/PGUSER/...）。
脚本只读，不执行任何 DDL/DML。
"""

from __future__ import annotations

import argparse
import os
import subprocess
import sys
from dataclasses import dataclass, field

# 已知的 RLS 例外：不是“设计正确”，而是 P0 基线上必须显式登记的债务。
# 新增例外必须写理由；P2 收口后这里应该清空（outbox/inbox/product_counters 都补上）。
KNOWN_RLS_EXCEPTIONS = {
    "outbox_events": "relay 跨租户扫描；P2 开 RLS 并改用 devmaster_relay",
    "inbox_events": "consumer/relay 运维表；P2 开 RLS 并按 org 写入",
    "product_counters": "无 organization_id；应用先校验 product 归属；P2 加 org 列",
}

# 控制面/全局表：没有 tenant 维度是设计，不是漏。
GLOBAL_TABLES = {
    "organizations": "租户根（控制面）",
    "organization_members": "租户成员关系（控制面）",
    "organization_external_refs": "外部系统映射（控制面）",
    "organization_repos": "Gitea repo 映射（控制面）",
    "platform_tenant_provisions": "平台开户幂等账本（控制面）",
    "platform_tenant_bindings": "平台租户绑定（控制面）",
    "tenant_export_deliveries": "导出交付记录（控制面）",
    "platform_tenant_audit_events": "平台动作审计（控制面）",
    "atlas_schema_revisions": "Atlas 迁移账本",
    "schema_migrations": "迁移账本（兼容旧工具）",
}


@dataclass
class TableInfo:
    name: str
    rls: bool
    force: bool
    has_org: bool
    policies: list[tuple[str, str, str]] = field(default_factory=list)


def psql(database_url: str | None, sql: str, variables: dict[str, str] | None = None) -> list[list[str]]:
    cmd = ["psql", "-X", "-q", "-A", "-t", "-F", "\t"]
    if database_url:
        cmd += ["-d", database_url]
    for key, value in (variables or {}).items():
        cmd += ["-v", f"{key}={value}"]
    env = os.environ.copy()
    env.setdefault("PGCONNECT_TIMEOUT", "5")
    proc = subprocess.run(cmd, input=sql, capture_output=True, text=True, env=env)
    if proc.returncode != 0:
        raise RuntimeError(proc.stderr.strip() or f"psql exited {proc.returncode}")
    return [line.split("\t") for line in proc.stdout.splitlines() if line]


def as_bool(value: str) -> bool:
    return value.strip().lower() in {"t", "true", "1", "yes"}


def main() -> int:
    parser = argparse.ArgumentParser(description="检查 devmaster 的 SaaS 租户/RLS 结构清单")
    parser.add_argument("--database-url", default=os.environ.get("DEVMASTER_DATABASE_URL", ""),
                        help="psql 连接串；缺省走 libpq 环境变量")
    parser.add_argument("--runtime-role", default=os.environ.get("DEVMASTER_RUNTIME_ROLE", "devmaster_app"),
                        help="运行时角色名（默认 devmaster_app）")
    parser.add_argument("--strict", action="store_true",
                        help="严格模式：未知结构问题一律失败（已知债务仍只报告）")
    parser.add_argument("--fail-on-known", action="store_true",
                        help="已知债务也失败；P2 收口验收用")
    args = parser.parse_args()

    try:
        database = psql(args.database_url, "SELECT current_database();")[0][0]
        table_rows = psql(args.database_url, """
            SELECT c.relname,
                   c.relrowsecurity::text,
                   c.relforcerowsecurity::text,
                   EXISTS (
                       SELECT 1
                         FROM information_schema.columns col
                        WHERE col.table_schema = 'public'
                          AND col.table_name = c.relname
                          AND col.column_name = 'organization_id'
                   )::text
              FROM pg_class c
              JOIN pg_namespace n ON n.oid = c.relnamespace
             WHERE n.nspname = 'public' AND c.relkind = 'r'
             ORDER BY c.relname;
        """)
        policy_rows = psql(args.database_url, """
            SELECT tablename, policyname, coalesce(qual, ''), coalesce(with_check, '')
              FROM pg_policies
             WHERE schemaname = 'public'
             ORDER BY tablename, policyname;
        """)
        role_rows = psql(args.database_url, """
            SELECT rolname, rolsuper::text, rolbypassrls::text, rolcanlogin::text
              FROM pg_roles
             WHERE rolname = :'role';
        """, {"role": args.runtime_role})
        owned_rows = psql(args.database_url, """
            SELECT count(*)::text
              FROM pg_tables
             WHERE schemaname = 'public' AND tableowner = :'role';
        """, {"role": args.runtime_role})
        create_rows = psql(args.database_url,
                           "SELECT has_schema_privilege(:'role', 'public', 'CREATE')::text;",
                           {"role": args.runtime_role})
        delete_rows = psql(args.database_url, """
            SELECT count(*)::text
              FROM information_schema.role_table_grants
             WHERE table_schema = 'public'
               AND grantee = :'role'
               AND privilege_type = 'DELETE';
        """, {"role": args.runtime_role})
    except RuntimeError as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 2

    tables: dict[str, TableInfo] = {}
    for name, rls, force, has_org in table_rows:
        tables[name] = TableInfo(name=name, rls=as_bool(rls), force=as_bool(force), has_org=as_bool(has_org))
    for table_name, policy_name, qual, with_check in policy_rows:
        if table_name in tables:
            tables[table_name].policies.append((policy_name, qual, with_check))

    errors: list[str] = []
    known: list[str] = []
    known_rls: list[str] = []

    for table in sorted(tables.values(), key=lambda item: item.name):
        if table.has_org:
            if not table.rls:
                if table.name in GLOBAL_TABLES:
                    # 控制面表可以有 organization_id（如成员关系），但没有 RLS；
                    # 它们由控制面角色/连接访问，不能混进业务表口径。
                    continue
                if table.name in KNOWN_RLS_EXCEPTIONS:
                    item = f"{table.name}: RLS 未开（{KNOWN_RLS_EXCEPTIONS[table.name]}）"
                    known.append(item)
                    known_rls.append(item)
                else:
                    errors.append(f"{table.name}: 有 organization_id 但未开 RLS")
                continue
            if not table.force:
                errors.append(f"{table.name}: RLS 已开但未 FORCE")
            if not any("app.organization_id" in (qual + with_check) for _, qual, with_check in table.policies):
                errors.append(f"{table.name}: 没有读 app.organization_id 的策略")
            continue

        if table.rls:
            errors.append(f"{table.name}: 开了 RLS 但没有 organization_id")
            continue
        if table.name in KNOWN_RLS_EXCEPTIONS:
            item = f"{table.name}: 无租户列且未开 RLS（{KNOWN_RLS_EXCEPTIONS[table.name]}）"
            known.append(item)
            known_rls.append(item)
        elif table.name in GLOBAL_TABLES:
            continue
        else:
            errors.append(
                f"{table.name}: 既没有 organization_id 也没有登记为控制面表；"
                "如果是租户业务表请补列/RLS，如果是控制面表请登记到 GLOBAL_TABLES 并写理由"
            )

    if not role_rows:
        errors.append(f"运行角色 {args.runtime_role} 不存在")
        role = None
    else:
        role_name, superuser, bypassrls, canlogin = role_rows[0]
        role = {
            "name": role_name,
            "superuser": as_bool(superuser),
            "bypassrls": as_bool(bypassrls),
            "canlogin": as_bool(canlogin),
        }
        if role["superuser"]:
            errors.append(f"运行角色 {role_name}: 是 superuser，RLS 会被绕过")
        if role["bypassrls"]:
            errors.append(f"运行角色 {role_name}: 有 BYPASSRLS")
        if not role["canlogin"]:
            errors.append(f"运行角色 {role_name}: 不可登录")
        if int(owned_rows[0][0]) > 0:
            errors.append(f"运行角色 {role_name}: 拥有 {owned_rows[0][0]} 张 public 表（应为非 owner）")

    create_on_public = as_bool(create_rows[0][0]) if create_rows else False
    delete_grants = int(delete_rows[0][0]) if delete_rows else 0
    if create_on_public:
        known.append("运行角色对 public 有 CREATE（P2 前保留，收口时 REVOKE）")
    if delete_grants:
        known.append(f"运行角色仍有 {delete_grants} 张表的 DELETE 授权（P2 按表收权）")

    print(f"SaaS tenancy inventory: database={database} runtime_role={args.runtime_role}")
    print(
        f"tables={len(tables)} with_org={sum(1 for t in tables.values() if t.has_org)} "
        f"rls={sum(1 for t in tables.values() if t.rls)} forced={sum(1 for t in tables.values() if t.force)}"
    )
    if role:
        print(
            f"role {role['name']}: superuser={str(role['superuser']).lower()} "
            f"bypassrls={str(role['bypassrls']).lower()} canlogin={str(role['canlogin']).lower()} "
            f"owned_tables={owned_rows[0][0]}"
        )
    if known:
        print("known debt:")
        for item in known:
            print(f"  - {item}")
    if errors:
        print("errors:")
        for item in errors:
            print(f"  - {item}")
        return 1

    print("OK: no unknown tenancy structure issues")
    if args.strict and known_rls:
        print("FAIL: --strict set and RLS exceptions remain", file=sys.stderr)
        return 1
    if args.fail_on_known and known:
        print("FAIL: --fail-on-known set and known debt remains", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
