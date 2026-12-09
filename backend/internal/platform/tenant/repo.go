package tenant

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

type RepoBinding struct {
	Organization     Organization
	RepoFullName     string
	WebhookSecretRef string
}

// ResolveRepo 按 Gitea 的 owner/repo 找租户与 webhook secret 引用。
// secret_ref 是环境变量名，不是密钥本身；调用方按需解析并 fail-closed。
func (s *Store) ResolveRepo(ctx context.Context, repoFullName string) (RepoBinding, error) {
	var (
		out    RepoBinding
		issuer sql.NullString
		orgID  sql.NullString
		alias  sql.NullString
	)
	err := s.db.SQL.QueryRowContext(ctx, `
		SELECT o.id, o.code, o.name, o.status,
		       o.keycloak_issuer, o.keycloak_org_id::text, o.keycloak_org_alias,
		       r.repo_full_name, r.webhook_secret_ref
		  FROM organization_repos r
		  JOIN organizations o ON o.id = r.organization_id
		 WHERE r.repo_full_name = $1 AND r.active = true`,
		repoFullName).
		Scan(&out.Organization.ID, &out.Organization.Code, &out.Organization.Name,
			&out.Organization.Status, &issuer, &orgID, &alias,
			&out.RepoFullName, &out.WebhookSecretRef)
	if errors.Is(err, sql.ErrNoRows) {
		return RepoBinding{}, ErrNotFound
	}
	if err != nil {
		return RepoBinding{}, fmt.Errorf("resolve organization repo: %w", err)
	}
	out.Organization.KeycloakIssuer = issuer.String
	out.Organization.KeycloakOrgAlias = alias.String
	if orgID.Valid && orgID.String != "" {
		parsed, parseErr := uuid.Parse(orgID.String)
		if parseErr != nil {
			return RepoBinding{}, fmt.Errorf("repo %s has invalid keycloak org id: %w", repoFullName, parseErr)
		}
		out.Organization.KeycloakOrgID = parsed
	}
	return out, nil
}
