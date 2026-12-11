// Package http 提供运维面（healthz/metrics）、控制台只读面（GET /api/*）
// 与一个写端点（POST /api/releases）。
//
// 读面刻意不引 gRPC-Web/Connect：Next.js 服务端组件直读 JSON，少一层协议转换，
// 也少一份生成物。
//
// 写端点只此一个，用 BFF 签名（HMAC + 时间戳）而不是用户 token：签名证明请求
// 来自我们自己的 Next 服务，用户身份由 BFF 从会话里取后写进请求体，客户端
// 无法伪造。其余写操作仍走 gRPC（带完整鉴权与幂等）。
package http

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	boardapp "github.com/xiaofeiwu/devmaster/backend/internal/board/application"
	giteaapp "github.com/xiaofeiwu/devmaster/backend/internal/gitea/application"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/apperr"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/chamber"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/observability"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
	"github.com/xiaofeiwu/devmaster/backend/internal/product/application"
	"github.com/xiaofeiwu/devmaster/backend/internal/product/domain"
	reportapp "github.com/xiaofeiwu/devmaster/backend/internal/report/application"
	sprintapp "github.com/xiaofeiwu/devmaster/backend/internal/sprint/application"
	sprintdomain "github.com/xiaofeiwu/devmaster/backend/internal/sprint/domain"
	versionapp "github.com/xiaofeiwu/devmaster/backend/internal/version/application"
	versiondomain "github.com/xiaofeiwu/devmaster/backend/internal/version/domain"
	workitemapplication "github.com/xiaofeiwu/devmaster/backend/internal/workitem/application"
	workitemdomain "github.com/xiaofeiwu/devmaster/backend/internal/workitem/domain"
	worklogapplication "github.com/xiaofeiwu/devmaster/backend/internal/worklog/application"
	worklogdomain "github.com/xiaofeiwu/devmaster/backend/internal/worklog/domain"
)

type ProductReader interface {
	List(ctx context.Context, actor application.Actor, filter application.ListFilter) ([]domain.Product, int, error)
}

// ProductWriter 是产品的写端口。产品是低频对象，只开放创建。
type ProductWriter interface {
	Create(ctx context.Context, actor application.Actor, cmd application.CreateCommand) (domain.Product, error)
}

type WorkItemReader interface {
	List(ctx context.Context, actor workitemapplication.Actor, filter workitemapplication.ListFilter) ([]workitemdomain.WorkItem, int, error)
	Get(ctx context.Context, actor workitemapplication.Actor, id uuid.UUID) (workitemdomain.WorkItem, error)
	GetByKey(ctx context.Context, actor workitemapplication.Actor, key string) (workitemdomain.WorkItem, error)
	ListComments(ctx context.Context, actor workitemapplication.Actor, workItemID uuid.UUID) ([]workitemdomain.Comment, error)
	ListLinks(ctx context.Context, actor workitemapplication.Actor, workItemID uuid.UUID) ([]workitemdomain.Link, error)
	ListEvents(ctx context.Context, actor workitemapplication.Actor, workItemID uuid.UUID) ([]workitemapplication.EventRecord, error)
	ListAgentRuns(ctx context.Context, actor workitemapplication.Actor, workItemID uuid.UUID) ([]workitemdomain.AgentRun, error)
}

// WorkItemWriter 是工作项的写端口：创建、编辑、指派、流转。
type WorkItemWriter interface {
	Create(ctx context.Context, actor workitemapplication.Actor, cmd workitemapplication.CreateCommand) (workitemdomain.WorkItem, error)
	Update(ctx context.Context, actor workitemapplication.Actor, cmd workitemapplication.UpdateCommand) (workitemdomain.WorkItem, error)
	Assign(ctx context.Context, actor workitemapplication.Actor, cmd workitemapplication.AssignCommand) (workitemdomain.WorkItem, error)
	Move(ctx context.Context, actor workitemapplication.Actor, cmd workitemapplication.MoveCommand) (workitemdomain.WorkItem, error)
	Transition(ctx context.Context, actor workitemapplication.Actor, cmd workitemapplication.TransitionCommand) (workitemdomain.WorkItem, error)
	AddComment(ctx context.Context, actor workitemapplication.Actor, workItemID uuid.UUID, body string) (workitemdomain.Comment, error)
	AddLink(ctx context.Context, actor workitemapplication.Actor, fromID, toID uuid.UUID, linkType workitemdomain.LinkType) (workitemdomain.Link, error)
	RemoveLink(ctx context.Context, actor workitemapplication.Actor, fromID, toID uuid.UUID, linkType workitemdomain.LinkType) error
}

type SprintReader interface {
	List(ctx context.Context, actor sprintapp.Actor, productID uuid.UUID) ([]sprintdomain.Sprint, error)
	Get(ctx context.Context, actor sprintapp.Actor, sprintID uuid.UUID) (sprintdomain.Sprint, error)
	Stats(ctx context.Context, actor sprintapp.Actor, sprintID uuid.UUID) (sprintdomain.SprintStats, error)
	Burndown(ctx context.Context, actor sprintapp.Actor, sprintID uuid.UUID) ([]sprintdomain.Snapshot, error)
}

// SprintWriter 是冲刺的写端口：创建、开始、结束、范围增删。
type SprintWriter interface {
	Create(ctx context.Context, actor sprintapp.Actor, cmd sprintapp.CreateCommand) (sprintdomain.Sprint, error)
	Start(ctx context.Context, actor sprintapp.Actor, sprintID uuid.UUID, expectedVersion int) (sprintdomain.Sprint, int16, error)
	Close(ctx context.Context, actor sprintapp.Actor, cmd sprintapp.CloseCommand) (sprintdomain.Sprint, error)
	AddItems(ctx context.Context, actor sprintapp.Actor, sprintID uuid.UUID, itemIDs []uuid.UUID) (int, error)
	RemoveItems(ctx context.Context, actor sprintapp.Actor, sprintID uuid.UUID, itemIDs []uuid.UUID) (int, error)
}

type BoardReader interface {
	Get(ctx context.Context, actor boardapp.Actor, productID uuid.UUID, sprintID *uuid.UUID) (boardapp.BoardView, error)
}

type VersionReader interface {
	List(ctx context.Context, actor versionapp.Actor, productID uuid.UUID) ([]versiondomain.Version, error)
}

// VersionWriter 是版本的写端口：创建与挂工作项。
type VersionWriter interface {
	Create(ctx context.Context, actor versionapp.Actor, cmd versionapp.CreateCommand) (versiondomain.Version, error)
	AssignItems(ctx context.Context, actor versionapp.Actor, versionID uuid.UUID, itemIDs []uuid.UUID) (int, error)
}

// ReleaseSubmitter 是提交发布的写端口。
type ReleaseSubmitter interface {
	SubmitRelease(ctx context.Context, actor versionapp.Actor, cmd versionapp.SubmitReleaseCommand) (versiondomain.ReleaseRecord, error)
}

// WorkLogStore 是工时的读写端口。
//
// 工时是 append-only：没有「修改」，只有「记录」和「冲正」（追加一条反向记录）。
type WorkLogStore interface {
	List(ctx context.Context, actor worklogapplication.Actor, filter worklogapplication.ListFilter) ([]worklogdomain.WorkLog, int, error)
	Sum(ctx context.Context, actor worklogapplication.Actor, filter worklogapplication.ListFilter) (int, error)
	Log(ctx context.Context, actor worklogapplication.Actor, cmd worklogapplication.LogCommand) (worklogdomain.WorkLog, error)
	Reverse(ctx context.Context, actor worklogapplication.Actor, workLogID uuid.UUID, minutes *int, note *string) (worklogdomain.WorkLog, error)
}

// SubjectResolver 是主体目录的只读端口（解析 keycloak/<sub> 到锚点）。
type SubjectResolver interface {
	ResolveSubject(ctx context.Context, sourceSystem, issuer, externalID string) (anchorID string, found bool, err error)
}

// ConsoleDeps 是控制台 BFF 通道的依赖：写端点与身份解析。
// 打包传参，以后加控制台能力不必再改构造器签名。
type ConsoleDeps struct {
	Releases  ReleaseSubmitter
	Products  ProductWriter
	Versions  VersionWriter
	Sprints   SprintWriter
	WorkItems WorkItemWriter
	WorkLogs  WorkLogStore
	Subjects  SubjectResolver
	// Tenants 是登录/切换组织用的控制面读取器；未接入时 auth context 返回 503。
	Tenants *tenant.Store
	// Chamber 是商会部署登记诊断客户端；未接入时 /api/chamber/registration 返回 503。
	// 它是**只读诊断**，永远不参与任何写操作的门（docs/18 §5）。
	Chamber   ChamberDiagnoser
	BFFSecret string
}

// ChamberDiagnoser 回答"本租户在商会的部署登记还有效吗"。
// 三态（有效/无效/未知）由实现给出；未知不能被当成无效。
type ChamberDiagnoser interface {
	CheckDeployment(ctx context.Context, organizationRef, memberRef, deploymentRef string) (chamber.Verdict, error)
}

type ReportReader interface {
	CycleTime(ctx context.Context, actor reportapp.Actor, productID *uuid.UUID, from, to time.Time) ([]reportapp.CycleSummary, error)
	Throughput(ctx context.Context, actor reportapp.Actor, productID *uuid.UUID, from, to time.Time) ([]reportapp.ThroughputBucket, error)
	TeamLoad(ctx context.Context, actor reportapp.Actor, productID *uuid.UUID) ([]reportapp.LoadRow, error)
	CFD(ctx context.Context, actor reportapp.Actor, productID *uuid.UUID, from, to time.Time) ([]reportapp.CFDPoint, error)
}

type GiteaInbound interface {
	RecordDelivery(ctx context.Context, organizationID uuid.UUID, deliveryID, eventType string, payload []byte) (bool, error)
	HandlePush(ctx context.Context, organizationID uuid.UUID, repo, branch string, commits []giteaapp.Commit) (int, error)
	HandlePullRequest(ctx context.Context, organizationID uuid.UUID, repo string, pr giteaapp.PullRequest) (int, error)
}

type Server struct {
	products    ProductReader
	workItems   WorkItemReader
	sprints     SprintReader
	board       BoardReader
	versions    VersionReader
	releases    ReleaseSubmitter
	workItemsW  WorkItemWriter
	workLogs    WorkLogStore
	sprintsW    SprintWriter
	productsW   ProductWriter
	versionsW   VersionWriter
	subjects    SubjectResolver
	tenants     *tenant.Store
	chamber     ChamberDiagnoser
	bffSecret   string
	reports     ReportReader
	gitea       GiteaInbound
	giteaSecret string
	giteaOrg    uuid.UUID
	metrics     *observability.Metrics
	health      observability.Health
	logger      *slog.Logger
	// defaultOrganizationID 只在 auth.enabled=false 时使用。
	// 生产环境必须由网关注入 X-Organization-Id，否则只读面会跨组织泄露。
	defaultOrganizationID uuid.UUID
}

func NewServer(products ProductReader, workItems WorkItemReader, sprints SprintReader, board BoardReader, versions VersionReader, reports ReportReader, giteaInbound GiteaInbound, giteaSecret string, giteaOrg uuid.UUID, metrics *observability.Metrics, health observability.Health, logger *slog.Logger, defaultOrganizationID uuid.UUID, console ConsoleDeps) *Server {
	return &Server{
		products:              products,
		workItems:             workItems,
		sprints:               sprints,
		board:                 board,
		versions:              versions,
		releases:              console.Releases,
		workItemsW:            console.WorkItems,
		workLogs:              console.WorkLogs,
		sprintsW:              console.Sprints,
		productsW:             console.Products,
		versionsW:             console.Versions,
		subjects:              console.Subjects,
		tenants:               console.Tenants,
		chamber:               console.Chamber,
		bffSecret:             console.BFFSecret,
		reports:               reports,
		gitea:                 giteaInbound,
		giteaSecret:           giteaSecret,
		giteaOrg:              giteaOrg,
		metrics:               metrics,
		health:                health,
		logger:                logger,
		defaultOrganizationID: defaultOrganizationID,
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/healthz", s.health)
	mux.Handle("/metrics", s.metrics.Handler())
	mux.HandleFunc("POST /api/auth/context", s.handleAuthContext)
	mux.HandleFunc("/api/products", s.handleProducts)
	mux.HandleFunc("GET /api/members", s.handleMembers)
	mux.HandleFunc("GET /api/chamber/registration", s.handleChamberRegistration)
	mux.HandleFunc("/api/work-items", s.handleWorkItems)
	mux.HandleFunc("POST /api/work-items", s.handleCreateWorkItem)
	mux.HandleFunc("GET /api/work-items/{key}", s.handleWorkItemDetail)
	mux.HandleFunc("PATCH /api/work-items/{key}", s.handleUpdateWorkItem)
	mux.HandleFunc("POST /api/work-items/{key}/comments", s.handleAddComment)
	mux.HandleFunc("POST /api/work-items/{key}/links", s.handleAddLink)
	mux.HandleFunc("DELETE /api/work-items/{key}/links", s.handleRemoveLink)
	mux.HandleFunc("/api/work-items/{key}/transition", s.handleTransitionWorkItem)
	mux.HandleFunc("/api/sprints", s.handleSprints)
	mux.HandleFunc("POST /api/sprints", s.handleCreateSprint)
	mux.HandleFunc("POST /api/sprints/{id}/start", s.handleStartSprint)
	mux.HandleFunc("POST /api/sprints/{id}/close", s.handleCloseSprint)
	mux.HandleFunc("POST /api/sprints/{id}/items", s.handleAddSprintItems)
	mux.HandleFunc("DELETE /api/sprints/{id}/items", s.handleRemoveSprintItems)
	mux.HandleFunc("GET /api/sprints/{id}/burndown", s.handleSprintBurndown)
	mux.HandleFunc("POST /api/board/move", s.handleBoardMove)
	mux.HandleFunc("/api/board", s.handleBoard)
	mux.HandleFunc("/api/versions", s.handleVersions)
	mux.HandleFunc("POST /api/products", s.handleCreateProduct)
	mux.HandleFunc("POST /api/versions", s.handleCreateVersion)
	mux.HandleFunc("POST /api/versions/{id}/items", s.handleAssignVersionItems)
	mux.HandleFunc("/api/releases", s.handleSubmitRelease)
	mux.HandleFunc("/api/worklogs", s.handleWorkLogs)
	mux.HandleFunc("POST /api/worklogs/{id}/reverse", s.handleReverseWorkLog)
	mux.HandleFunc("/api/subjects/resolve", s.handleResolveSubject)
	mux.HandleFunc("/api/reports/cycle-time", s.handleCycleTime)
	mux.HandleFunc("/api/reports/throughput", s.handleThroughput)
	mux.HandleFunc("/api/reports/team-load", s.handleTeamLoad)
	mux.HandleFunc("/api/reports/cfd", s.handleCFD)
	mux.HandleFunc("/integrations/gitea/webhook", s.handleGiteaWebhook)
	return cors(s.bffGuard(s.tenantGuard(mux)))
}

// tenantGuard 对控制台写请求检查组织状态：SUSPENDED/ARCHIVED 只读。
// 读请求放行；/api/auth/context 是登录入口，停用租户也必须能登录看只读数据。
func (s *Server) tenantGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") ||
			r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions ||
			r.URL.Path == "/api/auth/context" {
			next.ServeHTTP(w, r)
			return
		}
		organizationID, err := s.organizationFrom(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if s.tenants == nil {
			http.Error(w, "tenant resolver is not configured", http.StatusServiceUnavailable)
			return
		}
		org, err := s.tenants.GetOrganization(r.Context(), organizationID)
		if errors.Is(err, tenant.ErrNotFound) {
			http.Error(w, "organization not found", http.StatusNotFound)
			return
		}
		if err != nil {
			s.logger.Error("load organization for write guard failed", slog.String("error", err.Error()))
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if org.Status != tenant.StatusActive {
			if s.metrics != nil {
				s.metrics.TenantWriteDenied.Inc()
			}
			http.Error(w, "organization is not active (read-only)", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// bffGuard 让所有 /api/* 都经过 BFF 签名校验，读面不再裸奔。
//
// 写 handler 内部仍会再校验一次（它们直接读 body），这里是统一入口：
// - 读面：以前完全没签名，SaaS 下不能再靠"只监听 loopback"兜底；
// - 写面：body 读取后重置，handler 照常解析；
// - OPTIONS 交给 cors 处理，预检不带签名。
func (s *Server) bffGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		if strings.TrimSpace(s.bffSecret) == "" {
			http.Error(w, "bff is not configured", http.StatusServiceUnavailable)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			http.Error(w, "read body failed", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if !s.validBFFSignature(r, body) {
			http.Error(w, "invalid bff signature", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleAuthContext 是登录/切换组织的控制面读取端点：
// 只返回 (issuer, subject) 在本地登记的有效成员关系，不返回 token。
func (s *Server) handleAuthContext(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	if s.tenants == nil {
		http.Error(w, "tenant resolver is not configured", http.StatusServiceUnavailable)
		return
	}
	var payload struct {
		Issuer  string `json:"issuer"`
		Subject string `json:"subject"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	payload.Issuer = strings.TrimSpace(payload.Issuer)
	payload.Subject = strings.TrimSpace(payload.Subject)
	if payload.Issuer == "" || payload.Subject == "" {
		http.Error(w, "issuer and subject are required", http.StatusBadRequest)
		return
	}
	memberships, err := s.tenants.ListMemberships(r.Context(), payload.Issuer, payload.Subject)
	if err != nil {
		s.logger.Error("list tenant memberships failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	type organizationView struct {
		ID     string   `json:"id"`
		Code   string   `json:"code"`
		Name   string   `json:"name"`
		Status string   `json:"status"`
		Roles  []string `json:"roles"`
	}
	items := make([]organizationView, 0, len(memberships))
	for _, membership := range memberships {
		items = append(items, organizationView{
			ID:     membership.Organization.ID.String(),
			Code:   membership.Organization.Code,
			Name:   membership.Organization.Name,
			Status: membership.Organization.Status,
			Roles:  membership.Roles,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"organizations": items})
}

type productView struct {
	ID          string `json:"id"`
	Key         string `json:"key"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Status      string `json:"status"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// handleCreateProduct 建产品。产品是低频对象，只开放创建，不做改删。
func (s *Server) handleCreateProduct(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	var payload struct {
		Key         string `json:"key"`
		Name        string `json:"name"`
		Description string `json:"description"`
		Actor       string `json:"actor"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	product, err := s.productsW.Create(r.Context(), application.Actor{
		Subject: actor, OrganizationID: organizationID,
	}, application.CreateCommand{
		Key:         strings.TrimSpace(payload.Key),
		Name:        strings.TrimSpace(payload.Name),
		Description: strings.TrimSpace(payload.Description),
	})
	if err != nil {
		// 产品 key 唯一：重复时给一句人话，而不是 internal error。
		if strings.Contains(err.Error(), "products_key_key") || strings.Contains(err.Error(), "duplicate key") {
			http.Error(w, "产品 key 已存在，换一个", http.StatusConflict)
			return
		}
		s.writeAppError(w, "create product failed", err)
		return
	}
	s.logger.Info("product created via console",
		slog.String("product_id", product.ID.String()),
		slog.String("key", product.Key), slog.String("actor", actor))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":   product.ID.String(),
		"key":  product.Key,
		"name": product.Name,
	})
}

// handleCreateVersion 建版本。名称在产品内唯一。
func (s *Server) handleCreateVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	var payload struct {
		ProductID      string `json:"product_id"`
		Name           string `json:"name"`
		MilestoneLabel string `json:"milestone_label"`
		PlannedDate    string `json:"planned_date"`
		Actor          string `json:"actor"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	productID, err := uuid.Parse(strings.TrimSpace(payload.ProductID))
	if err != nil {
		http.Error(w, "product_id must be a valid UUID", http.StatusBadRequest)
		return
	}
	cmd := versionapp.CreateCommand{
		ProductID: productID,
		Name:      strings.TrimSpace(payload.Name),
	}
	if label := strings.TrimSpace(payload.MilestoneLabel); label != "" {
		cmd.MilestoneLabel = &label
	}
	if raw := strings.TrimSpace(payload.PlannedDate); raw != "" {
		parsed, parseErr := time.Parse("2006-01-02", raw)
		if parseErr != nil {
			http.Error(w, "planned_date must be YYYY-MM-DD", http.StatusBadRequest)
			return
		}
		cmd.PlannedDate = &parsed
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	version, err := s.versionsW.Create(r.Context(), versionapp.Actor{
		Subject: actor, OrganizationID: organizationID,
	}, cmd)
	if err != nil {
		if strings.Contains(err.Error(), "duplicate key") || strings.Contains(err.Error(), "versions_") {
			http.Error(w, "该产品下已存在同名版本", http.StatusConflict)
			return
		}
		s.writeAppError(w, "create version failed", err)
		return
	}
	s.logger.Info("version created via console",
		slog.String("version_id", version.ID.String()),
		slog.String("name", version.Name), slog.String("actor", actor))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      version.ID.String(),
		"name":    version.Name,
		"status":  string(version.Status),
		"version": int32(version.Version),
	})
}

// handleAssignVersionItems 把工作项挂到版本。用 key 而不是 UUID。
func (s *Server) handleAssignVersionItems(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32*1024))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	versionID, err := uuid.Parse(strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		http.Error(w, "version id must be a valid UUID", http.StatusBadRequest)
		return
	}
	var payload struct {
		ItemKeys []string `json:"item_keys"`
		Actor    string   `json:"actor"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	workItemActor := workitemapplication.Actor{Subject: actor, OrganizationID: organizationID}
	ids, missingKey := s.sprintItemKeys(r, workItemActor, payload.ItemKeys)
	if missingKey != "" {
		http.Error(w, "work item not found: "+missingKey, http.StatusNotFound)
		return
	}
	if len(ids) == 0 {
		http.Error(w, "item_keys is required", http.StatusBadRequest)
		return
	}
	affected, err := s.versionsW.AssignItems(r.Context(), versionapp.Actor{
		Subject: actor, OrganizationID: organizationID,
	}, versionID, ids)
	if err != nil {
		// 版本范围冻结后不能再挂项：这是发布链的关键约束。
		if strings.Contains(err.Error(), "frozen") {
			http.Error(w, "版本范围已冻结（已提交过发布），不能再挂工作项", http.StatusConflict)
			return
		}
		s.writeAppError(w, "assign version items failed", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"affected": affected})
}

func (s *Server) handleProducts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	filter := application.ListFilter{}
	switch strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("status"))) {
	case "":
	case string(domain.StatusActive):
		filter.Status = domain.StatusActive
	case string(domain.StatusArchived):
		filter.Status = domain.StatusArchived
	default:
		http.Error(w, "status must be ACTIVE or ARCHIVED", http.StatusBadRequest)
		return
	}
	filter.Limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
	filter.Offset, _ = strconv.Atoi(r.URL.Query().Get("offset"))

	items, total, err := s.products.List(r.Context(), application.Actor{
		Subject:        "http-readonly",
		OrganizationID: organizationID,
	}, filter)
	if err != nil {
		s.logger.Error("list products failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]productView, 0, len(items))
	for _, item := range items {
		out = append(out, productView{
			ID:          item.ID.String(),
			Key:         item.Key,
			Name:        item.Name,
			Description: item.Description,
			Status:      string(item.Status),
			CreatedAt:   item.CreatedAt.Format(time.RFC3339),
			UpdatedAt:   item.UpdatedAt.Format(time.RFC3339),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": out, "total": total})
}

func (s *Server) organizationFrom(r *http.Request) (uuid.UUID, error) {
	// P1 起：BFF 把组织放进签名覆盖的 header（X-BFF-Organization）。
	if values := r.Header.Values("X-BFF-Organization"); len(values) > 0 {
		raw := strings.TrimSpace(values[0])
		if raw == "" {
			if s.defaultOrganizationID != uuid.Nil {
				return s.defaultOrganizationID, nil
			}
			return uuid.Nil, errors.New("missing X-BFF-Organization")
		}
		return uuid.Parse(raw)
	}
	// 兼容旧调用/本地直连；生产 auth 开启时没有 defaultOrganizationID，会失败。
	if raw := strings.TrimSpace(r.Header.Get("X-Organization-Id")); raw != "" {
		return uuid.Parse(raw)
	}
	if s.defaultOrganizationID != uuid.Nil {
		return s.defaultOrganizationID, nil
	}
	return uuid.Nil, errors.New("missing X-BFF-Organization")
}

// cors 只放行本机控制台。生产必须显式配置来源，不能用通配。
func cors(next http.Handler) http.Handler {
	allowed := map[string]bool{
		"http://127.0.0.1:3031": true,
		"http://localhost:3031": true,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if allowed[origin] {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers",
				"Content-Type, X-BFF-Timestamp, X-BFF-Signature, X-BFF-Organization, X-Organization-Id")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type workItemView struct {
	ID             string `json:"id"`
	Key            string `json:"key"`
	ProductID      string `json:"product_id"`
	Type           string `json:"type"`
	Status         string `json:"status"`
	Resolution     string `json:"resolution"`
	Title          string `json:"title"`
	Priority       string `json:"priority"`
	AssigneeID     string `json:"assignee_id"`
	AssigneeIssuer string `json:"assignee_issuer"`
	AssigneeType   string `json:"assignee_type"`
	ReporterID     string `json:"reporter_id"`
	Version        int32  `json:"version"`
	UpdatedAt      string `json:"updated_at"`
	// NextStatuses 是当前状态下允许流转到的目标，前端据此渲染按钮。
	// 由领域状态机给出，不在前端硬编码——否则状态机一改前端就骗人。
	NextStatuses []string `json:"next_statuses"`
}

func (s *Server) handleMembers(w http.ResponseWriter, r *http.Request) {
	if s.tenants == nil {
		http.Error(w, "tenant resolver is not configured", http.StatusServiceUnavailable)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	members, err := s.tenants.ListMembers(r.Context(), organizationID)
	if err != nil {
		s.logger.Error("list organization members failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]map[string]any, 0, len(members))
	for _, member := range members {
		out = append(out, map[string]any{
			"issuer":         member.Issuer,
			"subject":        member.Subject,
			"principal_type": member.PrincipalType,
			"roles":          member.Roles,
			"status":         member.Status,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"members": out})
}

// handleChamberRegistration 是商会部署登记的**只读诊断**。
//
// 它读本租户的两条绑定（商会组织引用 + 会员企业码），再问 Chamber 这个部署
// 登记是否仍然有效。三态原样透出（VALID / INVALID / UNKNOWN），前端据此显示
// 横幅。刻意不参与任何写操作：登记失效是可见的告警，不是 devmaster 的
// 可用性依赖（docs/18 §5，chamber 红线 7）。
func (s *Server) handleChamberRegistration(w http.ResponseWriter, r *http.Request) {
	if s.chamber == nil || s.tenants == nil {
		http.Error(w, "chamber diagnostics are not configured", http.StatusServiceUnavailable)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	refs, err := s.tenants.ChamberBinding(r.Context(), organizationID)
	if errors.Is(err, tenant.ErrNotFound) {
		// 未绑定不是错误：本租户根本没接商会，前端显示"未绑定"即可。
		writeJSONBody(w, http.StatusOK, map[string]any{
			"state":  "UNBOUND",
			"reason": "this organization has no chamber binding",
		})
		return
	}
	if err != nil {
		s.logger.Error("load chamber binding failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// deploymentRef 由本仓的租户 id 派生：与 chamber 侧登记的
	// devmaster://org/<organizations.id> 同形（docs/18 §1）。
	verdict, err := s.chamber.CheckDeployment(r.Context(), refs.OrganizationRef, refs.MemberRef,
		"devmaster://org/"+organizationID.String())
	if err != nil {
		// 调用方侧错误（ctx 取消等）；Chamber 侧失败已在 verdict 里归为 UNKNOWN。
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	body := map[string]any{
		"state":                  verdict.State,
		"reason":                 verdict.Reason,
		"chamberOrganizationRef": refs.OrganizationRef,
		"memberRef":              refs.MemberRef,
		"deploymentRef":          "devmaster://org/" + organizationID.String(),
		"checkedAt":              verdict.CheckedAt.Format(time.RFC3339),
	}
	if verdict.MembershipRef != "" {
		body["membershipRef"] = verdict.MembershipRef
	}
	if verdict.QualificationRef != "" {
		body["qualificationRef"] = verdict.QualificationRef
	}
	if verdict.ValidUntil != nil {
		body["validUntil"] = verdict.ValidUntil.Format(time.RFC3339)
	}
	writeJSONBody(w, http.StatusOK, body)
}

func writeJSONBody(w http.ResponseWriter, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) handleWorkItems(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	filter := workitemapplication.ListFilter{
		Query: strings.TrimSpace(r.URL.Query().Get("q")),
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("product_id")); raw != "" {
		productID, parseErr := uuid.Parse(raw)
		if parseErr != nil {
			http.Error(w, "product_id must be a valid UUID", http.StatusBadRequest)
			return
		}
		filter.ProductID = &productID
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("type")); raw != "" {
		itemType, parseErr := workitemdomain.ParseType(raw)
		if parseErr != nil {
			http.Error(w, parseErr.Error(), http.StatusBadRequest)
			return
		}
		filter.Type = itemType
	}
	for _, raw := range strings.Split(r.URL.Query().Get("status"), ",") {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		status, parseErr := workitemdomain.ParseStatus(raw)
		if parseErr != nil {
			http.Error(w, parseErr.Error(), http.StatusBadRequest)
			return
		}
		filter.Statuses = append(filter.Statuses, status)
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("assignee_id")); raw != "" {
		filter.AssigneeID = &raw
	}
	filter.Limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
	filter.Offset, _ = strconv.Atoi(r.URL.Query().Get("offset"))

	items, total, err := s.workItems.List(r.Context(), workitemapplication.Actor{
		Subject:        "http-readonly",
		OrganizationID: organizationID,
	}, filter)
	if err != nil {
		s.logger.Error("list work items failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]workItemView, 0, len(items))
	for _, item := range items {
		out = append(out, workItemView{
			ID:           item.ID.String(),
			Key:          item.Key,
			ProductID:    item.ProductID.String(),
			Type:         string(item.Type),
			Status:       string(item.Status),
			Resolution:   resolutionOrEmpty(item.Resolution),
			Title:        item.Title,
			Priority:     priorityLabel(item.Priority),
			AssigneeID:   stringOrEmpty(item.AssigneeID),
			ReporterID:   item.ReporterID,
			Version:      int32(item.Version),
			UpdatedAt:    item.UpdatedAt.Format(time.RFC3339),
			NextStatuses: statusNames(workitemdomain.AllowedTransitions(item.Type, item.Status)),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": out, "total": total})
}

func priorityLabel(value workitemdomain.Priority) string {
	return "P" + strconv.Itoa(int(value))
}

func resolutionOrEmpty(value *workitemdomain.Resolution) string {
	if value == nil {
		return ""
	}
	return string(*value)
}

func stringOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

type sprintView struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Goal            string `json:"goal"`
	State           string `json:"state"`
	StartAt         string `json:"start_at"`
	EndAt           string `json:"end_at"`
	CommittedPoints int32  `json:"committed_points"`
	Version         int32  `json:"version"`
	// Stats 是范围统计（承诺/新增/移除/完成/蔓延率）。
	// 列表页要显示蔓延率，逐个查一次 Stats——冲刺数量少，不做批量查询。
	Stats *sprintStatsView `json:"stats,omitempty"`
}

type sprintStatsView struct {
	CommittedPoints int32   `json:"committed_points"`
	AddedPoints     int32   `json:"added_points"`
	RemovedPoints   int32   `json:"removed_points"`
	CompletedPoints int32   `json:"completed_points"`
	ScopePoints     int32   `json:"scope_points"`
	RemainingPoints int32   `json:"remaining_points"`
	CreepRate       float64 `json:"creep_rate"`
}

// handleCreateSprint 建冲刺。board 由 repo.EnsureDefaultBoard 自动准备。
func (s *Server) handleCreateSprint(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	var payload struct {
		ProductID      string `json:"product_id"`
		Name           string `json:"name"`
		Goal           string `json:"goal"`
		StartAt        string `json:"start_at"`
		EndAt          string `json:"end_at"`
		CapacityPoints *int   `json:"capacity_points"`
		Actor          string `json:"actor"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	productID, err := uuid.Parse(strings.TrimSpace(payload.ProductID))
	if err != nil {
		http.Error(w, "product_id must be a valid UUID", http.StatusBadRequest)
		return
	}
	cmd := sprintapp.CreateCommand{
		ProductID: productID,
		Name:      strings.TrimSpace(payload.Name),
		Goal:      strings.TrimSpace(payload.Goal),
	}
	if raw := strings.TrimSpace(payload.StartAt); raw != "" {
		parsed, parseErr := time.Parse("2006-01-02", raw)
		if parseErr != nil {
			http.Error(w, "start_at must be YYYY-MM-DD", http.StatusBadRequest)
			return
		}
		cmd.StartAt = &parsed
	}
	if raw := strings.TrimSpace(payload.EndAt); raw != "" {
		parsed, parseErr := time.Parse("2006-01-02", raw)
		if parseErr != nil {
			http.Error(w, "end_at must be YYYY-MM-DD", http.StatusBadRequest)
			return
		}
		cmd.EndAt = &parsed
	}
	if payload.CapacityPoints != nil {
		capacity := int16(*payload.CapacityPoints)
		cmd.CapacityPoints = &capacity
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sprint, err := s.sprintsW.Create(r.Context(), sprintapp.Actor{
		Subject: actor, OrganizationID: organizationID,
	}, cmd)
	if err != nil {
		s.writeAppError(w, "create sprint failed", err)
		return
	}
	s.logger.Info("sprint created via console",
		slog.String("sprint_id", sprint.ID.String()), slog.String("actor", actor))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      sprint.ID.String(),
		"name":    sprint.Name,
		"state":   string(sprint.State),
		"version": int32(sprint.Version),
	})
}

// sprintLifecycle 处理 start/close：两者入参形状相同（版本 + actor）。
func (s *Server) sprintLifecycle(w http.ResponseWriter, r *http.Request, close bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	sprintID, err := uuid.Parse(strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		http.Error(w, "sprint id must be a valid UUID", http.StatusBadRequest)
		return
	}
	var payload struct {
		ExpectedVersion *int   `json:"expected_version"`
		MoveToSprintID  string `json:"move_to_sprint_id"`
		Actor           string `json:"actor"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	if payload.ExpectedVersion == nil {
		http.Error(w, "expected_version is required", http.StatusBadRequest)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	actorRef := sprintapp.Actor{Subject: actor, OrganizationID: organizationID}

	var sprint sprintdomain.Sprint
	if close {
		cmd := sprintapp.CloseCommand{SprintID: sprintID, ExpectedVersion: *payload.ExpectedVersion}
		if raw := strings.TrimSpace(payload.MoveToSprintID); raw != "" {
			moveTo, parseErr := uuid.Parse(raw)
			if parseErr != nil {
				http.Error(w, "move_to_sprint_id must be a valid UUID", http.StatusBadRequest)
				return
			}
			cmd.MoveToSprintID = &moveTo
		}
		sprint, err = s.sprintsW.Close(r.Context(), actorRef, cmd)
	} else {
		sprint, _, err = s.sprintsW.Start(r.Context(), actorRef, sprintID, *payload.ExpectedVersion)
	}
	if err != nil {
		// 同一 board 只能有一个进行中的冲刺（sprints_one_active_idx）。
		// 这是业务约束，不是故障——给一句人话，别让用户对着 internal error 猜。
		if strings.Contains(err.Error(), "sprints_one_active_idx") {
			http.Error(w, "该产品已有进行中的冲刺，请先结束它再开始新的", http.StatusConflict)
			return
		}
		s.writeAppError(w, "sprint lifecycle failed", err)
		return
	}
	s.logger.Info("sprint lifecycle via console",
		slog.String("sprint_id", sprintID.String()),
		slog.String("state", string(sprint.State)),
		slog.String("actor", actor))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      sprint.ID.String(),
		"state":   string(sprint.State),
		"version": int32(sprint.Version),
	})
}

func (s *Server) handleStartSprint(w http.ResponseWriter, r *http.Request) {
	s.sprintLifecycle(w, r, false)
}

func (s *Server) handleCloseSprint(w http.ResponseWriter, r *http.Request) {
	s.sprintLifecycle(w, r, true)
}

// sprintItemKeys 把一组工作项 key 解析成 ID。用 key 而不是 ID：
// 人在界面上填的是 HOSP-3，不是 UUID。
func (s *Server) sprintItemKeys(r *http.Request, actor workitemapplication.Actor, keys []string) ([]uuid.UUID, string) {
	ids := make([]uuid.UUID, 0, len(keys))
	for _, raw := range keys {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		item, err := s.workItems.GetByKey(r.Context(), actor, key)
		if err != nil {
			return nil, key
		}
		ids = append(ids, item.ID)
	}
	return ids, ""
}

// sprintItems 处理范围增删：POST 加入，DELETE 移出。
func (s *Server) sprintItems(w http.ResponseWriter, r *http.Request, add bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !add {
		// DELETE 用 query 传参（DELETE 带 body 不通用），签名覆盖空 body。
		body = nil
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	sprintID, err := uuid.Parse(strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		http.Error(w, "sprint id must be a valid UUID", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(r.URL.Query().Get("actor"))
	var keys []string
	if add {
		var payload struct {
			ItemKeys []string `json:"item_keys"`
			Actor    string   `json:"actor"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			http.Error(w, "invalid json body", http.StatusBadRequest)
			return
		}
		keys = payload.ItemKeys
		actor = strings.TrimSpace(payload.Actor)
	} else {
		keys = strings.Split(r.URL.Query().Get("item_keys"), ",")
	}
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	workItemActor := workitemapplication.Actor{Subject: actor, OrganizationID: organizationID}
	ids, missingKey := s.sprintItemKeys(r, workItemActor, keys)
	if missingKey != "" {
		http.Error(w, "work item not found: "+missingKey, http.StatusNotFound)
		return
	}
	if len(ids) == 0 {
		http.Error(w, "item_keys is required", http.StatusBadRequest)
		return
	}
	actorRef := sprintapp.Actor{Subject: actor, OrganizationID: organizationID}
	var affected int
	if add {
		affected, err = s.sprintsW.AddItems(r.Context(), actorRef, sprintID, ids)
	} else {
		affected, err = s.sprintsW.RemoveItems(r.Context(), actorRef, sprintID, ids)
	}
	if err != nil {
		s.writeAppError(w, "sprint items failed", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"affected": affected})
}

func (s *Server) handleAddSprintItems(w http.ResponseWriter, r *http.Request) {
	s.sprintItems(w, r, true)
}

func (s *Server) handleRemoveSprintItems(w http.ResponseWriter, r *http.Request) {
	s.sprintItems(w, r, false)
}

// handleSprintBurndown 返回燃尽数据点。没有快照时返回空数组——页面提示去跑 snapshot。
// handleBoardMove 是看板拖拽的写端点：把卡片从一列拖到另一列。
//
// 只处理状态变更，不处理列内排序（PrevID/NextID 留空）：
// 拖到另一列的语义是「改状态」，同列内重排是另一件事，等真有人抱怨顺序再补。
func (s *Server) handleBoardMove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	var payload struct {
		WorkItemKey     string   `json:"work_item_key"`
		To              string   `json:"to"`
		ExpectedVersion *int     `json:"expected_version"`
		Comment         string   `json:"comment"`
		Actor           string   `json:"actor"`
		ActorRoles      []string `json:"actor_roles"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	if payload.ExpectedVersion == nil {
		http.Error(w, "expected_version is required", http.StatusBadRequest)
		return
	}
	to, err := workitemdomain.ParseStatus(payload.To)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	actorRef := workitemapplication.Actor{
		Subject: actor, OrganizationID: organizationID, Roles: payload.ActorRoles,
	}
	item, err := s.workItems.GetByKey(r.Context(), actorRef, strings.TrimSpace(payload.WorkItemKey))
	if err != nil {
		s.writeAppError(w, "resolve work item failed", err)
		return
	}
	moved, err := s.workItemsW.Move(r.Context(), actorRef, workitemapplication.MoveCommand{
		WorkItemID:      item.ID,
		To:              to,
		ExpectedVersion: *payload.ExpectedVersion,
		Comment:         strings.TrimSpace(payload.Comment),
	})
	if err != nil {
		s.writeAppError(w, "move work item failed", err)
		return
	}
	s.logger.Info("work item moved via board",
		slog.String("work_item_id", moved.ID.String()),
		slog.String("to", string(moved.Status)),
		slog.String("actor", actor))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      moved.ID.String(),
		"key":     moved.Key,
		"status":  string(moved.Status),
		"version": int32(moved.Version),
	})
}

func (s *Server) handleSprintBurndown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sprintID, err := uuid.Parse(strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		http.Error(w, "sprint id must be a valid UUID", http.StatusBadRequest)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	snapshots, err := s.sprints.Burndown(r.Context(), sprintapp.Actor{
		Subject: "http-readonly", OrganizationID: organizationID,
	}, sprintID)
	if err != nil {
		s.writeAppError(w, "sprint burndown failed", err)
		return
	}
	points := make([]map[string]any, 0, len(snapshots))
	for _, snapshot := range snapshots {
		points = append(points, map[string]any{
			"date":             snapshot.Date.Format("2006-01-02"),
			"scope_points":     snapshot.ScopePoints,
			"completed_points": snapshot.CompletedPoints,
			"remaining_points": snapshot.RemainingPoints,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"points": points})
}

func (s *Server) handleSprints(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	productID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("product_id")))
	if err != nil {
		http.Error(w, "product_id must be a valid UUID", http.StatusBadRequest)
		return
	}
	sprints, err := s.sprints.List(r.Context(), sprintapp.Actor{
		Subject:        "http-readonly",
		OrganizationID: organizationID,
	}, productID)
	if err != nil {
		s.logger.Error("list sprints failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	actorRef := sprintapp.Actor{Subject: "http-readonly", OrganizationID: organizationID}
	out := make([]sprintView, 0, len(sprints))
	for _, sprint := range sprints {
		view := sprintView{
			ID:              sprint.ID.String(),
			Name:            sprint.Name,
			Goal:            sprint.Goal,
			State:           string(sprint.State),
			StartAt:         formatTime(sprint.StartAt),
			EndAt:           formatTime(sprint.EndAt),
			CommittedPoints: int32(sprint.CommittedPoints),
			Version:         int32(sprint.Version),
		}
		// 统计失败不影响列表：蔓延率缺一个字段，比整个页面打不开好。
		if stats, statsErr := s.sprints.Stats(r.Context(), actorRef, sprint.ID); statsErr == nil {
			view.Stats = &sprintStatsView{
				CommittedPoints: int32(stats.CommittedPoints),
				AddedPoints:     int32(stats.AddedPoints),
				RemovedPoints:   int32(stats.RemovedPoints),
				CompletedPoints: int32(stats.CompletedPoints),
				ScopePoints:     int32(stats.ScopePoints),
				RemainingPoints: int32(stats.RemainingPoints),
				CreepRate:       stats.CreepRate,
			}
		}
		out = append(out, view)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": out})
}

type boardItemView struct {
	ID          string `json:"id"`
	Key         string `json:"key"`
	Title       string `json:"title"`
	Type        string `json:"type"`
	Status      string `json:"status"`
	Priority    string `json:"priority"`
	AssigneeID  string `json:"assignee_id"`
	StoryPoints int32  `json:"story_points"`
	Rank        string `json:"rank"`
	Version     int32  `json:"version"`
}

type boardColumnView struct {
	Column    string          `json:"column"`
	Statuses  []string        `json:"statuses"`
	WorkItems []boardItemView `json:"work_items"`
}

func (s *Server) handleBoard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	productID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("product_id")))
	if err != nil {
		http.Error(w, "product_id must be a valid UUID", http.StatusBadRequest)
		return
	}
	var sprintID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("sprint_id")); raw != "" {
		parsed, parseErr := uuid.Parse(raw)
		if parseErr != nil {
			http.Error(w, "sprint_id must be a valid UUID", http.StatusBadRequest)
			return
		}
		sprintID = &parsed
	}
	view, err := s.board.Get(r.Context(), boardapp.Actor{
		Subject:        "http-readonly",
		OrganizationID: organizationID,
	}, productID, sprintID)
	if err != nil {
		s.logger.Error("get board failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	response := map[string]any{"columns": []boardColumnView{}}
	if view.Sprint != nil {
		response["sprint"] = sprintView{
			ID:              view.Sprint.ID.String(),
			Name:            view.Sprint.Name,
			Goal:            view.Sprint.Goal,
			State:           string(view.Sprint.State),
			StartAt:         formatTime(view.Sprint.StartAt),
			EndAt:           formatTime(view.Sprint.EndAt),
			CommittedPoints: int32(view.Sprint.CommittedPoints),
			Version:         int32(view.Sprint.Version),
		}
	}
	columns := make([]boardColumnView, 0, len(view.Columns))
	for _, column := range view.Columns {
		items := make([]boardItemView, 0, len(column.Items))
		for _, item := range column.Items {
			points := int32(0)
			if item.StoryPoints != nil {
				points = int32(*item.StoryPoints)
			}
			items = append(items, boardItemView{
				ID:          item.ID.String(),
				Key:         item.Key,
				Title:       item.Title,
				Type:        string(item.Type),
				Status:      string(item.Status),
				Priority:    priorityLabel(item.Priority),
				AssigneeID:  stringOrEmpty(item.AssigneeID),
				StoryPoints: points,
				Rank:        item.Rank,
				Version:     int32(item.Version),
			})
		}
		columns = append(columns, boardColumnView{
			Column:    string(column.Column),
			Statuses:  column.Statuses,
			WorkItems: items,
		})
	}
	response["columns"] = columns
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func formatTime(value *time.Time) string {
	if value == nil {
		return ""
	}
	return value.Format(time.RFC3339)
}

type versionView struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Status         string `json:"status"`
	MilestoneLabel string `json:"milestone_label"`
	PlannedDate    string `json:"planned_date"`
	ReleasedAt     string `json:"released_at"`
	ScopeFrozen    bool   `json:"scope_frozen"`
}

func (s *Server) handleVersions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	productID, err := uuid.Parse(strings.TrimSpace(r.URL.Query().Get("product_id")))
	if err != nil {
		http.Error(w, "product_id must be a valid UUID", http.StatusBadRequest)
		return
	}
	versions, err := s.versions.List(r.Context(), versionapp.Actor{
		Subject:        "http-readonly",
		OrganizationID: organizationID,
	}, productID)
	if err != nil {
		s.logger.Error("list versions failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	out := make([]versionView, 0, len(versions))
	for _, version := range versions {
		view := versionView{
			ID:          version.ID.String(),
			Name:        version.Name,
			Status:      string(version.Status),
			ScopeFrozen: version.ScopeFrozenAt != nil,
		}
		if version.MilestoneLabel != nil {
			view.MilestoneLabel = *version.MilestoneLabel
		}
		if version.PlannedDate != nil {
			view.PlannedDate = version.PlannedDate.Format("2006-01-02")
		}
		if version.ReleasedAt != nil {
			view.ReleasedAt = version.ReleasedAt.Format(time.RFC3339)
		}
		out = append(out, view)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": out})
}

type giteaPushPayload struct {
	Ref        string `json:"ref"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Commits []struct {
		ID        string    `json:"id"`
		Message   string    `json:"message"`
		Timestamp time.Time `json:"timestamp"`
		Author    struct {
			Username string `json:"username"`
		} `json:"author"`
	} `json:"commits"`
}

type giteaPullRequestPayload struct {
	Action      string `json:"action"`
	Number      int    `json:"number"`
	PullRequest struct {
		Number int    `json:"number"`
		State  string `json:"state"`
		Merged bool   `json:"merged"`
		Head   struct {
			Ref string `json:"ref"`
		} `json:"head"`
	} `json:"pull_request"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// handleGiteaWebhook 校验 HMAC 后把 push/PR 事件落成提交关联。
//
// 幂等键是 X-Gitea-Delivery：Gitea 重投同一条 delivery 时直接 200，
// 不重复写关联，也不重复推进任何状态。
func (s *Server) handleGiteaWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.gitea == nil {
		http.Error(w, "gitea webhook is not configured", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 5<<20))
	if err != nil {
		http.Error(w, "cannot read body", http.StatusBadRequest)
		return
	}
	eventType := r.Header.Get("X-Gitea-Event")
	deliveryID := strings.TrimSpace(r.Header.Get("X-Gitea-Delivery"))
	if deliveryID == "" {
		hash := sha256.Sum256(body)
		deliveryID = hex.EncodeToString(hash[:])
	}
	organizationID, secret, status := s.giteaBindingFor(r.Context(), body)
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}
	if !validGiteaSignature(secret, body, r.Header.Get("X-Gitea-Signature")) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	inserted, err := s.gitea.RecordDelivery(r.Context(), organizationID, deliveryID, eventType, body)
	if err != nil {
		s.logger.Error("record gitea delivery failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !inserted {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "duplicate": true})
		return
	}

	affected := 0
	switch eventType {
	case "push":
		var payload giteaPushPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			http.Error(w, "invalid push payload", http.StatusBadRequest)
			return
		}
		branch := strings.TrimPrefix(payload.Ref, "refs/heads/")
		commits := make([]giteaapp.Commit, 0, len(payload.Commits))
		for _, commit := range payload.Commits {
			commits = append(commits, giteaapp.Commit{
				SHA:         commit.ID,
				Message:     commit.Message,
				Branch:      branch,
				CommittedAt: commit.Timestamp,
				AuthorID:    commit.Author.Username,
			})
		}
		affected, err = s.gitea.HandlePush(r.Context(), organizationID, payload.Repository.FullName, branch, commits)
	case "pull_request":
		var payload giteaPullRequestPayload
		if err := json.Unmarshal(body, &payload); err != nil {
			http.Error(w, "invalid pull_request payload", http.StatusBadRequest)
			return
		}
		state := strings.ToUpper(payload.PullRequest.State)
		if payload.PullRequest.Merged {
			state = "MERGED"
		}
		affected, err = s.gitea.HandlePullRequest(r.Context(), organizationID, payload.Repository.FullName, giteaapp.PullRequest{
			Number:     payload.PullRequest.Number,
			State:      state,
			HeadBranch: payload.PullRequest.Head.Ref,
		})
	default:
		// create/ping 等事件只记投递，不改变关联。
	}
	if err != nil {
		s.logger.Error("handle gitea event failed",
			slog.String("event", eventType), slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "affected": affected})
}

// giteaBindingFor 先按 repo 找租户（SaaS），找不到再退回 legacy 单 org/secret。
// SaaS 下未知 repo 返回 404，不落默认组织——这是跨租户写入的入口。
func (s *Server) giteaBindingFor(ctx context.Context, body []byte) (uuid.UUID, string, int) {
	if s.tenants != nil {
		var payload struct {
			Repository struct {
				FullName string `json:"full_name"`
			} `json:"repository"`
		}
		if err := json.Unmarshal(body, &payload); err != nil || strings.TrimSpace(payload.Repository.FullName) == "" {
			return uuid.Nil, "", http.StatusBadRequest
		}
		binding, err := s.tenants.ResolveRepo(ctx, strings.TrimSpace(payload.Repository.FullName))
		if errors.Is(err, tenant.ErrNotFound) {
			return uuid.Nil, "", http.StatusNotFound
		}
		if err != nil {
			s.logger.Error("resolve gitea repo failed", slog.String("error", err.Error()))
			return uuid.Nil, "", http.StatusServiceUnavailable
		}
		secret := strings.TrimSpace(os.Getenv(binding.WebhookSecretRef))
		if secret == "" {
			s.logger.Error("gitea webhook secret env is missing",
				slog.String("repo", binding.RepoFullName),
				slog.String("secret_ref", binding.WebhookSecretRef))
			return uuid.Nil, "", http.StatusServiceUnavailable
		}
		return binding.Organization.ID, secret, 0
	}
	if s.giteaOrg == uuid.Nil || s.giteaSecret == "" {
		return uuid.Nil, "", http.StatusServiceUnavailable
	}
	return s.giteaOrg, s.giteaSecret, 0
}

func validGiteaSignature(secret string, body []byte, signature string) bool {
	provided, err := hex.DecodeString(strings.TrimSpace(signature))
	if err != nil || len(provided) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return hmac.Equal(mac.Sum(nil), provided)
}

// handleSubmitRelease 是控制台唯一的写端点：提交一次发布。
//
// 校验顺序刻意是「先签名后解析」：未签名的请求连 body 都不读，
// 不给探测者任何解析反馈。
func (s *Server) handleSubmitRelease(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	var payload struct {
		VersionID   string `json:"version_id"`
		CommitFrom  string `json:"commit_from"`
		CommitTo    string `json:"commit_to"`
		SubmittedBy string `json:"submitted_by"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	versionID, err := uuid.Parse(strings.TrimSpace(payload.VersionID))
	if err != nil {
		http.Error(w, "version_id must be a valid UUID", http.StatusBadRequest)
		return
	}
	submittedBy := strings.TrimSpace(payload.SubmittedBy)
	if submittedBy == "" {
		http.Error(w, "submitted_by is required", http.StatusBadRequest)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cmd := versionapp.SubmitReleaseCommand{VersionID: versionID}
	if from := strings.TrimSpace(payload.CommitFrom); from != "" {
		cmd.CommitFrom = &from
	}
	if to := strings.TrimSpace(payload.CommitTo); to != "" {
		cmd.CommitTo = &to
	}
	release, err := s.releases.SubmitRelease(r.Context(), versionapp.Actor{
		Subject: submittedBy, OrganizationID: organizationID,
	}, cmd)
	if err != nil {
		s.writeAppError(w, "submit release failed", err)
		return
	}
	s.logger.Info("release submitted via console",
		slog.String("release_id", release.ID.String()),
		slog.String("version_id", versionID.String()),
		slog.String("submitted_by", submittedBy))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"release_id": release.ID.String(),
		"status":     string(release.Status),
	})
}

// validBFFSignature 校验 Next 服务端的 HMAC 签名。
//
// 未配置密钥时一律拒绝：写端点不能有「没配就放行」的降级，
// 那是把一次配置遗漏变成永久后门。
func (s *Server) validBFFSignature(r *http.Request, body []byte) bool {
	secret := strings.TrimSpace(s.bffSecret)
	if secret == "" {
		return false
	}
	timestamp := strings.TrimSpace(r.Header.Get("X-BFF-Timestamp"))
	signature := strings.TrimSpace(r.Header.Get("X-BFF-Signature"))
	unix, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return false
	}
	// 5 分钟窗口：重放代价比读大得多，时间戳进签名防篡改。
	if delta := time.Since(time.Unix(unix, 0)); delta > 5*time.Minute || delta < -5*time.Minute {
		return false
	}
	provided, err := hex.DecodeString(signature)
	if err != nil || len(provided) == 0 {
		return false
	}

	// 新格式：组织也在签名里。header 存在（即使值为空）就按新格式验；
	// 这样登录前的 /api/auth/context 可以带空组织，但仍然走 v2。
	if values := r.Header.Values("X-BFF-Organization"); len(values) > 0 {
		expected, decodeErr := hex.DecodeString(
			bffSignature(secret, timestamp, r.Method, r.URL.Path, r.URL.RawQuery, body, values[0]))
		if decodeErr != nil {
			return false
		}
		return hmac.Equal(provided, expected)
	}

	// 旧格式只在开发态兼容（测试/直连）。生产 defaultOrganizationID 为 nil，
	// 没有签名组织的请求一律拒绝，避免“身份在签名里、租户在签名外”。
	if s.defaultOrganizationID == uuid.Nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("\n"))
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), provided)
}

func bffSignature(secret, timestamp, method, path, query string, body []byte, organization string) string {
	sum := sha256.Sum256(body)
	message := strings.Join([]string{
		timestamp, method, path, query, hex.EncodeToString(sum[:]), organization,
	}, "\n")
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

// writeAppError 把领域错误翻译成 HTTP 状态码，语义与 gRPC 面一致。
func (s *Server) writeAppError(w http.ResponseWriter, logMessage string, err error) {
	kind, ok := apperr.KindOf(err)
	if !ok {
		s.logger.Error(logMessage, slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	switch kind {
	case apperr.KindInvalid:
		http.Error(w, err.Error(), http.StatusBadRequest)
	case apperr.KindNotFound:
		http.Error(w, err.Error(), http.StatusNotFound)
	case apperr.KindConflict:
		http.Error(w, err.Error(), http.StatusConflict)
	case apperr.KindFailedPrecondition:
		// 422 而不是 400：请求本身合法，是当前状态不允许（如已有在途发布）。
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	default:
		s.logger.Error(logMessage, slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

// handleResolveSubject 把 keycloak/<sub> 解析成主体锚点。
//
// 为什么要过这一道而不是让浏览器直接问 subject-registry：registry 只开 gRPC，
// 浏览器调不到；而且解析需要 service token，那个令牌不能下发到前端。
//
// 未接入主体目录时返回 found=false 而不是错误——调用方据此退化为「只知道 sub」，
// 收件箱少一个 user: 键，但页面照常打开。
func (s *Server) handleResolveSubject(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// GET 没有 body，签名覆盖空 body——时间戳仍在签名里，防重放。
	if !s.validBFFSignature(r, nil) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	sourceSystem := strings.TrimSpace(r.URL.Query().Get("source"))
	externalID := strings.TrimSpace(r.URL.Query().Get("external_id"))
	if sourceSystem == "" || externalID == "" {
		http.Error(w, "source and external_id are required", http.StatusBadRequest)
		return
	}
	if s.subjects == nil {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"found": false, "anchor_id": ""})
		return
	}
	// issuer 是查询参数而不是配置:这个端点本就是排障用的,
	// 调用方要知道自己查的是哪个 realm 的 sub。
	issuer := strings.TrimSpace(r.URL.Query().Get("issuer"))
	anchorID, found, err := s.subjects.ResolveSubject(r.Context(), sourceSystem, issuer, externalID)
	if err != nil {
		// 目录故障不阻塞页面：返回 found=false，调用方退化。
		s.logger.Warn("resolve subject failed",
			slog.String("source", sourceSystem), slog.String("external_id", externalID),
			slog.String("error", err.Error()))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"found": false, "anchor_id": ""})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"found": found, "anchor_id": anchorID})
}

// handleWorkLogs：GET 列表+汇总，POST 记录一条工时。
func (s *Server) handleWorkLogs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.listWorkLogs(w, r)
	case http.MethodPost:
		s.createWorkLog(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// listWorkLogs 一次返回列表与汇总：工时页必然两个都要，拆开就是两次往返。
func (s *Server) listWorkLogs(w http.ResponseWriter, r *http.Request) {
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	filter := worklogapplication.ListFilter{}
	if author := strings.TrimSpace(r.URL.Query().Get("author_id")); author != "" {
		filter.AuthorID = &author
	}
	if from := strings.TrimSpace(r.URL.Query().Get("from")); from != "" {
		parsed, parseErr := time.Parse("2006-01-02", from)
		if parseErr != nil {
			http.Error(w, "from must be YYYY-MM-DD", http.StatusBadRequest)
			return
		}
		filter.From = &parsed
	}
	if to := strings.TrimSpace(r.URL.Query().Get("to")); to != "" {
		parsed, parseErr := time.Parse("2006-01-02", to)
		if parseErr != nil {
			http.Error(w, "to must be YYYY-MM-DD", http.StatusBadRequest)
			return
		}
		// 结束日含当天：前端传 to=2026-10-28 时期望包含 28 号整天。
		end := parsed.Add(24 * time.Hour)
		filter.To = &end
	}
	filter.Limit, _ = strconv.Atoi(r.URL.Query().Get("limit"))
	filter.Offset, _ = strconv.Atoi(r.URL.Query().Get("offset"))

	actor := worklogapplication.Actor{Subject: "http-readonly", OrganizationID: organizationID}
	logs, total, err := s.workLogs.List(r.Context(), actor, filter)
	if err != nil {
		s.writeAppError(w, "list work logs failed", err)
		return
	}
	sum, err := s.workLogs.Sum(r.Context(), actor, filter)
	if err != nil {
		s.writeAppError(w, "sum work logs failed", err)
		return
	}
	views := make([]map[string]any, 0, len(logs))
	for _, entry := range logs {
		view := map[string]any{
			"id":            entry.ID.String(),
			"work_item_id":  entry.WorkItemID.String(),
			"work_item_key": entry.WorkItemKey,
			"author_id":     entry.AuthorID,
			"minutes":       entry.Minutes,
			"work_date":     entry.WorkDate.Format("2006-01-02"),
			"created_at":    entry.CreatedAt.Format(time.RFC3339),
			"source":        string(entry.Source),
			"is_reversal":   entry.ReversalOf != nil,
		}
		if entry.Note != nil {
			view["note"] = *entry.Note
		}
		views = append(views, view)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"items":         views,
		"total":         total,
		"total_minutes": sum,
	})
}

// createWorkLog 记一条工时。作者取自签名覆盖的 actor。
func (s *Server) createWorkLog(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	var payload struct {
		WorkItemKey string `json:"work_item_key"`
		Minutes     int    `json:"minutes"`
		WorkDate    string `json:"work_date"`
		Note        string `json:"note"`
		Actor       string `json:"actor"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	workDate, err := time.Parse("2006-01-02", strings.TrimSpace(payload.WorkDate))
	if err != nil {
		http.Error(w, "work_date must be YYYY-MM-DD", http.StatusBadRequest)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	cmd := worklogapplication.LogCommand{
		WorkItemKey: strings.TrimSpace(payload.WorkItemKey),
		Minutes:     payload.Minutes,
		WorkDate:    workDate,
		Source:      worklogdomain.SourceManual,
	}
	if note := strings.TrimSpace(payload.Note); note != "" {
		cmd.Note = &note
	}
	entry, err := s.workLogs.Log(r.Context(), worklogapplication.Actor{
		Subject: actor, OrganizationID: organizationID,
	}, cmd)
	if err != nil {
		s.writeAppError(w, "log work failed", err)
		return
	}
	s.logger.Info("work logged via console",
		slog.String("work_log_id", entry.ID.String()),
		slog.String("work_item_key", entry.WorkItemKey),
		slog.Int("minutes", entry.Minutes),
		slog.String("actor", actor))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":            entry.ID.String(),
		"work_item_key": entry.WorkItemKey,
		"minutes":       entry.Minutes,
	})
}

// handleReverseWorkLog 冲正一条工时：追加一条反向记录，不修改原记录。
func (s *Server) handleReverseWorkLog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	workLogID, err := uuid.Parse(strings.TrimSpace(r.PathValue("id")))
	if err != nil {
		http.Error(w, "work log id must be a valid UUID", http.StatusBadRequest)
		return
	}
	var payload struct {
		Minutes *int   `json:"minutes"`
		Note    string `json:"note"`
		Actor   string `json:"actor"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	note := strings.TrimSpace(payload.Note)
	if note == "" {
		http.Error(w, "note is required: 冲正必须说明原因", http.StatusBadRequest)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	entry, err := s.workLogs.Reverse(r.Context(), worklogapplication.Actor{
		Subject: actor, OrganizationID: organizationID,
	}, workLogID, payload.Minutes, &note)
	if err != nil {
		s.writeAppError(w, "reverse work log failed", err)
		return
	}
	s.logger.Info("work log reversed via console",
		slog.String("work_log_id", entry.ID.String()),
		slog.Int("minutes", entry.Minutes),
		slog.String("actor", actor))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      entry.ID.String(),
		"minutes": entry.Minutes,
	})
}

// handleCreateWorkItem 从控制台建工作项。
//
// key 与 rank 由 repo.ReserveIdentity 分配，reporter 取自签名覆盖的 actor：
// 这两件事都不能由客户端决定，否则谁都能把工作项挂到别人名下。
func (s *Server) handleCreateWorkItem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	var payload struct {
		ProductID   string `json:"product_id"`
		Type        string `json:"type"`
		Title       string `json:"title"`
		Description string `json:"description_md"`
		Priority    *int   `json:"priority"`
		AssigneeID  string `json:"assignee_id"`
		VersionID   string `json:"version_id"`
		Actor       string `json:"actor"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	productID, err := uuid.Parse(strings.TrimSpace(payload.ProductID))
	if err != nil {
		http.Error(w, "product_id must be a valid UUID", http.StatusBadRequest)
		return
	}
	itemType, err := workitemdomain.ParseType(payload.Type)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	title := strings.TrimSpace(payload.Title)
	if title == "" {
		http.Error(w, "title is required", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	// 默认 P2：建单时多数人不关心优先级，逼他们选只会得到一个随手选的值。
	priority := workitemdomain.PriorityP2
	if payload.Priority != nil {
		priority, err = workitemdomain.ParsePriority(int16(*payload.Priority))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	cmd := workitemapplication.CreateCommand{
		ProductID:     productID,
		Type:          itemType,
		Title:         title,
		DescriptionMD: strings.TrimSpace(payload.Description),
		Priority:      priority,
	}
	if assignee := strings.TrimSpace(payload.AssigneeID); assignee != "" {
		cmd.AssigneeID = &assignee
	}
	if raw := strings.TrimSpace(payload.VersionID); raw != "" {
		versionID, parseErr := uuid.Parse(raw)
		if parseErr != nil {
			http.Error(w, "version_id must be a valid UUID", http.StatusBadRequest)
			return
		}
		cmd.VersionID = &versionID
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	item, err := s.workItemsW.Create(r.Context(), workitemapplication.Actor{
		Subject: actor, OrganizationID: organizationID,
	}, cmd)
	if err != nil {
		s.writeAppError(w, "create work item failed", err)
		return
	}
	s.logger.Info("work item created via console",
		slog.String("work_item_id", item.ID.String()),
		slog.String("key", item.Key),
		slog.String("actor", actor))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      item.ID.String(),
		"key":     item.Key,
		"status":  string(item.Status),
		"version": int32(item.Version),
	})
}

// handleUpdateWorkItem 编辑标题/优先级/描述，并可改经办人。
//
// 经办人走 Assign 而不是 Update：领域里指派是独立动作（有自己的守卫与事件），
// 塞进 UpdateFields 会把两件事的审计混在一起。这里按顺序调两次，
// 第二次用第一次返回的版本——两次写都必须过 CAS。
func (s *Server) handleUpdateWorkItem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	var payload struct {
		// 指针：新建的工作项版本就是 0，用 int 无法区分「没传」和「传了 0」。
		ExpectedVersion *int    `json:"expected_version"`
		Title           *string `json:"title"`
		Description     *string `json:"description_md"`
		Priority        *int    `json:"priority"`
		// AssigneeID 显式给出才处理：空串表示取消指派，缺省表示不动。
		AssigneeID     *string `json:"assignee_id"`
		AssigneeIssuer *string `json:"assignee_issuer"`
		Actor          string  `json:"actor"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	if payload.ExpectedVersion == nil {
		http.Error(w, "expected_version is required", http.StatusBadRequest)
		return
	}
	existing, actorRef, err := s.workItemByKey(r, actor)
	if err != nil {
		s.writeAppError(w, "resolve work item failed", err)
		return
	}
	workItemID := existing.ID

	fields := workitemdomain.UpdateFields{}
	if payload.Title != nil {
		fields.Title = payload.Title
	}
	if payload.Description != nil {
		fields.DescriptionMD = payload.Description
	}
	if payload.Priority != nil {
		priority, parseErr := workitemdomain.ParsePriority(int16(*payload.Priority))
		if parseErr != nil {
			http.Error(w, parseErr.Error(), http.StatusBadRequest)
			return
		}
		fields.Priority = &priority
	}

	item, err := s.workItemsW.Update(r.Context(), actorRef, workitemapplication.UpdateCommand{
		WorkItemID:      workItemID,
		ExpectedVersion: *payload.ExpectedVersion,
		Fields:          fields,
	})
	if err != nil {
		s.writeAppError(w, "update work item failed", err)
		return
	}
	if payload.AssigneeID != nil {
		var assignee *string
		if trimmed := strings.TrimSpace(*payload.AssigneeID); trimmed != "" {
			assignee = &trimmed
		}
		var assigneeIssuer *string
		var assigneeType *string
		if payload.AssigneeIssuer != nil {
			issuer := strings.TrimSpace(*payload.AssigneeIssuer)
			if issuer == "" || assignee == nil {
				http.Error(w, "assignee_issuer requires assignee_id", http.StatusBadRequest)
				return
			}
			member, resolveErr := s.tenants.ResolveMember(r.Context(), actorRef.OrganizationID, issuer, *assignee)
			if resolveErr != nil {
				http.Error(w, "assignee is not a member of this organization", http.StatusBadRequest)
				return
			}
			if !member.Active() {
				http.Error(w, "assignee membership is not active", http.StatusPreconditionFailed)
				return
			}
			if member.PrincipalType == "AGENT" && !hasAnyRole(member.Roles, "AGENT_DEV") {
				http.Error(w, "agent assignee must have AGENT_DEV", http.StatusPreconditionFailed)
				return
			}
			assigneeIssuer = &issuer
			assigneeType = &member.PrincipalType
		}
		item, err = s.workItemsW.Assign(r.Context(), actorRef, workitemapplication.AssignCommand{
			WorkItemID:      workItemID,
			AssigneeID:      assignee,
			AssigneeIssuer:  assigneeIssuer,
			AssigneeType:    assigneeType,
			ExpectedVersion: int(item.Version),
		})
		if err != nil {
			s.writeAppError(w, "assign work item failed", err)
			return
		}
	}
	s.logger.Info("work item updated via console",
		slog.String("work_item_id", workItemID.String()),
		slog.String("actor", actor))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      item.ID.String(),
		"status":  string(item.Status),
		"version": int32(item.Version),
	})
}

// handleWorkItemDetail 一次返回详情页需要的全部内容。
//
// 不做「先拿 item 再分别拿评论/关联/事件」的四次往返：详情页必然都要，
// 拆开只会让页面变慢、错误态变多。代价是单个 handler 稍长，值得。
func (s *Server) handleWorkItemDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	actor := workitemapplication.Actor{Subject: "http-readonly", OrganizationID: organizationID}
	key := strings.TrimSpace(r.PathValue("key"))
	item, err := s.workItems.GetByKey(r.Context(), actor, key)
	if err != nil {
		s.writeAppError(w, "get work item failed", err)
		return
	}
	comments, err := s.workItems.ListComments(r.Context(), actor, item.ID)
	if err != nil {
		s.writeAppError(w, "list comments failed", err)
		return
	}
	links, err := s.workItems.ListLinks(r.Context(), actor, item.ID)
	if err != nil {
		s.writeAppError(w, "list links failed", err)
		return
	}
	events, err := s.workItems.ListEvents(r.Context(), actor, item.ID)
	if err != nil {
		s.writeAppError(w, "list events failed", err)
		return
	}
	agentRuns, err := s.workItems.ListAgentRuns(r.Context(), actor, item.ID)
	if err != nil {
		s.writeAppError(w, "list agent runs failed", err)
		return
	}

	commentViews := make([]map[string]any, 0, len(comments))
	for _, comment := range comments {
		commentViews = append(commentViews, map[string]any{
			"id":         comment.ID.String(),
			"author_id":  comment.AuthorID,
			"body_md":    comment.BodyMD,
			"created_at": comment.CreatedAt.Format(time.RFC3339),
		})
	}
	// 关联分出入向，并补上另一端的 key/标题/状态——只给 UUID 的列表没法读。
	outgoing := make([]map[string]any, 0, len(links))
	incoming := make([]map[string]any, 0, len(links))
	for _, link := range links {
		otherID := link.ToID
		direction := "outgoing"
		if link.ToID == item.ID {
			otherID = link.FromID
			direction = "incoming"
		}
		other, getErr := s.workItems.Get(r.Context(), actor, otherID)
		if getErr != nil {
			continue
		}
		entry := map[string]any{
			"type":         string(link.Type),
			"other_id":     other.ID.String(),
			"other_key":    other.Key,
			"other_title":  other.Title,
			"other_status": string(other.Status),
		}
		if direction == "outgoing" {
			outgoing = append(outgoing, entry)
		} else {
			incoming = append(incoming, entry)
		}
	}
	runViews := make([]map[string]any, 0, len(agentRuns))
	for _, run := range agentRuns {
		entry := map[string]any{
			"id":            run.ID.String(),
			"status":        string(run.Status),
			"command":       run.Command,
			"agent_subject": run.AgentSubject,
			"agent_issuer":  run.AgentIssuer,
			"started_at":    run.StartedAt.Format(time.RFC3339),
		}
		if run.ExitCode != nil {
			entry["exit_code"] = *run.ExitCode
		}
		if run.Summary != nil {
			entry["summary"] = *run.Summary
		}
		if run.FinishedAt != nil {
			entry["finished_at"] = run.FinishedAt.Format(time.RFC3339)
		}
		runViews = append(runViews, entry)
	}
	eventViews := make([]map[string]any, 0, len(events))
	for _, event := range events {
		entry := map[string]any{
			"event_type":  event.EventType,
			"actor_id":    event.ActorID,
			"occurred_at": event.OccurredAt.Format(time.RFC3339),
			"payload":     event.Payload,
		}
		if event.FromStatus != nil {
			entry["from_status"] = string(*event.FromStatus)
		}
		if event.ToStatus != nil {
			entry["to_status"] = string(*event.ToStatus)
		}
		eventViews = append(eventViews, entry)
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"item":       workItemToView(item),
		"comments":   commentViews,
		"links":      map[string]any{"outgoing": outgoing, "incoming": incoming},
		"events":     eventViews,
		"agent_runs": runViews,
	})
}

// handleAddComment 追加一条评论。
func (s *Server) handleAddComment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	var payload struct {
		BodyMD string `json:"body_md"`
		Actor  string `json:"actor"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	item, actorRef, err := s.workItemByKey(r, actor)
	if err != nil {
		s.writeAppError(w, "resolve work item failed", err)
		return
	}
	comment, err := s.workItemsW.AddComment(r.Context(), actorRef, item.ID, payload.BodyMD)
	if err != nil {
		s.writeAppError(w, "add comment failed", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":         comment.ID.String(),
		"author_id":  comment.AuthorID,
		"body_md":    comment.BodyMD,
		"created_at": comment.CreatedAt.Format(time.RFC3339),
	})
}

// handleAddLink 建一条关联。目标用 key 指定，便于人直接填。
func (s *Server) handleAddLink(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	var payload struct {
		TargetKey string `json:"target_key"`
		Type      string `json:"type"`
		Actor     string `json:"actor"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	linkType, err := workitemdomain.ParseLinkType(payload.Type)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	source, actorRef, err := s.workItemByKey(r, actor)
	if err != nil {
		s.writeAppError(w, "resolve work item failed", err)
		return
	}
	target, err := s.workItems.GetByKey(r.Context(), actorRef, strings.TrimSpace(payload.TargetKey))
	if err != nil {
		s.writeAppError(w, "resolve target work item failed", err)
		return
	}
	if _, err := s.workItemsW.AddLink(r.Context(), actorRef, source.ID, target.ID, linkType); err != nil {
		s.writeAppError(w, "add link failed", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

// handleRemoveLink 删一条关联。用 query 参数传目标与类型（DELETE 带 body 不通用）。
func (s *Server) handleRemoveLink(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.validBFFSignature(r, nil) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	actor := strings.TrimSpace(r.URL.Query().Get("actor"))
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	linkType, err := workitemdomain.ParseLinkType(r.URL.Query().Get("type"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	source, actorRef, err := s.workItemByKey(r, actor)
	if err != nil {
		s.writeAppError(w, "resolve work item failed", err)
		return
	}
	target, err := s.workItems.GetByKey(r.Context(), actorRef, strings.TrimSpace(r.URL.Query().Get("target_key")))
	if err != nil {
		s.writeAppError(w, "resolve target work item failed", err)
		return
	}
	if err := s.workItemsW.RemoveLink(r.Context(), actorRef, source.ID, target.ID, linkType); err != nil {
		s.writeAppError(w, "remove link failed", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

// workItemByKey 把路径里的 key 解析成工作项与 actor。
// 单条路径统一用 key：URL 可读，内部再换成 UUID 去调领域服务。
func hasAnyRole(roles []string, role string) bool {
	for _, item := range roles {
		if item == role {
			return true
		}
	}
	return false
}

func (s *Server) workItemByKey(r *http.Request, actor string) (workitemdomain.WorkItem, workitemapplication.Actor, error) {
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		return workitemdomain.WorkItem{}, workitemapplication.Actor{}, err
	}
	actorRef := workitemapplication.Actor{Subject: actor, OrganizationID: organizationID}
	item, err := s.workItems.GetByKey(r.Context(), actorRef, strings.TrimSpace(r.PathValue("key")))
	if err != nil {
		return workitemdomain.WorkItem{}, workitemapplication.Actor{}, err
	}
	return item, actorRef, nil
}

// workItemToView 把领域对象转成控制台视图（列表与详情共用）。
func workItemToView(item workitemdomain.WorkItem) workItemView {
	return workItemView{
		ID:             item.ID.String(),
		Key:            item.Key,
		ProductID:      item.ProductID.String(),
		Type:           string(item.Type),
		Status:         string(item.Status),
		Resolution:     resolutionOrEmpty(item.Resolution),
		Title:          item.Title,
		Priority:       priorityLabel(item.Priority),
		AssigneeID:     stringOrEmpty(item.AssigneeID),
		AssigneeIssuer: stringOrEmpty(item.AssigneeIssuer),
		AssigneeType:   stringOrEmpty(item.AssigneeType),
		ReporterID:     item.ReporterID,
		Version:        int32(item.Version),
		UpdatedAt:      item.UpdatedAt.Format(time.RFC3339),
		NextStatuses:   statusNames(workitemdomain.AllowedTransitions(item.Type, item.Status)),
	}
}

// handleTransitionWorkItem 是控制台的第二个写端点：工作项状态流转。
//
// 与提交发布同一条 BFF 签名通道。actor 与角色放在 body 里而不是 header：
// 签名覆盖 body，改不动；header 不参与签名，放身份就等于留了一个可篡改的口子。
func (s *Server) handleTransitionWorkItem(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<10))
	if err != nil {
		http.Error(w, "read body failed", http.StatusBadRequest)
		return
	}
	if !s.validBFFSignature(r, body) {
		http.Error(w, "invalid bff signature", http.StatusUnauthorized)
		return
	}
	var payload struct {
		To              string   `json:"to"`
		Resolution      string   `json:"resolution"`
		Comment         string   `json:"comment"`
		Actor           string   `json:"actor"`
		ActorRoles      []string `json:"actor_roles"`
		ExpectedVersion *int     `json:"expected_version"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid json body", http.StatusBadRequest)
		return
	}
	to, err := workitemdomain.ParseStatus(payload.To)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	actor := strings.TrimSpace(payload.Actor)
	if actor == "" {
		http.Error(w, "actor is required", http.StatusBadRequest)
		return
	}
	if payload.ExpectedVersion == nil {
		http.Error(w, "expected_version is required", http.StatusBadRequest)
		return
	}
	cmd := workitemapplication.TransitionCommand{
		To:              to,
		Comment:         strings.TrimSpace(payload.Comment),
		ExpectedVersion: *payload.ExpectedVersion,
	}
	if raw := strings.TrimSpace(payload.Resolution); raw != "" {
		resolution, parseErr := workitemdomain.ParseResolution(raw)
		if parseErr != nil {
			http.Error(w, parseErr.Error(), http.StatusBadRequest)
			return
		}
		cmd.Resolution = &resolution
	}
	existing, actorRef, err := s.workItemByKey(r, actor)
	if err != nil {
		s.writeAppError(w, "resolve work item failed", err)
		return
	}
	actorRef.Roles = payload.ActorRoles
	cmd.WorkItemID = existing.ID
	item, err := s.workItemsW.Transition(r.Context(), actorRef, cmd)
	if err != nil {
		s.writeAppError(w, "transition work item failed", err)
		return
	}
	s.logger.Info("work item transitioned via console",
		slog.String("work_item_id", item.ID.String()),
		slog.String("to", string(item.Status)),
		slog.String("actor", actor))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      item.ID.String(),
		"status":  string(item.Status),
		"version": int32(item.Version),
	})
}

// statusNames 把领域状态列表转成 JSON 友好的字符串切片。
func statusNames(statuses []workitemdomain.Status) []string {
	out := make([]string, 0, len(statuses))
	for _, status := range statuses {
		out = append(out, string(status))
	}
	return out
}

func (s *Server) reportActor(r *http.Request) (reportapp.Actor, *uuid.UUID, error) {
	organizationID, err := s.organizationFrom(r)
	if err != nil {
		return reportapp.Actor{}, nil, err
	}
	var productID *uuid.UUID
	if raw := strings.TrimSpace(r.URL.Query().Get("product_id")); raw != "" {
		parsed, parseErr := uuid.Parse(raw)
		if parseErr != nil {
			return reportapp.Actor{}, nil, errors.New("product_id must be a valid UUID")
		}
		productID = &parsed
	}
	return reportapp.Actor{Subject: "http-readonly", OrganizationID: organizationID}, productID, nil
}

func (s *Server) handleCycleTime(w http.ResponseWriter, r *http.Request) {
	actor, productID, err := s.reportActor(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 || days > 365 {
		days = 30
	}
	to := time.Now().UTC()
	from := to.AddDate(0, 0, -days)
	summaries, err := s.reports.CycleTime(r.Context(), actor, productID, from, to)
	if err != nil {
		s.logger.Error("cycle time report failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": summaries})
}

func (s *Server) handleThroughput(w http.ResponseWriter, r *http.Request) {
	actor, productID, err := s.reportActor(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	weeks, _ := strconv.Atoi(r.URL.Query().Get("weeks"))
	if weeks <= 0 || weeks > 52 {
		weeks = 12
	}
	to := time.Now().UTC()
	from := to.AddDate(0, 0, -weeks*7)
	buckets, err := s.reports.Throughput(r.Context(), actor, productID, from, to)
	if err != nil {
		s.logger.Error("throughput report failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": buckets})
}

func (s *Server) handleTeamLoad(w http.ResponseWriter, r *http.Request) {
	actor, productID, err := s.reportActor(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rows, err := s.reports.TeamLoad(r.Context(), actor, productID)
	if err != nil {
		s.logger.Error("team load report failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": rows})
}

func (s *Server) handleCFD(w http.ResponseWriter, r *http.Request) {
	actor, productID, err := s.reportActor(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	days, _ := strconv.Atoi(r.URL.Query().Get("days"))
	if days <= 0 || days > 90 {
		days = 14
	}
	to := time.Now().UTC()
	from := to.AddDate(0, 0, -days)
	points, err := s.reports.CFD(r.Context(), actor, productID, from, to)
	if err != nil {
		s.logger.Error("cfd report failed", slog.String("error", err.Error()))
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": points})
}
