-- 0015_agent_assignee_type.sql
-- POC-1：把 assignee 的类型显式落库，UI/审计不再靠 issuer 猜。

ALTER TABLE work_items
    ADD COLUMN assignee_type text;

UPDATE work_items
   SET assignee_type = 'HUMAN'
 WHERE assignee_id IS NOT NULL AND assignee_type IS NULL;

ALTER TABLE work_items
    ADD CONSTRAINT work_items_assignee_type_check CHECK (
        (assignee_id IS NULL AND assignee_type IS NULL)
        OR (assignee_id IS NOT NULL AND assignee_type IN ('HUMAN', 'AGENT'))
    );

COMMENT ON COLUMN work_items.assignee_type IS 'HUMAN | AGENT；有 assignee_id 时必填';
