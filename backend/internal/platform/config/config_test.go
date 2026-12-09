package config

import (
	"strings"
	"testing"
)

func productionConfig() Config {
	cfg := Default()
	cfg.Environment = EnvProduction
	cfg.Auth.Enabled = true
	cfg.Auth.Issuers = []AuthIssuerConfig{{
		Issuer: "https://idp.example.com/realms/orchard", Audience: "devmaster-api", Organizations: true,
	}}
	cfg.Database.RuntimeURL = "postgres://runtime/db"
	cfg.Database.ControlURL = "postgres://control/db"
	cfg.Database.RelayURL = "postgres://relay/db"
	cfg.Platform.Addr = "0.0.0.0:8292"
	cfg.Platform.Token = "platform-token"
	cfg.Integrations.BFFSharedSecret = strings.Repeat("x", 32)
	cfg.Artifact.Enabled = true
	cfg.Artifact.Address = "127.0.0.1:50071"
	cfg.Artifact.ClientID = "client"
	cfg.Artifact.ClientSecret = "secret"
	cfg.Artifact.Issuer = "https://idp.example.com/realms/artifact"
	return cfg
}

func TestProductionConfigAcceptsSaaSSettings(t *testing.T) {
	if err := productionConfig().Validate(); err != nil {
		t.Fatalf("valid production config rejected: %v", err)
	}
}

func TestProductionConfigRequiresOrganizationIssuer(t *testing.T) {
	cfg := productionConfig()
	cfg.Auth.Issuers[0].Organizations = false
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "organizations=true") {
		t.Fatalf("expected organizations issuer error, got %v", err)
	}
}

func TestProductionConfigRequiresPlatform(t *testing.T) {
	cfg := productionConfig()
	cfg.Platform.Addr = ""
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "platform.addr") {
		t.Fatalf("expected platform error, got %v", err)
	}
}

func TestProductionConfigRequiresBFFSecret(t *testing.T) {
	cfg := productionConfig()
	cfg.Integrations.BFFSharedSecret = "short"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "bff_shared_secret") {
		t.Fatalf("expected bff secret error, got %v", err)
	}
}
