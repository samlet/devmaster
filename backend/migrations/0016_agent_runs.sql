-- 0016_agent_runs.sql
-- POC-2：agent 运行台账。一次 claim 对应一次 run；评论/工时仍用 [agent-run:<id>] 关联。

CREATE TABLE agent_runs (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    organization_id uuid NOT NULL,
    work_item_id    uuid NOT NULL,
    agent_issuer    text NOT NULL,
    agent_subject   text NOT NULL,
    status          text NOT NULL DEFAULT 'RUNNING'
                    CHECK (status IN ('RUNNING', 'SUCCEEDED', 'FAILED', 'ABANDONED')),
    command         text NOT NULL,
    exit_code       integer,
    summary         text,
    started_at      timestamptz NOT NULL DEFAULT now(),
    finished_at     timestamptz,

    CONSTRAINT agent_runs_item_fk
        FOREIGN KEY (organization_id, work_item_id)
        REFERENCES work_items (organization_id, id) ON DELETE RESTRICT,
    CONSTRAINT agent_runs_command_not_blank CHECK (btrim(command) <> '')
);

CREATE INDEX agent_runs_item_time_idx
    ON agent_runs (organization_id, work_item_id, started_at DESC);
CREATE INDEX agent_runs_agent_time_idx
    ON agent_runs (organization_id, agent_issuer, agent_subject, started_at DESC);

ALTER TABLE agent_runs ENABLE ROW LEVEL SECURITY;
ALTER TABLE agent_runs FORCE ROW LEVEL SECURITY;

CREATE POLICY agent_runs_org ON agent_runs
    USING (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid)
    WITH CHECK (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid);

COMMENT ON TABLE agent_runs IS 'agent 运行台账：一次 claim 一次 run；评论/工时用 [agent-run:<id>] 关联';
