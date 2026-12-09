package http

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/dbtest"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
)

func TestGiteaWebhookResolvesTenantByRepo(t *testing.T) {
	dbtest.Require(t)
	dbtest.Cleanup(t)
	control := dbtest.ControlDB(t)
	owner := dbtest.Owner(t)
	orgID := uuid.New()
	dbtest.Organization(t, orgID)
	const repo = "meshadmin/hosp-tenant"
	const secretEnv = "GITEA_TEST_WEBHOOK_SECRET"
	t.Setenv(secretEnv, "tenant-secret")
	if _, err := owner.Exec(
		`INSERT INTO organization_repos (organization_id, repo_full_name, webhook_secret_ref) VALUES ($1,$2,$3)`,
		orgID, repo, secretEnv); err != nil {
		t.Fatalf("insert organization repo: %v", err)
	}

	server := &Server{
		tenants: tenant.NewStore(control),
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	body := []byte(`{"repository":{"full_name":"` + repo + `"}}`)
	gotOrg, gotSecret, status := server.giteaBindingFor(context.Background(), body)
	if status != 0 || gotOrg != orgID || gotSecret != "tenant-secret" {
		t.Fatalf("binding org=%s secret=%q status=%d", gotOrg, gotSecret, status)
	}

	_, _, status = server.giteaBindingFor(context.Background(),
		[]byte(`{"repository":{"full_name":"unknown/repo"}}`))
	if status != 404 {
		t.Fatalf("unknown repo status=%d, want 404", status)
	}
}
