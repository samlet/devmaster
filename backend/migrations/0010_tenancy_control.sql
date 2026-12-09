-- 0010_tenancy_control.sql
-- P1：租户根、成员关系与外部系统映射。
--
-- 四张表都是控制面：不开 RLS，运行角色只应读 organizations / organization_members
-- （认证时解析租户用），不应写。真正的控制面角色与 DSN 在 P2 拆。
--
-- 现有单租户数据只有一个组织 000...001；这里只登记它，不猜 Keycloak 映射：
-- 生产租户由平台开户写入；本地开发由 scripts/seed-local-tenant.sql 补成员。

CREATE TABLE organizations (
    id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    code               text NOT NULL UNIQUE,
    name               text NOT NULL,
    status             text NOT NULL DEFAULT 'ACTIVE'
                       CHECK (status IN ('ACTIVE', 'SUSPENDED', 'ARCHIVED')),
    keycloak_issuer    text,
    keycloak_org_id    uuid,
    keycloak_org_alias text,
    plan               text NOT NULL DEFAULT 'standard',
    purge_after        timestamptz,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),

    CONSTRAINT organizations_code_shape
        CHECK (code ~ '^[a-z0-9][a-z0-9-]{1,62}$'),
    CONSTRAINT organizations_kc_org_unique
        UNIQUE (keycloak_issuer, keycloak_org_id)
);

CREATE TABLE organization_members (
    organization_id uuid NOT NULL REFERENCES organizations (id) ON DELETE RESTRICT,
    issuer          text NOT NULL,
    subject         text NOT NULL,
    anchor_id       text,
    roles           text[] NOT NULL DEFAULT '{}',
    status          text NOT NULL DEFAULT 'ACTIVE'
                    CHECK (status IN ('ACTIVE', 'SUSPENDED')),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (organization_id, issuer, subject),
    CONSTRAINT organization_members_roles_check
        CHECK (roles <@ ARRAY[
            'DEV_ADMIN', 'DEV_LEAD', 'DEV_MEMBER', 'DEV_VIEWER', 'RELEASE_APPROVER'
        ]::text[])
);

CREATE INDEX organization_members_subject_idx
    ON organization_members (issuer, subject);

CREATE TABLE organization_external_refs (
    organization_id uuid NOT NULL REFERENCES organizations (id) ON DELETE RESTRICT,
    system          text NOT NULL,
    external_id     text NOT NULL,
    secret_ref      text,
    updated_at      timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (organization_id, system),
    UNIQUE (system, external_id),
    CONSTRAINT organization_external_refs_system_not_blank CHECK (btrim(system) <> ''),
    CONSTRAINT organization_external_refs_external_id_not_blank CHECK (btrim(external_id) <> '')
);

CREATE TABLE organization_repos (
    organization_id    uuid NOT NULL REFERENCES organizations (id) ON DELETE RESTRICT,
    repo_full_name     text NOT NULL UNIQUE,
    webhook_secret_ref text NOT NULL,
    active             boolean NOT NULL DEFAULT true,

    PRIMARY KEY (organization_id, repo_full_name),
    CONSTRAINT organization_repos_repo_not_blank CHECK (btrim(repo_full_name) <> '')
);

INSERT INTO organizations (id, code, name, status)
VALUES ('00000000-0000-0000-0000-000000000001', 'devmaster-local', 'Devmaster Local', 'ACTIVE')
ON CONFLICT (id) DO NOTHING;

COMMENT ON TABLE organizations IS '租户根：控制面，不开 RLS；code 是跨系统租户键';
COMMENT ON TABLE organization_members IS '租户成员关系与租户内角色：控制面，不开 RLS';
COMMENT ON TABLE organization_external_refs IS '租户到 artifact/approver/ppm/notify 的显式映射';
COMMENT ON TABLE organization_repos IS 'Gitea repo → 租户映射与 webhook secret 引用';
