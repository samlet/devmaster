package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	devmaster "github.com/xiaofeiwu/devmaster/backend/client"
)

func tokenEndpoint(issuer string) string {
	return strings.TrimRight(issuer, "/") + "/protocol/openid-connect/token"
}

func deviceEndpoint(issuer string) string {
	return strings.TrimRight(issuer, "/") + "/protocol/openid-connect/auth/device"
}

func login(ctx context.Context, cfg settings, org string) error {
	scope := "openid profile email organization"
	if strings.TrimSpace(org) != "" {
		scope = "openid profile email organization:" + strings.TrimSpace(org)
	}
	verifier, challenge, err := pkcePair()
	if err != nil {
		return err
	}
	form := url.Values{
		"client_id":             {cfg.ClientID},
		"scope":                 {scope},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, deviceEndpoint(cfg.Issuer),
		strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return fmt.Errorf("device authorization: %w", err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("device authorization returned %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	var device struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
		ExpiresIn               int    `json:"expires_in"`
		Interval                int    `json:"interval"`
	}
	if err := json.Unmarshal(body, &device); err != nil {
		return fmt.Errorf("decode device authorization: %w", err)
	}
	if device.DeviceCode == "" {
		return errors.New("device authorization returned no device_code")
	}
	interval := device.Interval
	if interval <= 0 {
		interval = 5
	}
	expires := device.ExpiresIn
	if expires <= 0 {
		expires = 600
	}
	fmt.Fprintf(os.Stderr, "在浏览器打开：%s\n", device.VerificationURI)
	fmt.Fprintf(os.Stderr, "输入代码：%s\n", device.UserCode)
	if device.VerificationURIComplete != "" {
		fmt.Fprintf(os.Stderr, "或直接打开：%s\n", device.VerificationURIComplete)
	}
	deadline := time.Now().Add(time.Duration(expires) * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(interval) * time.Second):
		}
		token, refresh, expiry, err := pollDeviceToken(ctx, cfg, device.DeviceCode, verifier)
		if err != nil {
			if errors.Is(err, errAuthorizationPending) {
				continue
			}
			if errors.Is(err, errSlowDown) {
				interval += 2
				continue
			}
			return err
		}
		creds := credentials{
			Issuer: cfg.Issuer, ClientID: cfg.ClientID,
			AccessToken: token, RefreshToken: refresh, ExpiresAt: expiry,
		}
		creds.Subject, creds.Organization = tokenIdentity(token)
		if err := saveCredentials(creds); err != nil {
			return err
		}
		fmt.Printf("登录成功：subject=%s organization=%s\n", creds.Subject, creds.Organization)
		return nil
	}
	return errors.New("device authorization expired")
}

var (
	errAuthorizationPending = errors.New("authorization_pending")
	errSlowDown             = errors.New("slow_down")
)

func pollDeviceToken(ctx context.Context, cfg settings, deviceCode, verifier string) (string, string, time.Time, error) {
	form := url.Values{
		"grant_type":    {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code":   {deviceCode},
		"client_id":     {cfg.ClientID},
		"code_verifier": {verifier},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint(cfg.Issuer),
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", time.Time{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("device token: %w", err)
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	var payload struct {
		AccessToken      string `json:"access_token"`
		RefreshToken     string `json:"refresh_token"`
		ExpiresIn        int    `json:"expires_in"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	_ = json.Unmarshal(body, &payload)
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		switch payload.Error {
		case "authorization_pending":
			return "", "", time.Time{}, errAuthorizationPending
		case "slow_down":
			return "", "", time.Time{}, errSlowDown
		default:
			return "", "", time.Time{}, fmt.Errorf("device token returned %d: %s %s",
				response.StatusCode, payload.Error, payload.ErrorDescription)
		}
	}
	if payload.AccessToken == "" {
		return "", "", time.Time{}, errors.New("device token returned empty access_token")
	}
	expiry := time.Now().Add(time.Duration(payload.ExpiresIn) * time.Second)
	if payload.ExpiresIn <= 0 {
		expiry = time.Now().Add(5 * time.Minute)
	}
	return payload.AccessToken, payload.RefreshToken, expiry, nil
}

func pkcePair() (string, string, error) {
	var raw [48]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", err
	}
	verifier := base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func tokenIdentity(token string) (string, string) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ""
	}
	var claims struct {
		Subject      string                     `json:"sub"`
		Organization map[string]json.RawMessage `json:"organization"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", ""
	}
	org := ""
	for alias := range claims.Organization {
		org = alias
		break
	}
	return claims.Subject, org
}

func authTokenSource(ctx context.Context, cfg settings) (devmaster.TokenSource, error) {
	if token := strings.TrimSpace(os.Getenv("DEVMASTER_TOKEN")); token != "" {
		return devmaster.StaticToken(token), nil
	}
	if id := strings.TrimSpace(os.Getenv("DEVMASTER_CLIENT_ID")); id != "" &&
		strings.TrimSpace(os.Getenv("DEVMASTER_CLIENT_SECRET")) != "" {
		tokenURL := strings.TrimSpace(os.Getenv("DEVMASTER_TOKEN_URL"))
		if tokenURL == "" {
			tokenURL = tokenEndpoint(cfg.Issuer)
		}
		return &devmaster.ClientCredentials{
			TokenURL: tokenURL, ClientID: id,
			ClientSecret: os.Getenv("DEVMASTER_CLIENT_SECRET"),
			Scopes:       []string{"openid", "organization"},
		}, nil
	}
	creds, err := loadCredentials()
	if err != nil {
		return nil, fmt.Errorf("未登录（%v）；先运行 devmaster auth login 或设置 DEVMASTER_TOKEN", err)
	}
	if creds.AccessToken != "" && time.Now().Before(creds.ExpiresAt.Add(-30*time.Second)) {
		return devmaster.StaticToken(creds.AccessToken), nil
	}
	if creds.RefreshToken == "" {
		return nil, errors.New("登录已过期；重新运行 devmaster auth login")
	}
	access, refresh, expiry, err := refreshToken(ctx, cfg, creds)
	if err != nil {
		return nil, err
	}
	creds.AccessToken, creds.RefreshToken, creds.ExpiresAt = access, refresh, expiry
	if err := saveCredentials(creds); err != nil {
		return nil, err
	}
	return devmaster.StaticToken(access), nil
}

func refreshToken(ctx context.Context, cfg settings, creds credentials) (string, string, time.Time, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {creds.RefreshToken},
		"client_id":     {creds.ClientID},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint(cfg.Issuer),
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", time.Time{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return "", "", time.Time{}, err
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	var payload struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", "", time.Time{}, fmt.Errorf("refresh token returned %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", "", time.Time{}, err
	}
	if payload.RefreshToken == "" {
		payload.RefreshToken = creds.RefreshToken
	}
	expiry := time.Now().Add(time.Duration(payload.ExpiresIn) * time.Second)
	return payload.AccessToken, payload.RefreshToken, expiry, nil
}

func authStatus() error {
	creds, err := loadCredentials()
	if err != nil {
		return err
	}
	fmt.Printf("issuer=%s\nclient_id=%s\nsubject=%s\norganization=%s\nexpires_at=%s\n",
		creds.Issuer, creds.ClientID, creds.Subject, creds.Organization,
		creds.ExpiresAt.Format(time.RFC3339))
	return nil
}

func authLogout() error {
	if err := removeCredentials(); err != nil {
		return err
	}
	fmt.Println("已删除本地凭据")
	return nil
}
