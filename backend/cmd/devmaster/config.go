package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type settings struct {
	Server   string `yaml:"server"`
	Issuer   string `yaml:"issuer"`
	ClientID string `yaml:"client_id"`
	Org      string `yaml:"org"`
	Output   string `yaml:"output"`
}

func defaultSettings() settings {
	return settings{
		Server:   "127.0.0.1:50091",
		Issuer:   "http://localhost:8184/realms/orchard",
		ClientID: "devmaster-cli",
		Output:   "table",
	}
}

func configPath() string {
	if value := strings.TrimSpace(os.Getenv("DEVMASTER_CONFIG")); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "devmaster", "config.yaml")
}

func loadSettings() (settings, error) {
	out := defaultSettings()
	if path := configPath(); path != "" {
		raw, err := os.ReadFile(path)
		switch {
		case err == nil:
			if err := yaml.Unmarshal(raw, &out); err != nil {
				return out, fmt.Errorf("parse %s: %w", path, err)
			}
		case !errors.Is(err, os.ErrNotExist):
			return out, err
		}
	}
	if value := strings.TrimSpace(os.Getenv("DEVMASTER_SERVER")); value != "" {
		out.Server = value
	}
	if value := strings.TrimSpace(os.Getenv("DEVMASTER_ISSUER")); value != "" {
		out.Issuer = value
	}
	if value := strings.TrimSpace(os.Getenv("DEVMASTER_CLIENT_ID")); value != "" {
		out.ClientID = value
	}
	if value := strings.TrimSpace(os.Getenv("DEVMASTER_ORG")); value != "" {
		out.Org = value
	}
	return out, nil
}

func credentialsPath() string {
	if value := strings.TrimSpace(os.Getenv("DEVMASTER_CREDENTIALS")); value != "" {
		return value
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "devmaster", "credentials.json")
}

type credentials struct {
	Issuer       string    `json:"issuer"`
	ClientID     string    `json:"client_id"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
	Subject      string    `json:"subject"`
	Organization string    `json:"organization"`
}

func loadCredentials() (credentials, error) {
	if value, err := keyringLoad(); err == nil {
		return value, nil
	}
	path := credentialsPath()
	if path == "" {
		return credentials{}, errors.New("cannot determine credentials path")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return credentials{}, err
	}
	var out credentials
	if err := json.Unmarshal(raw, &out); err != nil {
		return credentials{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return out, nil
}

func saveCredentials(value credentials) error {
	if err := keyringSave(value); err == nil {
		_ = removeCredentialsFile()
		return nil
	}
	path := credentialsPath()
	if path == "" {
		return errors.New("cannot determine credentials path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func removeCredentialsFile() error {
	path := credentialsPath()
	if path == "" {
		return nil
	}
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func removeCredentials() error {
	if err := keyringDelete(); err != nil {
		return err
	}
	return removeCredentialsFile()
}
