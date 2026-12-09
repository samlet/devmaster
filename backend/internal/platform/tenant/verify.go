package tenant

import (
	"context"
	"fmt"
	"strings"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/database"
)

// controlTables 是允许“有 organization_id 但不启用 RLS”的控制面表。
// 新增控制面表必须同时登记到这里和 scripts/check_saas_tenancy_inventory.py，
// 否则启动校验会把它当成漏隔离的业务表。
var controlTables = map[string]bool{
	"organizations":                true,
	"organization_members":         true,
	"organization_external_refs":   true,
	"organization_repos":           true,
	"platform_tenant_provisions":   true,
	"platform_tenant_bindings":     true,
	"tenant_export_deliveries":     true,
	"platform_tenant_audit_events": true,
}

// VerifyRuntimePolicies 在启动时核对运行库的 RLS 覆盖。
// 它只看结构，不证明行为；行为由 docs/11 §8 的真实双租户矩阵证明。
func VerifyRuntimePolicies(ctx context.Context, db *database.DB) error {
	rows, err := db.SQL.QueryContext(ctx, `
		SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity,
		       EXISTS (
		           SELECT 1 FROM information_schema.columns col
		            WHERE col.table_schema = 'public'
		              AND col.table_name = c.relname
		              AND col.column_name = 'organization_id'
		       )
		  FROM pg_class c
		  JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = 'public' AND c.relkind = 'r'
		 ORDER BY c.relname`)
	if err != nil {
		return fmt.Errorf("list tables for RLS verification: %w", err)
	}
	defer rows.Close()

	var problems []string
	for rows.Next() {
		var (
			name   string
			rls    bool
			force  bool
			hasOrg bool
		)
		if err := rows.Scan(&name, &rls, &force, &hasOrg); err != nil {
			return fmt.Errorf("scan table for RLS verification: %w", err)
		}
		if !hasOrg {
			if rls {
				problems = append(problems, fmt.Sprintf("%s: RLS enabled without organization_id", name))
			}
			continue
		}
		if controlTables[name] {
			continue
		}
		if !rls || !force {
			problems = append(problems, fmt.Sprintf("%s: tenant table must ENABLE + FORCE RLS", name))
			continue
		}
		if err := verifyPolicyReadsOrganization(ctx, db, name); err != nil {
			problems = append(problems, err.Error())
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate tables for RLS verification: %w", err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("tenant RLS verification failed: %s", strings.Join(problems, "; "))
	}
	return nil
}

func verifyPolicyReadsOrganization(ctx context.Context, db *database.DB, table string) error {
	rows, err := db.SQL.QueryContext(ctx, `
		SELECT coalesce(qual, ''), coalesce(with_check, '')
		  FROM pg_policies
		 WHERE schemaname = 'public' AND tablename = $1`, table)
	if err != nil {
		return fmt.Errorf("%s: read policies: %w", table, err)
	}
	defer rows.Close()

	found := false
	for rows.Next() {
		var qual, withCheck string
		if err := rows.Scan(&qual, &withCheck); err != nil {
			return fmt.Errorf("%s: scan policy: %w", table, err)
		}
		if strings.Contains(qual+withCheck, "app.organization_id") {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s: iterate policies: %w", table, err)
	}
	if !found {
		return fmt.Errorf("%s: no policy reads app.organization_id", table)
	}
	return nil
}
