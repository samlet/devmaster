// Package tenant 是租户根与成员关系的控制面读取层。
//
// 它只做两件事：按 Keycloak Organization 找本地租户，按
// (organization_id, issuer, subject) 找本地成员与角色。授权判决不在这里，
// 在 transport/auth 的矩阵与各应用服务的领域守卫。
//
// 这些表不开 RLS：它们是跨租户的控制面。运行时角色只被授予
// organizations / organization_members 的 SELECT（见 scripts/grant-runtime.sql），
// 真正的 control 角色与 DSN 拆分在 P2。
package tenant

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/database"
)

var ErrNotFound = errors.New("tenant not found")

const (
	StatusActive    = "ACTIVE"
	StatusSuspended = "SUSPENDED"
	StatusArchived  = "ARCHIVED"
)

type Organization struct {
	ID               uuid.UUID
	Code             string
	Name             string
	Status           string
	KeycloakIssuer   string
	KeycloakOrgID    uuid.UUID
	KeycloakOrgAlias string
}

func (o Organization) Active() bool { return o.Status == StatusActive }

type Membership struct {
	Organization Organization
	Roles        []string
}

type Member struct {
	OrganizationID uuid.UUID
	Issuer         string
	Subject        string
	AnchorID       string
	PrincipalType  string
	Roles          []string
	Status         string
}

func (m Member) Active() bool { return m.Status == StatusActive }

type Store struct {
	db *database.DB
}

func NewStore(db *database.DB) *Store { return &Store{db: db} }

// ResolveOrganization 先按 (issuer, keycloak_org_id) 精确匹配，再按 code 匹配。
// 生产应始终命中第一种；code 回退用于本地/迁移期。
func (s *Store) ResolveOrganization(ctx context.Context, issuer, keycloakOrgID, alias string) (Organization, error) {
	if keycloakOrgID != "" {
		org, err := s.find(ctx, `WHERE keycloak_issuer = $1 AND keycloak_org_id = $2`, issuer, keycloakOrgID)
		if err == nil {
			return org, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return Organization{}, err
		}
	}
	if alias != "" {
		org, err := s.find(ctx, `WHERE code = $1`, alias)
		if err == nil {
			return org, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return Organization{}, err
		}
	}
	return Organization{}, ErrNotFound
}

// GetOrganization 按本地 id 读取。legacy org_ids 没有 Keycloak Organization 映射时，
// auth 用它做一次显式回退；回到 (issuer, subject) 的成员校验仍然必须通过。
func (s *Store) GetOrganization(ctx context.Context, id uuid.UUID) (Organization, error) {
	return s.find(ctx, `WHERE id = $1`, id)
}

// ListMemberships 返回一个 (issuer, subject) 在本地登记的全部有效成员关系。
// 登录/切换组织用；ARCHIVED 组织不返回，SUSPENDED 仍返回（只读登录）。
func (s *Store) ListMemberships(ctx context.Context, issuer, subject string) ([]Membership, error) {
	rows, err := s.db.SQL.QueryContext(ctx, `
		SELECT o.id, o.code, o.name, o.status,
		       o.keycloak_issuer, o.keycloak_org_id::text, o.keycloak_org_alias,
		       array_to_json(m.roles)::text
		  FROM organization_members m
		  JOIN organizations o ON o.id = m.organization_id
		 WHERE m.issuer = $1 AND m.subject = $2
		   AND m.status = 'ACTIVE'
		   AND o.status <> 'ARCHIVED'
		 ORDER BY o.code`, issuer, subject)
	if err != nil {
		return nil, fmt.Errorf("list memberships: %w", err)
	}
	defer rows.Close()

	var memberships []Membership
	for rows.Next() {
		var (
			org      Organization
			issuerNS sql.NullString
			orgIDNS  sql.NullString
			aliasNS  sql.NullString
			rolesRaw string
		)
		if err := rows.Scan(&org.ID, &org.Code, &org.Name, &org.Status,
			&issuerNS, &orgIDNS, &aliasNS, &rolesRaw); err != nil {
			return nil, fmt.Errorf("scan membership: %w", err)
		}
		org.KeycloakIssuer = issuerNS.String
		org.KeycloakOrgAlias = aliasNS.String
		if orgIDNS.Valid && orgIDNS.String != "" {
			parsed, parseErr := uuid.Parse(orgIDNS.String)
			if parseErr != nil {
				return nil, fmt.Errorf("organization %s has invalid keycloak_org_id %q: %w",
					org.ID, orgIDNS.String, parseErr)
			}
			org.KeycloakOrgID = parsed
		}
		var roles []string
		if err := json.Unmarshal([]byte(rolesRaw), &roles); err != nil {
			return nil, fmt.Errorf("decode membership roles: %w", err)
		}
		memberships = append(memberships, Membership{Organization: org, Roles: roles})
	}
	return memberships, rows.Err()
}

func (s *Store) ResolveMember(ctx context.Context, organizationID uuid.UUID, issuer, subject string) (Member, error) {
	var (
		member   Member
		rolesRaw string
	)
	err := s.db.SQL.QueryRowContext(ctx, `
		SELECT organization_id, issuer, subject, coalesce(anchor_id, ''),
		       principal_type, array_to_json(roles)::text, status
		  FROM organization_members
		 WHERE organization_id = $1 AND issuer = $2 AND subject = $3`,
		organizationID, issuer, subject).
		Scan(&member.OrganizationID, &member.Issuer, &member.Subject,
			&member.AnchorID, &member.PrincipalType, &rolesRaw, &member.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return Member{}, ErrNotFound
	}
	if err != nil {
		return Member{}, fmt.Errorf("load organization member: %w", err)
	}
	if err := json.Unmarshal([]byte(rolesRaw), &member.Roles); err != nil {
		return Member{}, fmt.Errorf("decode member roles: %w", err)
	}
	return member, nil
}

func (s *Store) find(ctx context.Context, where string, args ...any) (Organization, error) {
	var (
		org      Organization
		issuer   sql.NullString
		orgID    sql.NullString
		orgAlias sql.NullString
	)
	err := s.db.SQL.QueryRowContext(ctx, `
		SELECT id, code, name, status, keycloak_issuer, keycloak_org_id::text, keycloak_org_alias
		  FROM organizations `+where+` LIMIT 1`, args...).
		Scan(&org.ID, &org.Code, &org.Name, &org.Status, &issuer, &orgID, &orgAlias)
	if errors.Is(err, sql.ErrNoRows) {
		return Organization{}, ErrNotFound
	}
	if err != nil {
		return Organization{}, fmt.Errorf("load organization: %w", err)
	}
	org.KeycloakIssuer = issuer.String
	org.KeycloakOrgAlias = orgAlias.String
	if orgID.Valid && orgID.String != "" {
		parsed, parseErr := uuid.Parse(orgID.String)
		if parseErr != nil {
			return Organization{}, fmt.Errorf("organization %s has invalid keycloak_org_id %q: %w",
				org.ID, orgID.String, parseErr)
		}
		org.KeycloakOrgID = parsed
	}
	return org, nil
}
