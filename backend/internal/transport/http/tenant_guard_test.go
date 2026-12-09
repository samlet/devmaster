package http

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/dbtest"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
)

func TestTenantGuardRejectsSuspendedWrites(t *testing.T) {
	dbtest.Require(t)
	db := dbtest.DB(t)
	owner := dbtest.Owner(t)
	orgID := uuid.New()
	dbtest.Organization(t, orgID)
	if _, err := owner.Exec(
		`UPDATE organizations SET status = 'SUSPENDED' WHERE id = $1`, orgID); err != nil {
		t.Fatalf("suspend organization: %v", err)
	}

	server := &Server{
		tenants:               tenant.NewStore(db),
		defaultOrganizationID: orgID,
		logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	})
	guard := server.tenantGuard(next)

	recorder := httptest.NewRecorder()
	guard.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/api/products", nil))
	if recorder.Code != http.StatusForbidden || called {
		t.Fatalf("SUSPENDED 写请求应 403，code=%d called=%v", recorder.Code, called)
	}

	recorder = httptest.NewRecorder()
	guard.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/products", nil))
	if recorder.Code != http.StatusNoContent || !called {
		t.Fatalf("SUSPENDED 读请求应放行，code=%d called=%v", recorder.Code, called)
	}
}
