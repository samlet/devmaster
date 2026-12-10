-- 0014_agent_actors.sql
-- POC-1：AI agent 作为受限研发成员。
--
-- 只加“身份类型 + 受限角色 + assignee issuer + claim 租约 + 审计类型”，
-- 不改现有工作项/事件/工时的业务语义；历史行默认 HUMAN。

-- 1) 成员类型与 agent 角色
ALTER TABLE organization_members
    ADD COLUMN principal_type text NOT NULL DEFAULT 'HUMAN'
    CHECK (principal_type IN ('HUMAN', 'AGENT'));

ALTER TABLE organization_members
    DROP CONSTRAINT organization_members_roles_check;

ALTER TABLE organization_members
    ADD CONSTRAINT organization_members_roles_check CHECK (
        roles <@ ARRAY[
            'DEV_ADMIN', 'DEV_LEAD', 'DEV_MEMBER', 'DEV_VIEWER',
            'RELEASE_APPROVER', 'AGENT_DEV'
        ]::text[]
    );

ALTER TABLE organization_members
    ADD CONSTRAINT organization_members_agent_role_check CHECK (
        (principal_type = 'AGENT' AND roles <@ ARRAY['AGENT_DEV']::text[])
        OR
        (principal_type = 'HUMAN' AND NOT ('AGENT_DEV' = ANY (roles)))
    );

-- 2) assignee 需要 issuer：同一个 sub 在不同 issuer 下不是同一个人
ALTER TABLE work_items
    ADD COLUMN assignee_issuer text;

ALTER TABLE work_items
    ADD CONSTRAINT work_items_assignee_issuer_check
    CHECK (assignee_issuer IS NULL OR assignee_id IS NOT NULL);

CREATE INDEX work_items_org_assignee_idx
    ON work_items (organization_id, assignee_issuer, assignee_id);

-- 3) 审计里能区分人/agent；历史行默认 HUMAN
ALTER TABLE work_item_events
    ADD COLUMN actor_type text NOT NULL DEFAULT 'HUMAN'
        CHECK (actor_type IN ('HUMAN', 'AGENT', 'SYSTEM')),
    ADD COLUMN actor_issuer text;

ALTER TABLE comments
    ADD COLUMN author_type text NOT NULL DEFAULT 'HUMAN'
        CHECK (author_type IN ('HUMAN', 'AGENT', 'SYSTEM')),
    ADD COLUMN author_issuer text;

ALTER TABLE work_logs
    ADD COLUMN author_type text NOT NULL DEFAULT 'HUMAN'
        CHECK (author_type IN ('HUMAN', 'AGENT', 'SYSTEM')),
    ADD COLUMN author_issuer text;

-- 4) claim 租约：一件工作项同时只能有一个有效 claim
CREATE TABLE work_item_claims (
    organization_id uuid NOT NULL,
    work_item_id    uuid NOT NULL,
    agent_issuer    text NOT NULL,
    agent_subject   text NOT NULL,
    lease_token     uuid NOT NULL DEFAULT gen_random_uuid(),
    expires_at      timestamptz NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),

    PRIMARY KEY (organization_id, work_item_id),
    CONSTRAINT work_item_claims_item_fk
        FOREIGN KEY (organization_id, work_item_id)
        REFERENCES work_items (organization_id, id) ON DELETE RESTRICT,
    CONSTRAINT work_item_claims_expiry_check
        CHECK (expires_at > created_at)
);

CREATE INDEX work_item_claims_expiry_idx
    ON work_item_claims (expires_at);

ALTER TABLE work_item_claims ENABLE ROW LEVEL SECURITY;
ALTER TABLE work_item_claims FORCE ROW LEVEL SECURITY;

CREATE POLICY work_item_claims_org ON work_item_claims
    USING (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid)
    WITH CHECK (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid);

-- 5) claim 事件进入 append-only 事件流
ALTER TABLE work_item_events
    DROP CONSTRAINT work_item_events_type_check;

ALTER TABLE work_item_events
    ADD CONSTRAINT work_item_events_type_check CHECK (event_type IN (
        'created', 'transitioned', 'assigned', 'updated', 'linked', 'unlinked',
        'comment.added', 'moved', 'claimed', 'claim.released', 'claim.expired'
    ));

COMMENT ON COLUMN organization_members.principal_type IS 'HUMAN | AGENT；AGENT 只能持有 AGENT_DEV';
COMMENT ON COLUMN work_items.assignee_issuer IS 'assignee_id 的 issuer；agent 分配必填，人类旧数据可空';
COMMENT ON TABLE work_item_claims IS 'agent 任务租约：同一工作项同时最多一个有效 claim';
COMMENT ON COLUMN work_item_events.actor_type IS 'HUMAN | AGENT | SYSTEM；默认 HUMAN 兼容历史';
COMMENT ON COLUMN comments.author_type IS 'HUMAN | AGENT | SYSTEM；默认 HUMAN 兼容历史';
COMMENT ON COLUMN work_logs.author_type IS 'HUMAN | AGENT | SYSTEM；默认 HUMAN 兼容历史';
