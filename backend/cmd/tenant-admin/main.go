// devmaster-tenant-admin 是 SaaS 运营的最小只读 CLI：
// 列租户、看租户与成员、看席位。状态变更走 platform API（audit 归平台面），
// 这个命令不直接改库，避免绕过平台审计。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/config"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/database"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/logging"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "devmaster-tenant-admin failed: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	if len(os.Args) < 2 {
		return fmt.Errorf("usage: tenant-admin <list|show|usage> [flags]")
	}
	command := os.Args[1]
	fs := flag.NewFlagSet(command, flag.ExitOnError)
	configPath := fs.String("config", "", "path to YAML configuration file")
	code := fs.String("code", "", "organization code (show)")
	ref := fs.String("ref", "", "tenant_ref or org_<uuid> (usage)")
	if err := fs.Parse(os.Args[2:]); err != nil {
		return err
	}

	cfg, err := config.Load(firstNonEmpty(*configPath, os.Getenv("DEVMASTER_CONFIG_FILE")))
	if err != nil {
		return err
	}
	logger := logging.New(cfg.Logging)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	controlDB, err := database.OpenDSN(ctx, cfg.Database.ControlDSN(),
		cfg.Database.MaxOpenConns, cfg.Database.MaxIdleConns, cfg.Database.ConnMaxLifetime, logger)
	if err != nil {
		return err
	}
	defer controlDB.Close()
	store := tenant.NewStore(controlDB)

	switch command {
	case "list":
		organizations, err := store.ListOrganizations(ctx)
		if err != nil {
			return err
		}
		for _, org := range organizations {
			fmt.Printf("%s\t%s\t%s\t%s\n", org.Code, org.Status, org.ID, org.KeycloakIssuer)
		}
		return nil
	case "show":
		if *code == "" {
			return fmt.Errorf("-code is required")
		}
		organizations, err := store.ListOrganizations(ctx)
		if err != nil {
			return err
		}
		var found *tenant.Organization
		for i := range organizations {
			if organizations[i].Code == *code {
				found = &organizations[i]
				break
			}
		}
		if found == nil {
			return fmt.Errorf("organization %q not found", *code)
		}
		fmt.Printf("code=%s status=%s id=%s name=%s\n", found.Code, found.Status, found.ID, found.Name)
		fmt.Printf("keycloak_issuer=%s keycloak_org_id=%s alias=%s\n",
			found.KeycloakIssuer, found.KeycloakOrgID, found.KeycloakOrgAlias)
		members, err := store.ListMembers(ctx, found.ID)
		if err != nil {
			return err
		}
		for _, member := range members {
			fmt.Printf("member\t%s\t%s\t%v\t%s\n", member.Issuer, member.Subject, member.Roles, member.Status)
		}
		return nil
	case "usage":
		if *ref == "" {
			return fmt.Errorf("-ref is required")
		}
		usage, err := store.Usage(ctx, *ref)
		if err != nil {
			return err
		}
		fmt.Printf("tenant_ref=%s org=%s code=%s status=%s seats=%d\n",
			usage.TenantRef, usage.Organization.ID, usage.Organization.Code,
			usage.Organization.Status, usage.Seats)
		return nil
	default:
		return fmt.Errorf("unknown command %q (list|show|usage)", command)
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
