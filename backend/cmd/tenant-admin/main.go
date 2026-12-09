// devmaster-tenant-admin 是 SaaS 运营的最小只读 CLI：
// 列租户、看租户与成员、看席位。状态变更走 platform API（audit 归平台面），
// 这个命令不直接改库，避免绕过平台审计。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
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
	ref := fs.String("ref", "", "tenant_ref or org_<uuid> (usage/suspend/resume)")
	platformURL := fs.String("platform-url", envOr("DEVMASTER_PLATFORM_URL", ""), "platform API base URL")
	platformToken := fs.String("platform-token", envOr("DEVMASTER_PLATFORM_TOKEN", ""), "platform API bearer token")
	actor := fs.String("actor", "cli:"+os.Getenv("USER"), "platform audit actor")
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
	case "suspend", "resume":
		if *ref == "" {
			return fmt.Errorf("-ref is required")
		}
		if *platformURL == "" || *platformToken == "" {
			return fmt.Errorf("-platform-url and -platform-token are required")
		}
		action := "deactivate"
		if command == "resume" {
			action = "resume"
		}
		result, err := platformAction(*platformURL, *platformToken, *ref, action, *actor)
		if err != nil {
			return err
		}
		fmt.Printf("tenant_ref=%s org=%s status=%s changed=%v\n",
			result["tenantRef"], result["organizationRef"], result["status"], result["changed"])
		return nil
	default:
		return fmt.Errorf("unknown command %q (list|show|usage)", command)
	}
}

func platformAction(base, token, ref, action, actor string) (map[string]any, error) {
	endpoint := strings.TrimRight(base, "/") + "/platform/v1/tenants/" +
		url.PathEscape(ref) + "/" + action
	request, err := http.NewRequest(http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("X-Platform-Actor", actor)
	response, err := (&http.Client{Timeout: 15 * time.Second}).Do(request)
	if err != nil {
		return nil, fmt.Errorf("call platform: %w", err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("platform %s returned %d: %s", action, response.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode platform response: %w", err)
	}
	return payload, nil
}

func envOr(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
