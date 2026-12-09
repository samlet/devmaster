#!/usr/bin/env bash
# 创建 devmaster 的 owner / runtime / control / relay 角色与两个数据库。
#
# 为什么要四个角色：
#   devmaster_owner   拥有表，跑迁移（RLS 对 owner 默认失效，迁移里用了 FORCE）。
#   devmaster_app     运行时角色，非 owner、非 superuser，真正受 RLS 约束。
#   devmaster_control 读/写租户根、成员关系与平台表；不碰业务事实。
#   devmaster_relay   唯一跨租户角色（BYPASSRLS），只授 outbox 的 SELECT/UPDATE。
# 运行时直接用 owner 或超管连库，RLS 会静默失效，组织隔离就只是纸面约定。
set -euo pipefail

PSQL_DB="${PSQL_DB:-postgres}"
OWNER_ROLE="${OWNER_ROLE:-devmaster_owner}"
APP_ROLE="${APP_ROLE:-devmaster_app}"
CONTROL_ROLE="${CONTROL_ROLE:-devmaster_control}"
RELAY_ROLE="${RELAY_ROLE:-devmaster_relay}"
DBS="${DBS:-devmaster_dev devmaster_test}"

role_exists() {
    psql -d "$PSQL_DB" -Atqc "SELECT 1 FROM pg_roles WHERE rolname = '$1'" | grep -q 1
}

db_exists() {
    psql -d "$PSQL_DB" -Atqc "SELECT 1 FROM pg_database WHERE datname = '$1'" | grep -q 1
}

for role in "$OWNER_ROLE" "$APP_ROLE" "$CONTROL_ROLE"; do
    if role_exists "$role"; then
        echo "role $role already exists"
    else
        psql -d "$PSQL_DB" -v ON_ERROR_STOP=1 -c "CREATE ROLE \"$role\" LOGIN" >/dev/null
        echo "created role $role"
    fi
done

# relay 是唯一允许跨租户的运行时角色：只授 outbox 的 SELECT/UPDATE。
if role_exists "$RELAY_ROLE"; then
    psql -d "$PSQL_DB" -v ON_ERROR_STOP=1 -c "ALTER ROLE \"$RELAY_ROLE\" LOGIN BYPASSRLS" >/dev/null
    echo "role $RELAY_ROLE already exists (ensured LOGIN BYPASSRLS)"
else
    psql -d "$PSQL_DB" -v ON_ERROR_STOP=1 -c "CREATE ROLE \"$RELAY_ROLE\" LOGIN BYPASSRLS" >/dev/null
    echo "created role $RELAY_ROLE (BYPASSRLS)"
fi

for db in $DBS; do
    if db_exists "$db"; then
        echo "database $db already exists"
    else
        createdb -O "$OWNER_ROLE" "$db"
        echo "created database $db owned by $OWNER_ROLE"
    fi
    # public schema 的 owner 通常是建库用户（superuser），迁移角色改不了它的 ACL；
    # 这里以建库用户身份收回 PUBLIC 的 CREATE，只留给迁移角色。
    psql -d "$db" -v ON_ERROR_STOP=1 -q -c "
        REVOKE CREATE ON SCHEMA public FROM PUBLIC;
        REVOKE CREATE ON SCHEMA public FROM \"$APP_ROLE\";
        REVOKE CREATE ON SCHEMA public FROM \"$CONTROL_ROLE\";
        REVOKE CREATE ON SCHEMA public FROM \"$RELAY_ROLE\";
        GRANT CREATE ON SCHEMA public TO \"$OWNER_ROLE\";
    "
done
