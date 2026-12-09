-- 0013_platform_tenant.sql
-- P3：Cloud Pivot 平台面的开户幂等账本、租户绑定与审计。
-- 全部是控制面表：不开 RLS，只授 devmaster_control。

CREATE TABLE platform_tenant_provisions (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_ref      text NOT NULL,
    provision_key   text NOT NULL,
    request_hash    bytea NOT NULL,
    organization_id uuid NOT NULL REFERENCES organizations (id) ON DELETE RESTRICT,
    created_at      timestamptz NOT NULL DEFAULT now(),

    UNIQUE (tenant_ref, provision_key),
    CONSTRAINT platform_tenant_provisions_hash_len CHECK (octet_length(request_hash) = 32)
);

CREATE TABLE platform_tenant_bindings (
    tenant_ref         text PRIMARY KEY,
    organization_id    uuid NOT NULL UNIQUE REFERENCES organizations (id) ON DELETE RESTRICT,
    subscription_id    text,
    state              text NOT NULL DEFAULT 'READY'
                       CHECK (state IN ('READY', 'NEEDS_ATTENTION')),
    credential_hash    bytea,
    credential_version integer NOT NULL DEFAULT 0,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT platform_tenant_bindings_ref_not_blank CHECK (btrim(tenant_ref) <> '')
);

CREATE TABLE tenant_export_deliveries (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid NOT NULL REFERENCES organizations (id) ON DELETE RESTRICT,
    digest          bytea NOT NULL,
    counts          jsonb NOT NULL DEFAULT '{}'::jsonb,
    body_ref        text NOT NULL,
    expires_at      timestamptz NOT NULL,
    redeemed_at     timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT tenant_export_deliveries_digest_len CHECK (octet_length(digest) = 32)
);

CREATE TABLE platform_tenant_audit_events (
    id              bigserial PRIMARY KEY,
    organization_id uuid,
    action          text NOT NULL,
    actor           text NOT NULL,
    request_hash    bytea,
    payload         jsonb NOT NULL DEFAULT '{}'::jsonb,
    occurred_at     timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT platform_tenant_audit_action_not_blank CHECK (btrim(action) <> ''),
    CONSTRAINT platform_tenant_audit_actor_not_blank CHECK (btrim(actor) <> '')
);

CREATE INDEX platform_tenant_audit_org_time_idx
    ON platform_tenant_audit_events (organization_id, occurred_at DESC);

COMMENT ON TABLE platform_tenant_provisions IS 'Cloud Pivot 开户幂等账本；同 key 同 hash 返回同一 org';
COMMENT ON TABLE platform_tenant_bindings IS 'tenant_ref ↔ devmaster organization 绑定';
COMMENT ON TABLE platform_tenant_audit_events IS '平台面动作审计：开户/停用/恢复/导出';
