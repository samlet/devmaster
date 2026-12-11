-- seed-local-tenant.sql
-- 本地开发：给组织 000...001 补 Keycloak 测试用户的成员关系。
--
-- 生产不要执行这个文件：生产租户由 Cloud Pivot 开户写入（P3），
-- 成员关系由平台开户/管理接口维护。这里只让本地登录在 auth 开启后还能用。
--
-- 用法：
--   psql -d devmaster_dev -v issuer=http://127.0.0.1:18281/realms/devmaster \
--        -v alice_sub=aaaaaaaa-1111-4111-8111-aaaaaaaaaaaa \
--        -v bob_sub=bbbbbbbb-2222-4222-8222-bbbbbbbbbbbb \
--        -v chamber_organization_ref=chamber:local:... \
--        -v chamber_member_ref=ACME-PAPER \
--        -f scripts/seed-local-tenant.sql
--
-- 商会两行是可选的：不给变量时 psql 会把它们展开成空串，下面的
-- NULLIF 让 INSERT 跳过，避免写入空引用（空引用会被读取侧当成"已配置"）。

\set ON_ERROR_STOP on

INSERT INTO organizations (id, code, name, status)
VALUES ('00000000-0000-0000-0000-000000000001', 'devmaster-local', 'Devmaster Local', 'ACTIVE')
ON CONFLICT (id) DO NOTHING;

INSERT INTO organization_external_refs (organization_id, system, external_id)
VALUES
    ('00000000-0000-0000-0000-000000000001', 'ppm', :'company_ref'),
    ('00000000-0000-0000-0000-000000000001', 'approver', :'approver_tenant'),
    ('00000000-0000-0000-0000-000000000001', 'artifact_org', :'artifact_org')
ON CONFLICT (organization_id, system) DO UPDATE
SET external_id = excluded.external_id, updated_at = now();

-- 商会维度（docs/18）：只有两条都给时才写，半套绑定读取侧按未绑定处理。
INSERT INTO organization_external_refs (organization_id, system, external_id)
SELECT '00000000-0000-0000-0000-000000000001', refs.system, refs.external_id
  FROM (VALUES
        ('chamber', NULLIF(:'chamber_organization_ref', '')),
        ('chamber_member', NULLIF(:'chamber_member_ref', ''))
       ) AS refs(system, external_id)
 WHERE refs.external_id IS NOT NULL
   AND :'chamber_organization_ref' <> ''
   AND :'chamber_member_ref' <> ''
ON CONFLICT (organization_id, system) DO UPDATE
SET external_id = excluded.external_id, updated_at = now();

INSERT INTO organization_members (organization_id, issuer, subject, roles, status)
VALUES
    ('00000000-0000-0000-0000-000000000001', :'issuer', :'alice_sub',
     ARRAY['DEV_MEMBER', 'DEV_LEAD'], 'ACTIVE'),
    ('00000000-0000-0000-0000-000000000001', :'issuer', :'bob_sub',
     ARRAY['DEV_MEMBER', 'RELEASE_APPROVER'], 'ACTIVE')
ON CONFLICT (organization_id, issuer, subject) DO UPDATE
SET roles = excluded.roles,
    status = 'ACTIVE',
    updated_at = now();
