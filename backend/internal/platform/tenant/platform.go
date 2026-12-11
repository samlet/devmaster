package tenant

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	ErrConflict = errors.New("tenant conflict")
	ErrInvalid  = errors.New("tenant request invalid")
	codePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,62}$`)
	// chamberOrganizationRefPattern 是 Chamber 签发引用的形态（不解析内部 uuid，
	// 只挡粒度错误：数值 id、org_ref、人类可读 code）。格式见 chamber 仓
	// docs/design/chamber-directory.md。
	chamberOrganizationRefPattern = regexp.MustCompile(
		`^chamber:[a-z0-9][a-z0-9-]{0,31}:[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

type ProvisionInput struct {
	TenantRef        string
	ProvisionKey     string
	Code             string
	DisplayName      string
	Plan             string
	SubscriptionID   string
	CompanyRef       string
	ApproverTenantID string
	ArtifactOrgID    string
	// ChamberOrganizationRef / ChamberMemberRef 是商会维度（docs/18 §3）：
	// 前者是 Chamber 签发的商会组织引用（chamber:<ns>:<uuid>），后者是本企业
	// 在 Chamber 的会员企业码（org_ref）。两者必须同时给或同时不给——半套绑定
	// 看起来像配好了，第一次调准入才失败。
	ChamberOrganizationRef string
	ChamberMemberRef       string
	AdminIssuer            string
	AdminSubjects          []string
	KeycloakOrgID          string
	KeycloakOrgAlias       string
	RequestHash            [32]byte
	Actor                  string
}

type ProvisionResult struct {
	Organization   Organization
	TenantRef      string
	SubscriptionID string
	Created        bool
}

func (o Organization) Ref() string { return "org_" + o.ID.String() }

// Provision 在 control 库的一个事务里完成开户：organization + 初始管理员成员 +
// tenant_ref 绑定 + 幂等账本 + 审计。同 key 同 hash 重放返回同一组织。
func (s *Store) Provision(ctx context.Context, in ProvisionInput) (ProvisionResult, error) {
	if strings.TrimSpace(in.TenantRef) == "" || strings.TrimSpace(in.ProvisionKey) == "" ||
		strings.TrimSpace(in.Code) == "" || strings.TrimSpace(in.AdminIssuer) == "" ||
		len(in.AdminSubjects) == 0 {
		return ProvisionResult{}, fmt.Errorf("%w: tenantRef/provisionKey/code/admin are required", ErrInvalid)
	}
	if !codePattern.MatchString(in.Code) {
		return ProvisionResult{}, fmt.Errorf("%w: code must match %s", ErrInvalid, codePattern.String())
	}
	if strings.TrimSpace(in.KeycloakOrgAlias) != "" && strings.TrimSpace(in.KeycloakOrgAlias) != in.Code {
		return ProvisionResult{}, fmt.Errorf("%w: keycloak alias must equal code", ErrInvalid)
	}
	if strings.TrimSpace(in.Actor) == "" {
		in.Actor = "platform"
	}
	if strings.TrimSpace(in.Plan) == "" {
		in.Plan = "standard"
	}
	// 商会绑定全有全无（docs/18 §4.2）：半套绑定第一次调准入才失败，
	// 是最难排查的形态，所以在开户事务之前就拒。
	chamberOrgRef := strings.TrimSpace(in.ChamberOrganizationRef)
	chamberMemberRef := strings.TrimSpace(in.ChamberMemberRef)
	if (chamberOrgRef == "") != (chamberMemberRef == "") {
		return ProvisionResult{}, fmt.Errorf(
			"%w: chamberOrganizationRef and chamberMemberRef must be given together", ErrInvalid)
	}
	if chamberOrgRef != "" {
		// 引用由 Chamber 签发、我方不解析内部 uuid；只校验形态，防止把
		// 数值 id、org_ref 或 human-readable code 混进来。
		if !chamberOrganizationRefPattern.MatchString(chamberOrgRef) {
			return ProvisionResult{}, fmt.Errorf(
				"%w: chamberOrganizationRef must match chamber:<namespace>:<uuid>", ErrInvalid)
		}
		if len(chamberMemberRef) > 128 || strings.IndexFunc(chamberMemberRef, func(r rune) bool {
			return r < 0x21 || r > 0x7e
		}) >= 0 {
			return ProvisionResult{}, fmt.Errorf(
				"%w: chamberMemberRef must be 1..128 printable ASCII without spaces", ErrInvalid)
		}
	}

	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return ProvisionResult{}, fmt.Errorf("begin provision transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		existingHash []byte
		existingOrg  uuid.UUID
	)
	err = tx.QueryRowContext(ctx, `
		SELECT request_hash, organization_id
		  FROM platform_tenant_provisions
		 WHERE tenant_ref = $1 AND provision_key = $2`,
		in.TenantRef, in.ProvisionKey).Scan(&existingHash, &existingOrg)
	switch {
	case err == nil:
		if !bytes.Equal(existingHash, in.RequestHash[:]) {
			return ProvisionResult{}, fmt.Errorf("%w: provision key reused with a different request", ErrConflict)
		}
		org, err := s.getOrganizationTx(ctx, tx, existingOrg)
		if err != nil {
			return ProvisionResult{}, err
		}
		binding, err := s.getBindingByOrgTx(ctx, tx, existingOrg)
		if err != nil {
			return ProvisionResult{}, err
		}
		return ProvisionResult{
			Organization: org, TenantRef: binding.tenantRef,
			SubscriptionID: binding.subscriptionID, Created: false,
		}, nil
	case !errors.Is(err, sql.ErrNoRows):
		return ProvisionResult{}, fmt.Errorf("load provision ledger: %w", err)
	}

	// 同一个 tenant_ref 已经用另一个 key 开过，不能悄悄换组织。
	var boundOrg uuid.UUID
	err = tx.QueryRowContext(ctx,
		`SELECT organization_id FROM platform_tenant_bindings WHERE tenant_ref = $1`, in.TenantRef).
		Scan(&boundOrg)
	if err == nil {
		return ProvisionResult{}, fmt.Errorf("%w: tenant_ref is already bound to another organization", ErrConflict)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ProvisionResult{}, fmt.Errorf("load tenant binding: %w", err)
	}

	// code 是跨系统租户键，必须全局唯一。
	var codeOrg uuid.UUID
	err = tx.QueryRowContext(ctx, `SELECT id FROM organizations WHERE code = $1`, in.Code).Scan(&codeOrg)
	if err == nil {
		return ProvisionResult{}, fmt.Errorf("%w: organization code %q already exists", ErrConflict, in.Code)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ProvisionResult{}, fmt.Errorf("load organization by code: %w", err)
	}

	var keycloakOrgID any
	if strings.TrimSpace(in.KeycloakOrgID) != "" {
		parsed, parseErr := uuid.Parse(in.KeycloakOrgID)
		if parseErr != nil {
			return ProvisionResult{}, fmt.Errorf("%w: keycloak organization id is not a UUID", ErrInvalid)
		}
		keycloakOrgID = parsed
		err = tx.QueryRowContext(ctx, `
			SELECT id FROM organizations
			 WHERE keycloak_issuer = $1 AND keycloak_org_id = $2`,
			in.AdminIssuer, parsed).Scan(&codeOrg)
		if err == nil {
			return ProvisionResult{}, fmt.Errorf("%w: keycloak organization is already mapped", ErrConflict)
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return ProvisionResult{}, fmt.Errorf("load organization by keycloak id: %w", err)
		}
	}

	orgID := uuid.New()
	var keycloakAlias any
	if strings.TrimSpace(in.KeycloakOrgAlias) != "" {
		keycloakAlias = strings.TrimSpace(in.KeycloakOrgAlias)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO organizations
			(id, code, name, status, keycloak_issuer, keycloak_org_id, keycloak_org_alias, plan)
		VALUES ($1, $2, $3, 'ACTIVE', $4, $5, $6, $7)`,
		orgID, in.Code, in.DisplayName, in.AdminIssuer, keycloakOrgID, keycloakAlias, in.Plan)
	if err != nil {
		return ProvisionResult{}, translateTenantError(err, "insert organization")
	}

	subjects := uniqueNonEmpty(in.AdminSubjects)
	for _, subject := range subjects {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO organization_members (organization_id, issuer, subject, roles, status)
			VALUES ($1, $2, $3, ARRAY['DEV_ADMIN','DEV_MEMBER','DEV_LEAD'], 'ACTIVE')
			ON CONFLICT (organization_id, issuer, subject) DO UPDATE
			SET roles = excluded.roles, status = 'ACTIVE', updated_at = now()`,
			orgID, in.AdminIssuer, subject)
		if err != nil {
			return ProvisionResult{}, fmt.Errorf("insert initial admin: %w", err)
		}
	}

	var subscriptionID any
	if strings.TrimSpace(in.SubscriptionID) != "" {
		subscriptionID = strings.TrimSpace(in.SubscriptionID)
	}
	if strings.TrimSpace(in.ArtifactOrgID) != "" {
		if _, err := uuid.Parse(in.ArtifactOrgID); err != nil {
			return ProvisionResult{}, fmt.Errorf("%w: artifactOrgId is not a UUID", ErrInvalid)
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO organization_external_refs (organization_id, system, external_id)
			VALUES ($1, 'artifact_org', $2)
			ON CONFLICT (organization_id, system) DO UPDATE
			SET external_id = excluded.external_id, updated_at = now()`,
			orgID, strings.TrimSpace(in.ArtifactOrgID))
		if err != nil {
			return ProvisionResult{}, translateTenantError(err, "insert artifact external ref")
		}
	}

	if strings.TrimSpace(in.ApproverTenantID) != "" {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO organization_external_refs (organization_id, system, external_id)
			VALUES ($1, 'approver', $2)
			ON CONFLICT (organization_id, system) DO UPDATE
			SET external_id = excluded.external_id, updated_at = now()`,
			orgID, strings.TrimSpace(in.ApproverTenantID))
		if err != nil {
			return ProvisionResult{}, translateTenantError(err, "insert approver external ref")
		}
	}

	if strings.TrimSpace(in.CompanyRef) != "" {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO organization_external_refs (organization_id, system, external_id)
			VALUES ($1, 'ppm', $2)
			ON CONFLICT (organization_id, system) DO UPDATE
			SET external_id = excluded.external_id, updated_at = now()`,
			orgID, strings.TrimSpace(in.CompanyRef))
		if err != nil {
			return ProvisionResult{}, translateTenantError(err, "insert ppm external ref")
		}
	}

	// 商会维度两条引用：商会组织（哪家商会认的）+ 会员企业（这家企业在商会里是谁）。
	// 缺一条都无法调准入，所以上面已经保证同时给或同时不给。
	if chamberOrgRef != "" {
		for system, externalID := range map[string]string{
			"chamber":        chamberOrgRef,
			"chamber_member": chamberMemberRef,
		} {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO organization_external_refs (organization_id, system, external_id)
				VALUES ($1, $2, $3)
				ON CONFLICT (organization_id, system) DO UPDATE
				SET external_id = excluded.external_id, updated_at = now()`,
				orgID, system, externalID); err != nil {
				return ProvisionResult{}, translateTenantError(err, "insert chamber external ref")
			}
		}
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO platform_tenant_bindings (tenant_ref, organization_id, subscription_id, state)
		VALUES ($1, $2, $3, 'READY')`,
		in.TenantRef, orgID, subscriptionID)
	if err != nil {
		return ProvisionResult{}, translateTenantError(err, "insert tenant binding")
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO platform_tenant_provisions
			(tenant_ref, provision_key, request_hash, organization_id)
		VALUES ($1, $2, $3, $4)`,
		in.TenantRef, in.ProvisionKey, in.RequestHash[:], orgID)
	if err != nil {
		return ProvisionResult{}, translateTenantError(err, "insert provision ledger")
	}

	payload, _ := json.Marshal(map[string]any{
		"tenant_ref":      in.TenantRef,
		"code":            in.Code,
		"subscription_id": in.SubscriptionID,
		"company_ref":     in.CompanyRef,
		"approver_tenant": in.ApproverTenantID,
		"artifact_org":    in.ArtifactOrgID,
		"chamber_org":     chamberOrgRef,
		"chamber_member":  chamberMemberRef,
	})
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO platform_tenant_audit_events
			(organization_id, action, actor, request_hash, payload)
		VALUES ($1, 'PROVISION', $2, $3, $4)`,
		orgID, in.Actor, in.RequestHash[:], payload); err != nil {
		return ProvisionResult{}, fmt.Errorf("insert provision audit: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return ProvisionResult{}, fmt.Errorf("commit provision transaction: %w", err)
	}
	org, err := s.GetOrganization(ctx, orgID)
	if err != nil {
		return ProvisionResult{}, err
	}
	return ProvisionResult{
		Organization: org, TenantRef: in.TenantRef,
		SubscriptionID: in.SubscriptionID, Created: true,
	}, nil
}

// SetStatus 按 tenant_ref 或 org_<uuid> 找到绑定，更新组织状态并写审计。
// 状态已经是目标值时返回 changed=false，不重复写审计。
func (s *Store) SetStatus(ctx context.Context, ref, status, action, actor string) (ProvisionResult, bool, error) {
	if status != StatusActive && status != StatusSuspended && status != StatusArchived {
		return ProvisionResult{}, false, fmt.Errorf("%w: unknown status %q", ErrInvalid, status)
	}
	if strings.TrimSpace(actor) == "" {
		actor = "platform"
	}
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return ProvisionResult{}, false, fmt.Errorf("begin status transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	orgID, tenantRef, subscriptionID, currentStatus, err := s.findBindingTx(ctx, tx, ref)
	if err != nil {
		return ProvisionResult{}, false, err
	}
	if currentStatus == status {
		org, err := s.getOrganizationTx(ctx, tx, orgID)
		if err != nil {
			return ProvisionResult{}, false, err
		}
		return ProvisionResult{Organization: org, TenantRef: tenantRef, SubscriptionID: subscriptionID}, false, nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE organizations SET status = $2, updated_at = now() WHERE id = $1`, orgID, status); err != nil {
		return ProvisionResult{}, false, fmt.Errorf("update organization status: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE platform_tenant_bindings SET updated_at = now() WHERE tenant_ref = $1`, tenantRef); err != nil {
		return ProvisionResult{}, false, fmt.Errorf("touch tenant binding: %w", err)
	}
	payload, _ := json.Marshal(map[string]any{"from": currentStatus, "to": status})
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO platform_tenant_audit_events (organization_id, action, actor, payload)
		VALUES ($1, $2, $3, $4)`,
		orgID, action, actor, payload); err != nil {
		return ProvisionResult{}, false, fmt.Errorf("insert status audit: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ProvisionResult{}, false, fmt.Errorf("commit status transaction: %w", err)
	}
	org, err := s.GetOrganization(ctx, orgID)
	if err != nil {
		return ProvisionResult{}, false, err
	}
	return ProvisionResult{Organization: org, TenantRef: tenantRef, SubscriptionID: subscriptionID}, true, nil
}

type bindingRow struct {
	tenantRef      string
	subscriptionID string
}

func (s *Store) getBindingByOrgTx(ctx context.Context, tx *sql.Tx, orgID uuid.UUID) (bindingRow, error) {
	var out bindingRow
	var sub sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT tenant_ref, subscription_id FROM platform_tenant_bindings
		 WHERE organization_id = $1`, orgID).Scan(&out.tenantRef, &sub)
	if errors.Is(err, sql.ErrNoRows) {
		return bindingRow{}, ErrNotFound
	}
	if err != nil {
		return bindingRow{}, fmt.Errorf("load binding by organization: %w", err)
	}
	out.subscriptionID = sub.String
	return out, nil
}

func (s *Store) findBindingTx(ctx context.Context, tx *sql.Tx, ref string) (uuid.UUID, string, string, string, error) {
	var (
		orgID          uuid.UUID
		tenantRef      string
		subscriptionID sql.NullString
		status         string
	)
	query := `
		SELECT o.id, b.tenant_ref, b.subscription_id, o.status
		  FROM platform_tenant_bindings b
		  JOIN organizations o ON o.id = b.organization_id
		 WHERE b.tenant_ref = $1`
	arg := ref
	if strings.HasPrefix(ref, "org_") {
		id, err := uuid.Parse(strings.TrimPrefix(ref, "org_"))
		if err != nil {
			return uuid.Nil, "", "", "", fmt.Errorf("%w: invalid organization ref", ErrInvalid)
		}
		query = `
			SELECT o.id, b.tenant_ref, b.subscription_id, o.status
			  FROM platform_tenant_bindings b
			  JOIN organizations o ON o.id = b.organization_id
			 WHERE b.organization_id = $1`
		arg = id.String()
	}
	err := tx.QueryRowContext(ctx, query, arg).Scan(&orgID, &tenantRef, &subscriptionID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return uuid.Nil, "", "", "", ErrNotFound
	}
	if err != nil {
		return uuid.Nil, "", "", "", fmt.Errorf("load tenant binding: %w", err)
	}
	return orgID, tenantRef, subscriptionID.String, status, nil
}

func (s *Store) getOrganizationTx(ctx context.Context, tx *sql.Tx, id uuid.UUID) (Organization, error) {
	var (
		org    Organization
		issuer sql.NullString
		orgID  sql.NullString
		alias  sql.NullString
	)
	err := tx.QueryRowContext(ctx, `
		SELECT id, code, name, status, keycloak_issuer, keycloak_org_id::text, keycloak_org_alias
		  FROM organizations WHERE id = $1`, id).
		Scan(&org.ID, &org.Code, &org.Name, &org.Status, &issuer, &orgID, &alias)
	if errors.Is(err, sql.ErrNoRows) {
		return Organization{}, ErrNotFound
	}
	if err != nil {
		return Organization{}, fmt.Errorf("load organization: %w", err)
	}
	org.KeycloakIssuer = issuer.String
	org.KeycloakOrgAlias = alias.String
	if orgID.Valid && orgID.String != "" {
		parsed, parseErr := uuid.Parse(orgID.String)
		if parseErr != nil {
			return Organization{}, fmt.Errorf("organization %s has invalid keycloak_org_id: %w", id, parseErr)
		}
		org.KeycloakOrgID = parsed
	}
	return org, nil
}

func uniqueNonEmpty(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

func translateTenantError(err error, action string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return fmt.Errorf("%w: %s conflicts with an existing row", ErrConflict, action)
	}
	return fmt.Errorf("%s: %w", action, err)
}
