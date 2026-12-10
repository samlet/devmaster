package auth_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/auth"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/config"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/dbtest"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
)

// TestOrchardTokenResolvesTenant 用真实 orchard token 验证：
// discovery → organization claim → organizations 映射 → organization_members 角色。
//
// 需要：
//
//	DEVMASTER_ORCHARD_TOKEN=...（local-idp token --realm orchard --client devmaster-web ...）
//	DEVMASTER_RUN_INTEGRATION=1（控制库）
func TestOrchardTokenResolvesTenant(t *testing.T) {
	dbtest.Require(t)
	token := strings.TrimSpace(os.Getenv("DEVMASTER_ORCHARD_TOKEN"))
	if token == "" {
		t.Skip("set DEVMASTER_ORCHARD_TOKEN to run real orchard token test")
	}
	issuer := "http://localhost:8184/realms/orchard"
	keycloakOrgID := uuid.MustParse("e13172a0-350e-49d9-926c-7f7ad3c14bd3")
	subject := "fc579e00-03d8-4436-989e-3e385fb0d357"

	control := dbtest.ControlDB(t)
	owner := dbtest.Owner(t)
	orgID := uuid.New()
	code := "auth-" + orgID.String()[:8]
	if _, err := owner.Exec(`
		INSERT INTO organizations (id, code, name, status, keycloak_issuer, keycloak_org_id, keycloak_org_alias)
		VALUES ($1, $2, 'Auth 集成测试', 'ACTIVE', $3, $4, 'saleshub-dev')`,
		orgID, code, issuer, keycloakOrgID); err != nil {
		t.Fatalf("insert organization: %v", err)
	}
	t.Cleanup(func() {
		_, _ = owner.Exec(`DELETE FROM organization_members WHERE organization_id = $1`, orgID)
		_, _ = owner.Exec(`DELETE FROM organizations WHERE id = $1`, orgID)
	})
	if _, err := owner.Exec(`
		INSERT INTO organization_members (organization_id, issuer, subject, roles, status)
		VALUES ($1, $2, $3, ARRAY['DEV_MEMBER','DEV_LEAD'], 'ACTIVE')`,
		orgID, issuer, subject); err != nil {
		t.Fatalf("insert member: %v", err)
	}

	authenticator, err := auth.New(context.Background(), config.AuthConfig{
		Enabled: true,
		Issuers: []config.AuthIssuerConfig{{
			Issuer: issuer, Audience: "devmaster-api", Organizations: true,
		}},
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	authenticator.WithTenantResolver(tenant.NewStore(control))

	var captured auth.Principal
	ctx := metadata.NewIncomingContext(context.Background(),
		metadata.Pairs("authorization", "Bearer "+token))
	_, err = authenticator.UnaryInterceptor()(ctx, nil,
		&grpc.UnaryServerInfo{FullMethod: "/dev.v1.ProductService/GetProduct"},
		func(ctx context.Context, _ any) (any, error) {
			principal, ok := auth.PrincipalFrom(ctx)
			if !ok {
				t.Fatal("principal missing")
			}
			captured = principal
			return "ok", nil
		})
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if captured.OrganizationID != orgID || captured.OrganizationCode != code ||
		captured.Issuer != issuer || !captured.HasRole("DEV_MEMBER") {
		t.Fatalf("principal=%+v", captured)
	}
}

// TestOrchardAgentTokenResolvesAgent 用真实 client_credentials service account token
// 验证 agent 身份：organization claim → 本地 AGENT 成员 → Principal.Type=AGENT。
func TestOrchardAgentTokenResolvesAgent(t *testing.T) {
	dbtest.Require(t)
	token := strings.TrimSpace(os.Getenv("DEVMASTER_ORCHARD_AGENT_TOKEN"))
	if token == "" {
		t.Skip("set DEVMASTER_ORCHARD_AGENT_TOKEN to run real orchard agent token test")
	}
	issuer := "http://localhost:8184/realms/orchard"
	keycloakOrgID := uuid.MustParse("e13172a0-350e-49d9-926c-7f7ad3c14bd3")
	subject := "95ac7ea3-0dff-4d5b-8201-531d60791bae"

	control := dbtest.ControlDB(t)
	owner := dbtest.Owner(t)
	orgID := uuid.New()
	code := "agent-" + orgID.String()[:8]
	if _, err := owner.Exec(`
		INSERT INTO organizations (id, code, name, status, keycloak_issuer, keycloak_org_id, keycloak_org_alias)
		VALUES ($1, $2, 'Agent 集成测试', 'ACTIVE', $3, $4, 'saleshub-dev')`,
		orgID, code, issuer, keycloakOrgID); err != nil {
		t.Fatalf("insert organization: %v", err)
	}
	t.Cleanup(func() {
		_, _ = owner.Exec(`DELETE FROM organization_members WHERE organization_id = $1`, orgID)
		_, _ = owner.Exec(`DELETE FROM organizations WHERE id = $1`, orgID)
	})
	if _, err := owner.Exec(`
		INSERT INTO organization_members (organization_id, issuer, subject, principal_type, roles, status)
		VALUES ($1, $2, $3, 'AGENT', ARRAY['AGENT_DEV'], 'ACTIVE')`,
		orgID, issuer, subject); err != nil {
		t.Fatalf("insert agent member: %v", err)
	}

	authenticator, err := auth.New(context.Background(), config.AuthConfig{
		Enabled: true,
		Issuers: []config.AuthIssuerConfig{{
			Issuer: issuer, Audience: "devmaster-api", Organizations: true,
		}},
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	authenticator.WithTenantResolver(tenant.NewStore(control))

	var captured auth.Principal
	ctx := metadata.NewIncomingContext(context.Background(),
		metadata.Pairs("authorization", "Bearer "+token))
	_, err = authenticator.UnaryInterceptor()(ctx, nil,
		&grpc.UnaryServerInfo{FullMethod: "/dev.v1.WorkItemService/ListWorkItems"},
		func(ctx context.Context, _ any) (any, error) {
			principal, ok := auth.PrincipalFrom(ctx)
			if !ok {
				t.Fatal("principal missing")
			}
			captured = principal
			return "ok", nil
		})
	if err != nil {
		t.Fatalf("interceptor: %v", err)
	}
	if captured.OrganizationID != orgID || captured.OrganizationCode != code ||
		captured.Issuer != issuer || captured.Type != "AGENT" || !captured.HasRole("AGENT_DEV") {
		t.Fatalf("principal=%+v", captured)
	}
}
