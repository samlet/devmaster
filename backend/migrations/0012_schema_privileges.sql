-- 0012_schema_privileges.sql
-- P2：把 public schema 的 CREATE 从 PUBLIC 收回，只留给迁移角色。
-- 不收回的话 devmaster_app 会通过 PUBLIC 继承 CREATE，启动校验无法证明最小权限。

REVOKE CREATE ON SCHEMA public FROM PUBLIC;
REVOKE CREATE ON SCHEMA public FROM devmaster_app;
REVOKE CREATE ON SCHEMA public FROM devmaster_control;
REVOKE CREATE ON SCHEMA public FROM devmaster_relay;
GRANT CREATE ON SCHEMA public TO devmaster_owner;
