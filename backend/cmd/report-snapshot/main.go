// devmaster-report-snapshot 固化报表日快照（CFD / 吞吐读它）。
//
// 日报：`-days 1`；回填：`-days 60`；不传 -product 则遍历组织内所有产品。
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/config"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/database"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/logging"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
	reportpostgres "github.com/xiaofeiwu/devmaster/backend/internal/report/adapter/postgres"
	reportapp "github.com/xiaofeiwu/devmaster/backend/internal/report/application"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "report-snapshot failed: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "", "path to YAML configuration file")
	organizationID := flag.String("organization-id", "", "organization UUID; required unless -all-active")
	allActive := flag.Bool("all-active", false, "run for every ACTIVE organization (control-plane enumeration)")
	productFlag := flag.String("product", "", "product UUID; empty means all products")
	days := flag.Int("days", 1, "how many days back to snapshot")
	flag.Parse()
	if *allActive && *organizationID != "" {
		return fmt.Errorf("-all-active and -organization-id are mutually exclusive")
	}
	if !*allActive && *organizationID == "" {
		return fmt.Errorf("-organization-id or -all-active is required（RLS 下不能跨组织扫描）")
	}
	if *allActive && *productFlag != "" {
		return fmt.Errorf("-product cannot be combined with -all-active")
	}

	cfg, err := config.Load(firstNonEmpty(*configPath, os.Getenv("DEVMASTER_CONFIG_FILE")))
	if err != nil {
		return err
	}
	logger := logging.New(cfg.Logging)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	db, err := database.OpenDSN(ctx, cfg.Database.RuntimeDSN(),
		cfg.Database.MaxOpenConns, cfg.Database.MaxIdleConns, cfg.Database.ConnMaxLifetime, logger)
	if err != nil {
		return err
	}
	defer db.Close()
	service := reportapp.NewService(reportpostgres.NewRepository(db))
	now := time.Now().UTC()
	from := now.AddDate(0, 0, -*days)

	if !*allActive {
		org, err := uuid.Parse(*organizationID)
		if err != nil {
			return err
		}
		return runOrg(ctx, db, service, org, *productFlag, from, now)
	}

	controlDB, err := database.OpenDSN(ctx, cfg.Database.ControlDSN(),
		cfg.Database.MaxOpenConns, cfg.Database.MaxIdleConns, cfg.Database.ConnMaxLifetime, logger)
	if err != nil {
		return err
	}
	defer controlDB.Close()
	organizations, err := tenant.NewStore(controlDB).ListActiveOrganizations(ctx)
	if err != nil {
		return err
	}
	for _, org := range organizations {
		if err := runOrg(ctx, db, service, org.ID, "", from, now); err != nil {
			return fmt.Errorf("organization %s: %w", org.Code, err)
		}
	}
	return nil
}

func runOrg(ctx context.Context, db *database.DB, service *reportapp.Service,
	org uuid.UUID, productFlag string, from, now time.Time) error {
	actor := reportapp.Actor{Subject: "report-snapshot", OrganizationID: org}
	productIDs, err := resolveProducts(ctx, db, org, productFlag)
	if err != nil {
		return err
	}
	for _, productID := range productIDs {
		count, err := service.SnapshotRange(ctx, actor, productID, from, now)
		if err != nil {
			return fmt.Errorf("snapshot product %s: %w", productID, err)
		}
		fmt.Printf("org %s product %s：写入 %d 天快照\n", org, productID, count)
	}
	return nil
}

func resolveProducts(ctx context.Context, db *database.DB, org uuid.UUID, raw string) ([]uuid.UUID, error) {
	if raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("product: %w", err)
		}
		return []uuid.UUID{parsed}, nil
	}
	var ids []uuid.UUID
	err := db.InOrgTx(ctx, org, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id FROM products WHERE organization_id = $1 AND status = 'ACTIVE' ORDER BY key`, org)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
