package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/chamber"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/dbtest"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
)

// stubChamber 记录被问到的参数并回放一个固定结论。
type stubChamber struct {
	verdict chamber.Verdict
	err     error
	orgRef  string
	member  string
	depRef  string
	calls   int
}

func (s *stubChamber) CheckDeployment(_ context.Context, organizationRef, memberRef, deploymentRef string) (chamber.Verdict, error) {
	s.calls++
	s.orgRef, s.member, s.depRef = organizationRef, memberRef, deploymentRef
	return s.verdict, s.err
}

func newChamberServer(t *testing.T, orgID uuid.UUID, stub *stubChamber) *Server {
	t.Helper()
	dbtest.Require(t)
	// 与生产接线一致：tenant.Store 走 control 连接（组织外部映射是控制面表，
	// 运行角色读不到——这是 RLS 之外的另一道权限边界）。
	return &Server{
		tenants:               tenant.NewStore(dbtest.ControlDB(t)),
		chamber:               stub,
		defaultOrganizationID: orgID,
		logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func getChamberRegistration(t *testing.T, server *Server) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.handleChamberRegistration(recorder, httptest.NewRequest(http.MethodGet, "/api/chamber/registration", nil))
	var body map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &body)
	return recorder, body
}

// 未绑定商会的租户不是错误：返回 UNBOUND，前端显示"未绑定"。
// 也不能发网络请求——没绑定就没有要问的东西。
func TestChamberRegistrationReportsUnbound(t *testing.T) {
	dbtest.Cleanup(t)
	orgID := uuid.New()
	dbtest.Organization(t, orgID)
	stub := &stubChamber{}
	server := newChamberServer(t, orgID, stub)

	recorder, body := getChamberRegistration(t, server)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	if body["state"] != "UNBOUND" {
		t.Fatalf("state = %v, want UNBOUND", body["state"])
	}
	if stub.calls != 0 {
		t.Fatalf("chamber was called %d times for an unbound organization", stub.calls)
	}
}

// 三态原样透出，并且请求参数由本仓绑定派生（不是调用方随便给的）。
func TestChamberRegistrationReportsVerdict(t *testing.T) {
	dbtest.Cleanup(t)
	orgID := uuid.New()
	dbtest.Organization(t, orgID)
	chamberOrgRef := "chamber:test:" + uuid.NewString()
	memberRef := "ACME-PAPER"
	if _, err := dbtest.Owner(t).Exec(
		`INSERT INTO organization_external_refs (organization_id, system, external_id)
		 VALUES ($1,'chamber',$2), ($1,'chamber_member',$3)`,
		orgID, chamberOrgRef, memberRef); err != nil {
		t.Fatalf("seed chamber binding: %v", err)
	}

	validUntil := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second)
	stub := &stubChamber{verdict: chamber.Verdict{
		State:            chamber.StateValid,
		MembershipRef:    "chamber-membership:7",
		QualificationRef: "chamber-qualification:9",
		ValidUntil:       &validUntil,
		CheckedAt:        time.Now().UTC(),
	}}
	server := newChamberServer(t, orgID, stub)

	recorder, body := getChamberRegistration(t, server)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	if body["state"] != string(chamber.StateValid) {
		t.Fatalf("state = %v, want VALID", body["state"])
	}
	// 绑定的两个引用必须原样传给 chamber；deploymentRef 由租户 id 派生。
	if stub.orgRef != chamberOrgRef || stub.member != memberRef {
		t.Fatalf("chamber got %q/%q, want the stored binding", stub.orgRef, stub.member)
	}
	if want := "devmaster://org/" + orgID.String(); stub.depRef != want {
		t.Fatalf("deploymentRef = %q, want %q", stub.depRef, want)
	}
	if body["membershipRef"] != "chamber-membership:7" || body["qualificationRef"] != "chamber-qualification:9" {
		t.Fatalf("refs not echoed: %v", body)
	}
	if body["validUntil"] != validUntil.Format(time.RFC3339) {
		t.Fatalf("validUntil = %v, want %s", body["validUntil"], validUntil.Format(time.RFC3339))
	}
}

// INVALID 也要是 200：登记失效是可见的告警，不是请求错误。
func TestChamberRegistrationReportsInvalidAsOK(t *testing.T) {
	dbtest.Cleanup(t)
	orgID := uuid.New()
	dbtest.Organization(t, orgID)
	if _, err := dbtest.Owner(t).Exec(
		`INSERT INTO organization_external_refs (organization_id, system, external_id)
		 VALUES ($1,'chamber','chamber:test:'||$2), ($1,'chamber_member','ACME')`,
		orgID, uuid.NewString()); err != nil {
		t.Fatalf("seed binding: %v", err)
	}
	stub := &stubChamber{verdict: chamber.Verdict{
		State:     chamber.StateInvalid,
		Reason:    "no ACTIVE membership for this enterprise",
		CheckedAt: time.Now().UTC(),
	}}
	server := newChamberServer(t, orgID, stub)

	recorder, body := getChamberRegistration(t, server)
	if recorder.Code != http.StatusOK {
		t.Fatalf("an invalid registration must not be an HTTP error; status = %d", recorder.Code)
	}
	if body["state"] != string(chamber.StateInvalid) {
		t.Fatalf("state = %v, want INVALID", body["state"])
	}
	if body["reason"] != "no ACTIVE membership for this enterprise" {
		t.Fatalf("reason = %v", body["reason"])
	}
}

// 未配置诊断客户端时明确 503，而不是假装"有效"。
func TestChamberRegistrationUnavailableWhenNotConfigured(t *testing.T) {
	dbtest.Cleanup(t)
	orgID := uuid.New()
	dbtest.Organization(t, orgID)
	server := &Server{
		tenants:               tenant.NewStore(dbtest.ControlDB(t)),
		defaultOrganizationID: orgID,
		logger:                slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	recorder, _ := getChamberRegistration(t, server)
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", recorder.Code)
	}
}

// 客户端侧的参数错误（不是 chamber 的结论）要回 400，不能混进三态。
func TestChamberRegistrationBadRequestOnClientError(t *testing.T) {
	dbtest.Cleanup(t)
	orgID := uuid.New()
	dbtest.Organization(t, orgID)
	if _, err := dbtest.Owner(t).Exec(
		`INSERT INTO organization_external_refs (organization_id, system, external_id)
		 VALUES ($1,'chamber','chamber:test:'||$2), ($1,'chamber_member','ACME')`,
		orgID, uuid.NewString()); err != nil {
		t.Fatalf("seed binding: %v", err)
	}
	stub := &stubChamber{err: errors.New("organizationRef, memberRef and deploymentRef are required")}
	server := newChamberServer(t, orgID, stub)

	recorder, _ := getChamberRegistration(t, server)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
}
