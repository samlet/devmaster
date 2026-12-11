-- grant-runtime.sql
-- 以 owner 身份执行：把运行时角色 devmaster_app 的权限收到最小集合。
--
-- 不可变表（事件、入站）只给必要的 DML。outbox 的 UPDATE 归 devmaster_relay，
-- 运行角色只 INSERT/SELECT 本组织事件；inbox 保留 UPDATE（状态推进），但收回 DELETE：
-- 删掉一条投递/接收记录等于抹掉"曾经发生过"的证据。

GRANT USAGE ON SCHEMA public TO devmaster_app;
-- 运行时角色不得在 public 建对象：VerifyRuntimeRole 会据此拒绝启动。
-- 0012 迁移做过一次，但 schema 权限是每库一份、迁移只跑一次；新建库后
-- 重新 grant 时这里必须再收一遍，否则新库的 server 起不来。
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
REVOKE CREATE ON SCHEMA public FROM devmaster_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO devmaster_app;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO devmaster_app;

-- 默认只给业务确实需要的 DELETE：当前只有移除工作项链接。
REVOKE DELETE ON ALL TABLES IN SCHEMA public FROM devmaster_app;
GRANT DELETE ON work_item_links TO devmaster_app;
-- claim 释放需要 DELETE；只允许删本租户的租约行（RLS 兜底）。
GRANT DELETE ON work_item_claims TO devmaster_app;

-- append-only 表：DELETE 一律不给；work_logs 的 FOR UPDATE 锁需要 UPDATE 权限，
-- 真正的改写仍被 append-only 触发器拒绝。work_item_events 没有这种锁，UPDATE 也收回。
REVOKE UPDATE, DELETE ON work_item_events FROM devmaster_app;
REVOKE DELETE ON work_logs FROM devmaster_app;

-- outbox：运行角色只写本组织事件、读本组织事件；UPDATE 归 relay。
REVOKE UPDATE, DELETE ON outbox_events FROM devmaster_app;
-- inbox：运行角色推进本组织状态；DELETE 会抹掉已发生事实。
REVOKE DELETE ON inbox_events FROM devmaster_app;

-- P1 控制面表：运行角色只读 organizations / organization_members（认证解析租户用），
-- 其余控制面表一律不授。真正的 control 角色与 DSN 拆分见 docs/11 P2。
REVOKE ALL ON organizations, organization_members,
    organization_external_refs, organization_repos FROM devmaster_app;
GRANT SELECT ON organizations, organization_members TO devmaster_app;

-- control：租户根、成员、外部映射的控制面读写；不碰业务表。
GRANT USAGE ON SCHEMA public TO devmaster_control;
GRANT SELECT, INSERT, UPDATE, DELETE ON
    organizations, organization_members,
    organization_external_refs, organization_repos,
    platform_tenant_provisions, platform_tenant_bindings,
    tenant_export_deliveries, platform_tenant_audit_events
TO devmaster_control;
GRANT USAGE, SELECT ON SEQUENCE platform_tenant_audit_events_id_seq TO devmaster_control;

-- relay：唯一跨租户角色，只授 outbox 的领取与标记。
GRANT USAGE ON SCHEMA public TO devmaster_relay;
GRANT SELECT, UPDATE ON outbox_events TO devmaster_relay;

-- 将来由迁移新建的表默认继承同样的授权。
ALTER DEFAULT PRIVILEGES IN SCHEMA public
    GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO devmaster_app;
ALTER DEFAULT PRIVILEGES IN SCHEMA public
    GRANT USAGE, SELECT ON SEQUENCES TO devmaster_app;
