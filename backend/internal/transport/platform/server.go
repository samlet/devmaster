// Package platform 是 Cloud Pivot 调 devmaster 的平台面 HTTP 入口。
//
// 它只做三件事：静态 Bearer 认证、请求形状校验、把动作交给 tenant.Store。
// 租户生命周期与幂等都在 control 库的事务里完成（tenant.Provision/SetStatus）。
package platform

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
)

type Server struct {
	store    *tenant.Store
	exporter *tenant.Exporter
	token    string
	logger   *slog.Logger
}

func New(store *tenant.Store, token string, logger *slog.Logger) *Server {
	return &Server{store: store, token: strings.TrimSpace(token), logger: logger}
}

// WithExporter 注入导出/席位能力；未注入时对应端点返回 503。
func (s *Server) WithExporter(exporter *tenant.Exporter) *Server {
	s.exporter = exporter
	return s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /platform/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	mux.HandleFunc("POST /platform/v1/tenants", s.handleProvision)
	mux.HandleFunc("POST /platform/v1/tenants/{ref}/deactivate", s.handleDeactivate)
	mux.HandleFunc("POST /platform/v1/tenants/{ref}/suspend", s.handleDeactivate)
	mux.HandleFunc("POST /platform/v1/tenants/{ref}/resume", s.handleResume)
	mux.HandleFunc("POST /platform/v1/tenants/{ref}/export", s.handleExport)
	mux.HandleFunc("GET /platform/v1/exports/{ref}", s.handleRedeemExport)
	mux.HandleFunc("GET /platform/v1/tenants/{ref}/usage", s.handleUsage)
	return s.auth(mux)
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.token == "" {
			http.Error(w, "platform api is not configured", http.StatusServiceUnavailable)
			return
		}
		header := strings.TrimSpace(r.Header.Get("Authorization"))
		const prefix = "Bearer "
		if !strings.HasPrefix(header, prefix) ||
			subtle.ConstantTimeCompare([]byte(strings.TrimSpace(header[len(prefix):])), []byte(s.token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleProvision(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	var payload struct {
		TenantRef        string `json:"tenantRef"`
		ProvisionKey     string `json:"provisionKey"`
		Code             string `json:"code"`
		DisplayName      string `json:"displayName"`
		Plan             string `json:"plan"`
		SubscriptionID   string `json:"subscriptionId"`
		CompanyRef       string `json:"companyRef"`
		ApproverTenantID string `json:"approverTenantId"`
		ArtifactOrgID    string `json:"artifactOrgId"`
		// 商会维度（docs/18 §4）：商会组织引用 + 本企业会员码，全有全无。
		ChamberOrganizationRef string `json:"chamberOrganizationRef"`
		ChamberMemberRef       string `json:"chamberMemberRef"`
		Admin                  struct {
			Issuer   string   `json:"issuer"`
			Subjects []string `json:"subjects"`
		} `json:"admin"`
		Keycloak struct {
			OrganizationID string `json:"organizationId"`
			Alias          string `json:"alias"`
		} `json:"keycloak"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	if payload.ProvisionKey == "" {
		payload.ProvisionKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}
	payload.TenantRef = strings.TrimSpace(payload.TenantRef)
	payload.ProvisionKey = strings.TrimSpace(payload.ProvisionKey)
	payload.Code = strings.ToLower(strings.TrimSpace(payload.Code))
	if payload.Code == "" {
		payload.Code = deriveCode(payload.TenantRef)
	}
	if payload.DisplayName == "" {
		payload.DisplayName = payload.Code
	}
	hash := sha256.Sum256(body)
	result, err := s.store.Provision(r.Context(), tenant.ProvisionInput{
		TenantRef:              payload.TenantRef,
		ProvisionKey:           payload.ProvisionKey,
		Code:                   payload.Code,
		DisplayName:            payload.DisplayName,
		Plan:                   payload.Plan,
		SubscriptionID:         payload.SubscriptionID,
		CompanyRef:             payload.CompanyRef,
		ApproverTenantID:       payload.ApproverTenantID,
		ArtifactOrgID:          payload.ArtifactOrgID,
		ChamberOrganizationRef: payload.ChamberOrganizationRef,
		ChamberMemberRef:       payload.ChamberMemberRef,
		AdminIssuer:            payload.Admin.Issuer,
		AdminSubjects:          payload.Admin.Subjects,
		KeycloakOrgID:          payload.Keycloak.OrganizationID,
		KeycloakOrgAlias:       payload.Keycloak.Alias,
		RequestHash:            hash,
		Actor:                  actor(r),
	})
	if err != nil {
		s.writeError(w, err)
		return
	}
	status := http.StatusOK
	if result.Created {
		status = http.StatusCreated
	}
	response := map[string]any{
		"organizationRef": result.Organization.Ref(),
		"code":            result.Organization.Code,
		"status":          result.Organization.Status,
		"tenantRef":       result.TenantRef,
		"created":         result.Created,
	}
	if result.Created {
		// 契约：凭据引用只在首次开户响应里出现；重放只回组织引用。
		response["credentialRef"] = "devmaster:tenant:" + result.Organization.ID.String()
	}
	writeJSON(w, status, response)
}

func (s *Server) handleDeactivate(w http.ResponseWriter, r *http.Request) {
	s.handleStatus(w, r, tenant.StatusSuspended, "SUSPEND")
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	s.handleStatus(w, r, tenant.StatusActive, "RESUME")
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	if s.exporter == nil {
		http.Error(w, "export is not configured", http.StatusServiceUnavailable)
		return
	}
	result, err := s.exporter.Export(r.Context(), r.PathValue("ref"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"exportRef":   result.ID.String(),
		"digest":      result.Digest,
		"counts":      result.Counts,
		"generatedAt": result.GeneratedAt,
		"bytes":       result.Bytes,
		"expiresAt":   result.ExpiresAt,
	})
}

func (s *Server) handleRedeemExport(w http.ResponseWriter, r *http.Request) {
	if s.exporter == nil {
		http.Error(w, "export is not configured", http.StatusServiceUnavailable)
		return
	}
	body, err := s.exporter.Redeem(r.Context(), r.PathValue("ref"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	usage, err := s.store.Usage(r.Context(), r.PathValue("ref"))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"organizationRef": usage.Organization.Ref(),
		"code":            usage.Organization.Code,
		"status":          usage.Organization.Status,
		"seats":           usage.Seats,
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request, status, action string) {
	ref := strings.TrimSpace(r.PathValue("ref"))
	result, changed, err := s.store.SetStatus(r.Context(), ref, status, action, actor(r))
	if err != nil {
		s.writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"organizationRef": result.Organization.Ref(),
		"code":            result.Organization.Code,
		"status":          result.Organization.Status,
		"tenantRef":       result.TenantRef,
		"changed":         changed,
	})
}

func (s *Server) writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, tenant.ErrInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, tenant.ErrNotFound):
		http.Error(w, "tenant not found", http.StatusNotFound)
	case errors.Is(err, tenant.ErrConflict):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, tenant.ErrGone):
		http.Error(w, "export is gone", http.StatusGone)
	case errors.Is(err, tenant.ErrExportTooLarge):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		if s.logger != nil {
			s.logger.Error("platform tenant action failed", slog.String("error", err.Error()))
		}
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// deriveCode 把 Cloud Pivot 的 tenantRef 变成合法的 code：
// tenant_<uuid> → tenant-<uuid>。Cloud Pivot 的最小开户契约不带 code。
func deriveCode(tenantRef string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(tenantRef)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	code := strings.Trim(b.String(), "-")
	if len(code) > 63 {
		code = code[:63]
	}
	return code
}

func actor(r *http.Request) string {
	value := strings.TrimSpace(r.Header.Get("X-Platform-Actor"))
	if value == "" {
		return "platform"
	}
	return value
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// IsLoopback 供 cmd/server 判断非 loopback 是否必须配 TLS。
func IsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
