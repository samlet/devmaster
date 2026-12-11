package platform_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/dbtest"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
	platformhttp "github.com/xiaofeiwu/devmaster/backend/internal/transport/platform"
)

func TestProvisionLifecycleIdempotency(t *testing.T) {
	dbtest.Require(t)
	dbtest.Cleanup(t)
	db := dbtest.ControlDB(t)
	store := tenant.NewStore(db)
	server := platformhttp.New(store, "platform-secret", slog.New(slog.NewTextHandler(io.Discard, nil))).
		WithExporter(tenant.NewExporter(store, dbtest.DB(t), t.TempDir()))
	handler := server.Handler()

	code := "it-" + uuid.NewString()[:8]
	tenantRef := "tenant_" + uuid.NewString()
	provisionKey := "sub-" + uuid.NewString() + "/1"
	chamberOrgRef := "chamber:it:" + uuid.NewString()
	memberRef := "IT-MEMBER-" + uuid.NewString()[:8]
	body := func(code string) string {
		payload := map[string]any{
			"tenantRef":        tenantRef,
			"provisionKey":     provisionKey,
			"code":             code,
			"displayName":      "集成测试租户",
			"subscriptionId":   "sub-1",
			"companyRef":       "C001",
			"approverTenantId": "default",
			"artifactOrgId":    "00000000-0000-0000-0000-000000000001",
			// 商会维度：商会组织引用 + 会员企业码，全有全无（docs/18 §4）。
			"chamberOrganizationRef": chamberOrgRef,
			"chamberMemberRef":       memberRef,
			"admin": map[string]any{
				"issuer":   "https://idp.example.com/realms/orchard",
				"subjects": []string{"admin-1"},
			},
		}
		raw, _ := json.Marshal(payload)
		return string(raw)
	}

	recorder, payload := do(t, handler, http.MethodPost, "/platform/v1/tenants", body(code))
	if recorder.Code != http.StatusCreated {
		t.Fatalf("provision status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	if payload["created"] != true || payload["organizationRef"] == "" {
		t.Fatalf("provision payload=%v", payload)
	}
	orgRef := payload["organizationRef"].(string)

	// 商会绑定随开户事务写入（docs/18 §4）；两条引用缺一不可。
	orgID, err := uuid.Parse(strings.TrimPrefix(orgRef, "org_"))
	if err != nil {
		t.Fatalf("provision returned an unparsable organization ref %q: %v", orgRef, err)
	}
	chamberRefs, err := store.ChamberBinding(context.Background(), orgID)
	if err != nil {
		t.Fatalf("chamber binding after provision: %v", err)
	}
	if chamberRefs.OrganizationRef != chamberOrgRef || chamberRefs.MemberRef != memberRef {
		t.Fatalf("chamber binding = %+v, want %s / %s", chamberRefs, chamberOrgRef, memberRef)
	}

	recorder, payload = do(t, handler, http.MethodPost, "/platform/v1/tenants", body(code))
	if recorder.Code != http.StatusOK || payload["created"] != false {
		t.Fatalf("replay status=%d payload=%v", recorder.Code, payload)
	}

	recorder, _ = do(t, handler, http.MethodPost, "/platform/v1/tenants", body(code+"-other"))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("same key different body status=%d", recorder.Code)
	}

	recorder, payload = do(t, handler, http.MethodPost, "/platform/v1/tenants/"+orgRef+"/suspend", "")
	if recorder.Code != http.StatusOK || payload["status"] != tenant.StatusSuspended || payload["changed"] != true {
		t.Fatalf("suspend status=%d payload=%v", recorder.Code, payload)
	}
	recorder, payload = do(t, handler, http.MethodPost, "/platform/v1/tenants/"+orgRef+"/suspend", "")
	if recorder.Code != http.StatusOK || payload["changed"] != false {
		t.Fatalf("repeat deactivate status=%d payload=%v", recorder.Code, payload)
	}
	recorder, payload = do(t, handler, http.MethodPost, "/platform/v1/tenants/"+orgRef+"/resume", "")
	if recorder.Code != http.StatusOK || payload["status"] != tenant.StatusActive || payload["changed"] != true {
		t.Fatalf("resume status=%d payload=%v", recorder.Code, payload)
	}

	recorder, payload = do(t, handler, http.MethodGet, "/platform/v1/tenants/"+orgRef+"/usage", "")
	if recorder.Code != http.StatusOK || payload["seats"] != float64(1) {
		t.Fatalf("usage status=%d payload=%v", recorder.Code, payload)
	}

	recorder, payload = do(t, handler, http.MethodPost, "/platform/v1/tenants/"+orgRef+"/export", "")
	if recorder.Code != http.StatusOK || payload["exportRef"] == "" || payload["digest"] == "" ||
		payload["generatedAt"] == "" || payload["bytes"] == float64(0) {
		t.Fatalf("export status=%d payload=%v", recorder.Code, payload)
	}
	exportRef := payload["exportRef"].(string)

	redeemRequest := httptest.NewRequest(http.MethodGet, "/platform/v1/exports/"+exportRef, nil)
	redeemRequest.Header.Set("Authorization", "Bearer platform-secret")
	redeemRecorder := httptest.NewRecorder()
	handler.ServeHTTP(redeemRecorder, redeemRequest)
	if redeemRecorder.Code != http.StatusOK {
		t.Fatalf("redeem export status=%d body=%s", redeemRecorder.Code, redeemRecorder.Body.String())
	}
	var envelope struct {
		OrganizationRef string          `json:"organizationRef"`
		Digest          string          `json:"digest"`
		Data            json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(redeemRecorder.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode export envelope: %v", err)
	}
	sum := sha256.Sum256(envelope.Data)
	if envelope.OrganizationRef != orgRef || envelope.Digest != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Fatalf("export digest mismatch: ref=%s digest=%s computed=%s", envelope.OrganizationRef, envelope.Digest, hex.EncodeToString(sum[:]))
	}

	recorder, _ = do(t, handler, http.MethodGet, "/platform/v1/exports/"+exportRef, "")
	if recorder.Code != http.StatusGone {
		t.Fatalf("second redeem status=%d, want 410", recorder.Code)
	}
}

func do(t *testing.T, handler http.Handler, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer platform-secret")
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	var payload map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &payload)
	return recorder, payload
}
