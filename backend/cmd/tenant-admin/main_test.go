package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPlatformAction(t *testing.T) {
	var gotPath, gotAuth, gotActor string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotActor = r.Header.Get("X-Platform-Actor")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"tenantRef":"tenant_1","organizationRef":"org_1","status":"SUSPENDED","changed":true}`))
	}))
	defer server.Close()

	result, err := platformAction(server.URL, "token", "org_1", "deactivate", "cli:test")
	if err != nil {
		t.Fatalf("platformAction: %v", err)
	}
	if gotPath != "/platform/v1/tenants/org_1/deactivate" || gotAuth != "Bearer token" || gotActor != "cli:test" {
		t.Fatalf("request path=%q auth=%q actor=%q", gotPath, gotAuth, gotActor)
	}
	if result["status"] != "SUSPENDED" || result["changed"] != true {
		t.Fatalf("result=%v", result)
	}
}
