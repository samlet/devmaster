package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"

	boardapplication "github.com/xiaofeiwu/devmaster/backend/internal/board/application"
	giteapostgres "github.com/xiaofeiwu/devmaster/backend/internal/gitea/adapter/postgres"
	giteaapplication "github.com/xiaofeiwu/devmaster/backend/internal/gitea/application"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/auth"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/chamber"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/config"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/database"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/logging"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/observability"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/subjectregistry"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
	productpostgres "github.com/xiaofeiwu/devmaster/backend/internal/product/adapter/postgres"
	"github.com/xiaofeiwu/devmaster/backend/internal/product/application"
	reportpostgres "github.com/xiaofeiwu/devmaster/backend/internal/report/adapter/postgres"
	reportapplication "github.com/xiaofeiwu/devmaster/backend/internal/report/application"
	sprintpostgres "github.com/xiaofeiwu/devmaster/backend/internal/sprint/adapter/postgres"
	sprintapplication "github.com/xiaofeiwu/devmaster/backend/internal/sprint/application"
	grpctransport "github.com/xiaofeiwu/devmaster/backend/internal/transport/grpc"
	httptransport "github.com/xiaofeiwu/devmaster/backend/internal/transport/http"
	platformtransport "github.com/xiaofeiwu/devmaster/backend/internal/transport/platform"
	versionpostgres "github.com/xiaofeiwu/devmaster/backend/internal/version/adapter/postgres"
	versionapplication "github.com/xiaofeiwu/devmaster/backend/internal/version/application"
	workitempostgres "github.com/xiaofeiwu/devmaster/backend/internal/workitem/adapter/postgres"
	workitemapplication "github.com/xiaofeiwu/devmaster/backend/internal/workitem/application"
	worklogpostgres "github.com/xiaofeiwu/devmaster/backend/internal/worklog/adapter/postgres"
	worklogapplication "github.com/xiaofeiwu/devmaster/backend/internal/worklog/application"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "devmaster-server failed: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "", "path to YAML configuration file")
	flag.Parse()

	cfg, err := config.Load(firstNonEmpty(*configPath, os.Getenv("DEVMASTER_CONFIG_FILE")))
	if err != nil {
		return err
	}
	logger := logging.New(cfg.Logging)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	startupCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	db, err := database.OpenDSN(startupCtx, cfg.Database.RuntimeDSN(),
		cfg.Database.MaxOpenConns, cfg.Database.MaxIdleConns, cfg.Database.ConnMaxLifetime, logger)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := database.VerifyRuntimeRole(startupCtx, db); err != nil {
		return fmt.Errorf("runtime database role: %w", err)
	}
	if err := tenant.VerifyRuntimePolicies(startupCtx, db); err != nil {
		return fmt.Errorf("runtime database policies: %w", err)
	}

	controlDB, err := database.OpenDSN(startupCtx, cfg.Database.ControlDSN(),
		cfg.Database.MaxOpenConns, cfg.Database.MaxIdleConns, cfg.Database.ConnMaxLifetime, logger)
	if err != nil {
		return err
	}
	defer controlDB.Close()

	authenticator, err := auth.New(startupCtx, cfg.Auth)
	if err != nil {
		return err
	}
	tenants := tenant.NewStore(controlDB)
	authenticator.WithTenantResolver(tenants)

	metrics := observability.NewMetrics()
	productService := application.NewService(productpostgres.NewRepository(db))
	workItemService := workitemapplication.NewService(workitempostgres.NewRepository(db))
	sprintService := sprintapplication.NewService(sprintpostgres.NewRepository(db))
	boardService := boardapplication.NewService(workItemService, sprintService)
	versionService := versionapplication.NewService(versionpostgres.NewRepository(db))
	workLogService := worklogapplication.NewService(worklogpostgres.NewRepository(db)).
		WithSuiteCompanyRef(cfg.Suite.CompanyRef).
		WithCompanyRefResolver(func(ctx context.Context, organizationID uuid.UUID) (string, error) {
			ref, err := tenants.ExternalRef(ctx, organizationID, "ppm")
			if errors.Is(err, tenant.ErrNotFound) {
				return "", fmt.Errorf("organization %s has no ppm external ref", organizationID)
			}
			return ref, err
		})
	reportService := reportapplication.NewService(reportpostgres.NewRepository(db))
	giteaService := giteaapplication.NewService(giteapostgres.NewRepository(db))
	giteaOrg, err := uuid.Parse(cfg.Gitea.OrganizationID)
	if err != nil {
		return fmt.Errorf("gitea.organization_id: %w", err)
	}
	workItemService.SetVersionGuard(func(ctx context.Context, organizationID, versionID uuid.UUID) error {
		return versionService.EnsureMutable(ctx, versionapplication.Actor{
			Subject: "workitem-guard", OrganizationID: organizationID,
		}, versionID)
	})

	grpcServer := grpctransport.NewServer(
		authenticator, metrics, logger,
		grpctransport.NewProductService(productService, db, metrics, logger),
		grpctransport.NewWorkItemService(workItemService, db, logger).WithMemberResolver(tenants),
		grpctransport.NewSprintService(sprintService, db, logger),
		grpctransport.NewBoardService(boardService, db, logger),
		grpctransport.NewVersionService(versionService, db, logger),
		grpctransport.NewWorkLogService(workLogService, db, logger),
		grpctransport.NewVersionRegistryService(versionService, logger),
		grpctransport.NewSystemService(),
		grpctransport.NewIdempotencyService(db, logger),
		grpctransport.NewEngineeringSceneService(reportService, logger),
	)
	grpcListener, err := net.Listen("tcp", cfg.Server.GRPCAddress)
	if err != nil {
		return fmt.Errorf("listen gRPC %s: %w", cfg.Server.GRPCAddress, err)
	}

	defaultOrganizationID := uuid.Nil
	if !cfg.Auth.Enabled {
		defaultOrganizationID, _ = uuid.Parse(cfg.Auth.DemoOrganizationID)
	}
	health := observability.Health{
		Timeout: cfg.Server.HealthTimeout,
		Components: []observability.Component{
			{Name: "postgres", Check: db.Ping},
			{Name: "nats", Check: observability.TCPCheck(hostPort(cfg.NATS.URL))},
			{Name: "temporal", Check: observability.TCPCheck(cfg.Temporal.HostPort)},
		},
	}
	// 主体目录：控制台用它把 keycloak/<sub> 解析成锚点（收件箱的 user: 键）。
	// 未接入时解析端点返回 found=false，收件箱退化为只有团队/角色键。
	var subjects *subjectregistry.Client
	if cfg.Subjects.Enabled {
		subjects, err = subjectregistry.New(cfg.Subjects)
		if err != nil {
			return fmt.Errorf("subject registry client: %w", err)
		}
		defer subjects.Close()
		logger.Info("主体目录已接入（控制台解析）", slog.String("address", cfg.Subjects.Address))
	}
	// 商会部署登记诊断：旁路能力。未配置时端点返回 503，业务照常；
	// 配置了但配不全则启动失败（半配会在每次诊断时静默给"未知"，更难排查）。
	var chamberClient *chamber.Client
	if cfg.Chamber.Enabled {
		chamberClient, err = chamber.New(startupCtx, cfg.Chamber)
		if err != nil {
			return fmt.Errorf("chamber client: %w", err)
		}
		defer chamberClient.Close()
		logger.Info("商会部署登记诊断已接入", slog.String("address", cfg.Chamber.Address))
	}
	httpServer := &http.Server{
		Addr: cfg.Server.HTTPAddress,
		Handler: httptransport.NewServer(productService, workItemService, sprintService, boardService, versionService, reportService, giteaService, cfg.Gitea.WebhookSecret, giteaOrg, metrics, health, logger, defaultOrganizationID, httptransport.ConsoleDeps{
			Releases:  versionService,
			WorkItems: workItemService,
			WorkLogs:  workLogService,
			Sprints:   sprintService,
			Products:  productService,
			Versions:  versionService,
			Subjects:  subjects,
			Tenants:   tenants,
			Chamber:   chamberClient,
			BFFSecret: cfg.Integrations.BFFSharedSecret,
		}).Handler(),
	}

	errCh := make(chan error, 3)
	go func() {
		logger.Info("gRPC listening", slog.String("address", cfg.Server.GRPCAddress))
		if err := grpcServer.Serve(grpcListener); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			errCh <- fmt.Errorf("serve gRPC: %w", err)
		}
	}()
	go func() {
		logger.Info("HTTP listening", slog.String("address", cfg.Server.HTTPAddress))
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("serve HTTP: %w", err)
		}
	}()

	var platformServer *http.Server
	if strings.TrimSpace(cfg.Platform.Addr) != "" {
		if !platformtransport.IsLoopback(cfg.Platform.Addr) &&
			(strings.TrimSpace(cfg.Platform.TLSCertFile) == "" || strings.TrimSpace(cfg.Platform.TLSKeyFile) == "") {
			return fmt.Errorf("platform.addr %s is not loopback; TLS cert/key are required", cfg.Platform.Addr)
		}
		platformServer = &http.Server{
			Addr: cfg.Platform.Addr,
			Handler: platformtransport.New(tenants, cfg.Platform.Token, logger).
				WithExporter(tenant.NewExporter(tenants, db, cfg.Platform.ExportDir)).
				Handler(),
		}
		go func() {
			logger.Info("platform API listening", slog.String("address", cfg.Platform.Addr))
			var err error
			if cfg.Platform.TLSCertFile != "" {
				err = platformServer.ListenAndServeTLS(cfg.Platform.TLSCertFile, cfg.Platform.TLSKeyFile)
			} else {
				err = platformServer.ListenAndServe()
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("serve platform API: %w", err)
			}
		}()
	}

	select {
	case <-ctx.Done():
		logger.Info("shutdown requested")
	case err := <-errCh:
		return err
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), cfg.Server.ShutdownTimeout)
	defer shutdownCancel()
	grpcServer.GracefulStop()
	_ = httpServer.Shutdown(shutdownCtx)
	if platformServer != nil {
		_ = platformServer.Shutdown(shutdownCtx)
	}
	return nil
}

func hostPort(natsURL string) string {
	// nats://127.0.0.1:4222 → 127.0.0.1:4222
	if idx := len("nats://"); len(natsURL) > idx && natsURL[:idx] == "nats://" {
		return natsURL[idx:]
	}
	return natsURL
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
