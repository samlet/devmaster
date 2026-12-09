package tenant_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/dbtest"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
)

func TestResolveOrganizationAndMember(t *testing.T) {
	db := dbtest.DB(t)
	owner := dbtest.Owner(t)
	store := tenant.NewStore(db)
	ctx := context.Background()

	orgID := uuid.New()
	issuer := "https://idp.example.com/realms/orchard"
	keycloakOrgID := uuid.New()
	code := "it-" + orgID.String()[:8]
	subject := "subject-" + orgID.String()[:8]

	_, err := owner.ExecContext(ctx, `
		INSERT INTO organizations (id, code, name, status, keycloak_issuer, keycloak_org_id, keycloak_org_alias)
		VALUES ($1, $2, '集成测试租户', 'ACTIVE', $3, $4, $2)`,
		orgID, code, issuer, keycloakOrgID)
	if err != nil {
		t.Fatalf("insert organization: %v", err)
	}
	t.Cleanup(func() {
		_, _ = owner.ExecContext(context.Background(), `DELETE FROM organizations WHERE id = $1`, orgID)
	})

	org, err := store.ResolveOrganization(ctx, issuer, keycloakOrgID.String(), code)
	if err != nil {
		t.Fatalf("ResolveOrganization: %v", err)
	}
	if org.ID != orgID || org.Code != code || !org.Active() {
		t.Fatalf("org=%+v", org)
	}

	_, err = owner.ExecContext(ctx, `
		INSERT INTO organization_members (organization_id, issuer, subject, roles, status)
		VALUES ($1, $2, $3, ARRAY['DEV_MEMBER', 'DEV_LEAD'], 'ACTIVE')`,
		orgID, issuer, subject)
	if err != nil {
		t.Fatalf("insert member: %v", err)
	}
	t.Cleanup(func() {
		_, _ = owner.ExecContext(context.Background(), `DELETE FROM organization_members WHERE organization_id = $1`, orgID)
	})

	member, err := store.ResolveMember(ctx, orgID, issuer, subject)
	if err != nil {
		t.Fatalf("ResolveMember: %v", err)
	}
	if !member.Active() || len(member.Roles) != 2 || member.Roles[0] != "DEV_MEMBER" {
		t.Fatalf("member=%+v", member)
	}

	if _, err := store.ResolveMember(ctx, orgID, issuer, "missing"); err != tenant.ErrNotFound {
		t.Fatalf("missing member err=%v, want ErrNotFound", err)
	}
}
