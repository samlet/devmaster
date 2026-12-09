-- 0011_rls_hardening.sql
-- P2：把组织隔离从“行级 RLS”加固到“引用也同组织”，并收口三张例外表。
--
-- 本迁移只做数据面。角色/DSN 拆分由 bootstrap-db.sh / grant-runtime.sql 与
-- 进程启动校验配合；outbox relay 必须改用 devmaster_relay（BYPASSRLS）。
--
-- 所有既有数据都属于组织 000...001；新增约束用 NOT VALID + VALIDATE，
-- 避免一次性长锁表。

-- ---------------------------------------------------------------------------
-- 1. 父表补 (organization_id, id) 唯一键，供同组织复合外键引用
-- ---------------------------------------------------------------------------
ALTER TABLE products ADD CONSTRAINT products_org_id_unique UNIQUE (organization_id, id);
ALTER TABLE boards ADD CONSTRAINT boards_org_id_unique UNIQUE (organization_id, id);
ALTER TABLE sprints ADD CONSTRAINT sprints_org_id_unique UNIQUE (organization_id, id);
ALTER TABLE versions ADD CONSTRAINT versions_org_id_unique UNIQUE (organization_id, id);
ALTER TABLE work_logs ADD CONSTRAINT work_logs_org_id_unique UNIQUE (organization_id, id);

-- ---------------------------------------------------------------------------
-- 2. 同组织复合外键
-- ---------------------------------------------------------------------------
ALTER TABLE work_items
    ADD CONSTRAINT work_items_org_product_fk
    FOREIGN KEY (organization_id, product_id) REFERENCES products (organization_id, id) NOT VALID;
ALTER TABLE work_items
    ADD CONSTRAINT work_items_org_parent_fk
    FOREIGN KEY (organization_id, parent_id) REFERENCES work_items (organization_id, id) NOT VALID;
ALTER TABLE work_items
    ADD CONSTRAINT work_items_org_sprint_fk
    FOREIGN KEY (organization_id, sprint_id) REFERENCES sprints (organization_id, id) NOT VALID;
ALTER TABLE work_items
    ADD CONSTRAINT work_items_org_version_fk
    FOREIGN KEY (organization_id, version_id) REFERENCES versions (organization_id, id) NOT VALID;
ALTER TABLE work_items
    ADD CONSTRAINT work_items_org_affects_version_fk
    FOREIGN KEY (organization_id, affects_version_id) REFERENCES versions (organization_id, id) NOT VALID;

ALTER TABLE work_item_events
    ADD CONSTRAINT work_item_events_org_item_fk
    FOREIGN KEY (organization_id, work_item_id) REFERENCES work_items (organization_id, id) NOT VALID;
ALTER TABLE work_item_links
    ADD CONSTRAINT work_item_links_org_from_fk
    FOREIGN KEY (organization_id, from_id) REFERENCES work_items (organization_id, id) NOT VALID;
ALTER TABLE work_item_links
    ADD CONSTRAINT work_item_links_org_to_fk
    FOREIGN KEY (organization_id, to_id) REFERENCES work_items (organization_id, id) NOT VALID;
ALTER TABLE comments
    ADD CONSTRAINT comments_org_item_fk
    FOREIGN KEY (organization_id, work_item_id) REFERENCES work_items (organization_id, id) NOT VALID;

ALTER TABLE boards
    ADD CONSTRAINT boards_org_product_fk
    FOREIGN KEY (organization_id, product_id) REFERENCES products (organization_id, id) NOT VALID;
ALTER TABLE sprints
    ADD CONSTRAINT sprints_org_board_fk
    FOREIGN KEY (organization_id, board_id) REFERENCES boards (organization_id, id) NOT VALID;
ALTER TABLE sprint_scope_events
    ADD CONSTRAINT sprint_scope_events_org_sprint_fk
    FOREIGN KEY (organization_id, sprint_id) REFERENCES sprints (organization_id, id) NOT VALID;
ALTER TABLE sprint_scope_events
    ADD CONSTRAINT sprint_scope_events_org_item_fk
    FOREIGN KEY (organization_id, work_item_id) REFERENCES work_items (organization_id, id) NOT VALID;
ALTER TABLE sprint_snapshots
    ADD CONSTRAINT sprint_snapshots_org_sprint_fk
    FOREIGN KEY (organization_id, sprint_id) REFERENCES sprints (organization_id, id) NOT VALID;

ALTER TABLE versions
    ADD CONSTRAINT versions_org_product_fk
    FOREIGN KEY (organization_id, product_id) REFERENCES products (organization_id, id) NOT VALID;
ALTER TABLE release_records
    ADD CONSTRAINT release_records_org_version_fk
    FOREIGN KEY (organization_id, version_id) REFERENCES versions (organization_id, id) NOT VALID;
ALTER TABLE report_daily_snapshots
    ADD CONSTRAINT report_daily_snapshots_org_product_fk
    FOREIGN KEY (organization_id, product_id) REFERENCES products (organization_id, id) NOT VALID;
ALTER TABLE work_logs
    ADD CONSTRAINT work_logs_org_reversal_fk
    FOREIGN KEY (organization_id, reversal_of) REFERENCES work_logs (organization_id, id) NOT VALID;

ALTER TABLE work_items VALIDATE CONSTRAINT work_items_org_product_fk;
ALTER TABLE work_items VALIDATE CONSTRAINT work_items_org_parent_fk;
ALTER TABLE work_items VALIDATE CONSTRAINT work_items_org_sprint_fk;
ALTER TABLE work_items VALIDATE CONSTRAINT work_items_org_version_fk;
ALTER TABLE work_items VALIDATE CONSTRAINT work_items_org_affects_version_fk;
ALTER TABLE work_item_events VALIDATE CONSTRAINT work_item_events_org_item_fk;
ALTER TABLE work_item_links VALIDATE CONSTRAINT work_item_links_org_from_fk;
ALTER TABLE work_item_links VALIDATE CONSTRAINT work_item_links_org_to_fk;
ALTER TABLE comments VALIDATE CONSTRAINT comments_org_item_fk;
ALTER TABLE boards VALIDATE CONSTRAINT boards_org_product_fk;
ALTER TABLE sprints VALIDATE CONSTRAINT sprints_org_board_fk;
ALTER TABLE sprint_scope_events VALIDATE CONSTRAINT sprint_scope_events_org_sprint_fk;
ALTER TABLE sprint_scope_events VALIDATE CONSTRAINT sprint_scope_events_org_item_fk;
ALTER TABLE sprint_snapshots VALIDATE CONSTRAINT sprint_snapshots_org_sprint_fk;
ALTER TABLE versions VALIDATE CONSTRAINT versions_org_product_fk;
ALTER TABLE release_records VALIDATE CONSTRAINT release_records_org_version_fk;
ALTER TABLE report_daily_snapshots VALIDATE CONSTRAINT report_daily_snapshots_org_product_fk;
ALTER TABLE work_logs VALIDATE CONSTRAINT work_logs_org_reversal_fk;

-- ---------------------------------------------------------------------------
-- 3. 链接唯一键带上组织
-- ---------------------------------------------------------------------------
ALTER TABLE work_item_links DROP CONSTRAINT work_item_links_unique;
ALTER TABLE work_item_links
    ADD CONSTRAINT work_item_links_org_unique
    UNIQUE (organization_id, from_id, to_id, link_type);

-- ---------------------------------------------------------------------------
-- 4. product_counters 补组织列 + RLS
-- ---------------------------------------------------------------------------
ALTER TABLE product_counters ADD COLUMN organization_id uuid;
UPDATE product_counters c
   SET organization_id = p.organization_id
  FROM products p
 WHERE p.id = c.product_id;
DELETE FROM product_counters WHERE organization_id IS NULL;
ALTER TABLE product_counters ALTER COLUMN organization_id SET NOT NULL;
ALTER TABLE product_counters
    ADD CONSTRAINT product_counters_organization_fk
    FOREIGN KEY (organization_id) REFERENCES organizations (id) NOT VALID;
ALTER TABLE product_counters VALIDATE CONSTRAINT product_counters_organization_fk;
CREATE INDEX product_counters_org_idx ON product_counters (organization_id);

ALTER TABLE product_counters ENABLE ROW LEVEL SECURITY;
ALTER TABLE product_counters FORCE ROW LEVEL SECURITY;
CREATE POLICY product_counters_org_isolation ON product_counters
    USING (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid)
    WITH CHECK (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid);

-- ---------------------------------------------------------------------------
-- 5. outbox / inbox 纳入 RLS
--
-- relay 是唯一跨租户角色，必须是独立的 devmaster_relay（BYPASSRLS），
-- 只授 outbox 的 SELECT/UPDATE；运行角色只读/写本组织。
-- ---------------------------------------------------------------------------
ALTER TABLE outbox_events DROP CONSTRAINT outbox_events_event_id_unique;
ALTER TABLE outbox_events
    ADD CONSTRAINT outbox_events_org_event_unique UNIQUE (organization_id, event_id);

ALTER TABLE inbox_events DROP CONSTRAINT inbox_events_source_event_unique;
ALTER TABLE inbox_events
    ADD CONSTRAINT inbox_events_org_source_event_unique
    UNIQUE (organization_id, source_system, event_id);

ALTER TABLE outbox_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE outbox_events FORCE ROW LEVEL SECURITY;
CREATE POLICY outbox_events_org_isolation ON outbox_events
    USING (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid)
    WITH CHECK (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid);

ALTER TABLE inbox_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE inbox_events FORCE ROW LEVEL SECURITY;
CREATE POLICY inbox_events_org_isolation ON inbox_events
    USING (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid)
    WITH CHECK (organization_id = nullif(current_setting('app.organization_id', true), '')::uuid);

-- ---------------------------------------------------------------------------
-- 6. 所有带 organization_id 的业务表补 organizations 外键
-- ---------------------------------------------------------------------------
DO $$
DECLARE
    t text;
    tables text[] := ARRAY[
        'products', 'work_items', 'work_item_events', 'work_item_links', 'comments',
        'boards', 'sprints', 'sprint_scope_events', 'sprint_snapshots',
        'versions', 'release_records', 'work_item_commits', 'work_logs',
        'repo_sync_cursors', 'report_daily_snapshots', 'idempotency_keys',
        'outbox_events', 'inbox_events'
    ];
BEGIN
    FOREACH t IN ARRAY tables LOOP
        EXECUTE format(
            'ALTER TABLE %I ADD CONSTRAINT %I FOREIGN KEY (organization_id) REFERENCES organizations (id) NOT VALID',
            t, t || '_organization_fk');
        EXECUTE format('ALTER TABLE %I VALIDATE CONSTRAINT %I', t, t || '_organization_fk');
    END LOOP;
END;
$$;

COMMENT ON COLUMN product_counters.organization_id IS 'P2 起 product_counters 也按组织隔离';
COMMENT ON TABLE outbox_events IS '跨租户队列：运行角色受 RLS 约束，devmaster_relay 是唯一 BYPASSRLS 角色';
COMMENT ON TABLE inbox_events IS '跨租户入站队列：运行角色受 RLS 约束';
