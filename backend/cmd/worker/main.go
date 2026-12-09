package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"

	"github.com/google/uuid"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/approver"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/artifact"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/config"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/database"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/gitea"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/logging"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/notify"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/subjectregistry"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
	versionpostgres "github.com/xiaofeiwu/devmaster/backend/internal/version/adapter/postgres"
	versionapplication "github.com/xiaofeiwu/devmaster/backend/internal/version/application"
	"github.com/xiaofeiwu/devmaster/backend/internal/workflow"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "devmaster-worker failed: %v\n", err)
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

	db, err := database.OpenDSN(context.Background(), cfg.Database.RuntimeDSN(),
		cfg.Database.MaxOpenConns, cfg.Database.MaxIdleConns, cfg.Database.ConnMaxLifetime, logger)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := database.VerifyRuntimeRole(context.Background(), db); err != nil {
		return fmt.Errorf("runtime database role: %w", err)
	}
	if err := tenant.VerifyRuntimePolicies(context.Background(), db); err != nil {
		return fmt.Errorf("runtime database policies: %w", err)
	}

	temporalClient, err := client.Dial(client.Options{
		HostPort:  cfg.Temporal.HostPort,
		Namespace: cfg.Temporal.Namespace,
	})
	if err != nil {
		return fmt.Errorf("connect temporal %s: %w", cfg.Temporal.HostPort, err)
	}
	defer temporalClient.Close()

	controlDB, err := database.OpenDSN(context.Background(), cfg.Database.ControlDSN(),
		cfg.Database.MaxOpenConns, cfg.Database.MaxIdleConns, cfg.Database.ConnMaxLifetime, logger)
	if err != nil {
		return err
	}
	defer controlDB.Close()
	tenants := tenant.NewStore(controlDB)
	approverClient := approver.New(cfg.Approver).
		WithTenantResolver(func(ctx context.Context, organizationID uuid.UUID) (string, error) {
			ref, err := tenants.ExternalRef(ctx, organizationID, "approver")
			if err != nil {
				return "", err
			}
			return ref, nil
		})

	versionService := versionapplication.NewService(versionpostgres.NewRepository(db))
	activities := &workflow.Activities{
		DB:       db,
		Versions: versionService,
		Approver: approverClient,
		Gitea:    gitea.New(cfg.Gitea),
		Logger:   logger,
	}
	if cfg.Artifact.Enabled {
		artifactClient, err := artifact.New(context.Background(), cfg.Artifact)
		if err != nil {
			return fmt.Errorf("artifact client: %w", err)
		}
		artifactClient.WithOrganizationResolver(func(ctx context.Context, organizationID uuid.UUID) (uuid.UUID, error) {
			ref, err := tenants.ExternalRef(ctx, organizationID, "artifact_org")
			if err != nil {
				return uuid.Nil, err
			}
			artifactOrg, err := uuid.Parse(ref)
			if err != nil || artifactOrg == uuid.Nil {
				return uuid.Nil, fmt.Errorf("artifact_org for organization %s is not a nonzero UUID", organizationID)
			}
			return artifactOrg, nil
		})
		defer artifactClient.Close()
		activities.Artifact = artifactClient
		logger.Info("artifact 证据存证已接入",
			slog.String("address", cfg.Artifact.Address),
			slog.String("content_type", cfg.Artifact.TestReportType))
	}
	if cfg.Subjects.Enabled {
		resolver, err := subjectregistry.New(cfg.Subjects)
		if err != nil {
			return fmt.Errorf("subject registry client: %w", err)
		}
		defer resolver.Close()
		activities.Subjects = resolver
		// 解析主体时要用与登记时相同的 issuer:身份键是 (issuer, sub)。
		// 多 issuer 过渡期这里只是默认值；请求路径必须用 principal.Issuer。
		activities.SubjectIssuer = cfg.Auth.PrimaryIssuer()
		logger.Info("主体目录已接入", slog.String("address", cfg.Subjects.Address))
	}
	if cfg.Notify.Enabled {
		notifier, err := notify.New(cfg.Notify)
		if err != nil {
			return fmt.Errorf("notify client: %w", err)
		}
		defer notifier.Close()
		activities.Notifier = notifier
		logger.Info("notify 已接入", slog.String("tenant", cfg.Notify.Tenant))
	}
	workerInstance := worker.New(temporalClient, cfg.Temporal.TaskQueue, worker.Options{})
	workerInstance.RegisterWorkflow(workflow.PingWorkflow)
	workerInstance.RegisterWorkflow(workflow.ReleaseWorkflow)
	// 注册整个活动结构体：方法名（Ping）就是工作流里 ExecuteActivity 用的名字。
	workerInstance.RegisterActivity(activities)

	logger.Info("worker started",
		slog.String("namespace", cfg.Temporal.Namespace),
		slog.String("task_queue", cfg.Temporal.TaskQueue))
	if err := workerInstance.Run(worker.InterruptCh()); err != nil {
		return fmt.Errorf("run worker: %w", err)
	}
	logger.Info("worker stopped")
	return nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
