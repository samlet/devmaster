-- 场景读面（Business Graph Gateway）与按项目聚合的支撑索引。
--
-- project_code 是自由文本（录入时只 trim），没有规范化，所以按
-- (organization_id, project_code) 精确匹配建索引；部分索引跳过空值，
-- 大量未填项目编号的工作项/工时不会进索引。
CREATE INDEX work_items_org_project_idx
    ON work_items (organization_id, project_code)
    WHERE project_code IS NOT NULL AND btrim(project_code) <> '';

CREATE INDEX work_logs_org_project_idx
    ON work_logs (organization_id, project_code)
    WHERE project_code IS NOT NULL AND btrim(project_code) <> '';
