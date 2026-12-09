package tenant

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/google/uuid"
)

// ListOrganizations 返回全部租户（运维查看用）。
func (s *Store) ListOrganizations(ctx context.Context) ([]Organization, error) {
	return s.listOrganizations(ctx, ``)
}

// ListActiveOrganizations 给批处理/调度器枚举可运行租户。控制面枚举、运行面逐租户。
func (s *Store) ListActiveOrganizations(ctx context.Context) ([]Organization, error) {
	return s.listOrganizations(ctx, `WHERE status = 'ACTIVE'`)
}

func (s *Store) listOrganizations(ctx context.Context, where string) ([]Organization, error) {
	rows, err := s.db.SQL.QueryContext(ctx, `
		SELECT id, code, name, status, keycloak_issuer, keycloak_org_id::text, keycloak_org_alias
		  FROM organizations `+where+`
		 ORDER BY code`)
	if err != nil {
		return nil, fmt.Errorf("list active organizations: %w", err)
	}
	defer rows.Close()

	var organizations []Organization
	for rows.Next() {
		var (
			org    Organization
			issuer sql.NullString
			orgID  sql.NullString
			alias  sql.NullString
		)
		if err := rows.Scan(&org.ID, &org.Code, &org.Name, &org.Status,
			&issuer, &orgID, &alias); err != nil {
			return nil, fmt.Errorf("scan active organization: %w", err)
		}
		org.KeycloakIssuer = issuer.String
		org.KeycloakOrgAlias = alias.String
		if orgID.Valid && orgID.String != "" {
			parsed, parseErr := uuid.Parse(orgID.String)
			if parseErr != nil {
				return nil, fmt.Errorf("organization %s has invalid keycloak_org_id: %w", org.ID, parseErr)
			}
			org.KeycloakOrgID = parsed
		}
		organizations = append(organizations, org)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active organizations: %w", err)
	}
	return organizations, nil
}
