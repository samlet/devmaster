-- 0017_agent_run_links.sql
-- POC-2：run 可幂等重入；评论/工时与 agent_runs 做同组织外键，不再只靠文本前缀。

ALTER TABLE agent_runs
    ADD COLUMN run_key text;

-- agent_runs 是 FORCE RLS；迁移角色没有 app.organization_id，先临时关 FORCE 回填。
ALTER TABLE agent_runs NO FORCE ROW LEVEL SECURITY;

UPDATE agent_runs
   SET run_key = id::text
 WHERE run_key IS NULL;

ALTER TABLE agent_runs FORCE ROW LEVEL SECURITY;

ALTER TABLE agent_runs
    ALTER COLUMN run_key SET NOT NULL;

ALTER TABLE agent_runs
    ADD CONSTRAINT agent_runs_org_id_unique UNIQUE (organization_id, id),
    ADD CONSTRAINT agent_runs_run_key_unique UNIQUE (organization_id, run_key);

ALTER TABLE comments
    ADD COLUMN agent_run_id uuid;

ALTER TABLE comments
    ADD CONSTRAINT comments_agent_run_fk
    FOREIGN KEY (organization_id, agent_run_id)
    REFERENCES agent_runs (organization_id, id) ON DELETE RESTRICT;

ALTER TABLE work_logs
    ADD COLUMN agent_run_id uuid;

ALTER TABLE work_logs
    ADD CONSTRAINT work_logs_agent_run_fk
    FOREIGN KEY (organization_id, agent_run_id)
    REFERENCES agent_runs (organization_id, id) ON DELETE RESTRICT;

CREATE INDEX comments_agent_run_idx
    ON comments (organization_id, agent_run_id)
    WHERE agent_run_id IS NOT NULL;

CREATE INDEX work_logs_agent_run_idx
    ON work_logs (organization_id, agent_run_id)
    WHERE agent_run_id IS NOT NULL;

COMMENT ON COLUMN agent_runs.run_key IS '调用方幂等键；同组织内唯一，重入返回同一 run';
COMMENT ON COLUMN comments.agent_run_id IS 'agent 评论所属运行；同组织外键';
COMMENT ON COLUMN work_logs.agent_run_id IS 'agent 工时所属运行；同组织外键';
