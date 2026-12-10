package devmaster

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

type staticToken string

func (t staticToken) Token(context.Context) (string, error) { return string(t), nil }

// StaticToken 适合 CI / 已经拿到 access token 的调用方。
func StaticToken(token string) TokenSource { return staticToken(strings.TrimSpace(token)) }

// ClientCredentials 用 client_credentials 换 token，并缓存到过期前 30 秒。
type ClientCredentials struct {
	TokenURL     string
	ClientID     string
	ClientSecret string
	Scopes       []string
	HTTPClient   *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

func (c *ClientCredentials) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.expires.Add(-30*time.Second)) {
		return c.token, nil
	}
	if strings.TrimSpace(c.TokenURL) == "" || strings.TrimSpace(c.ClientID) == "" ||
		strings.TrimSpace(c.ClientSecret) == "" {
		return "", fmt.Errorf("client credentials: token_url/client_id/client_secret are required")
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {c.ClientID},
		"client_secret": {c.ClientSecret},
	}
	if len(c.Scopes) > 0 {
		form.Set("scope", strings.Join(c.Scopes, " "))
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("client credentials: token endpoint returned %d: %s",
			response.StatusCode, strings.TrimSpace(string(body)))
	}
	var payload struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("client credentials: decode token: %w", err)
	}
	if payload.AccessToken == "" {
		return "", fmt.Errorf("client credentials: token endpoint returned empty access_token")
	}
	c.token = payload.AccessToken
	if payload.ExpiresIn > 0 {
		c.expires = time.Now().Add(time.Duration(payload.ExpiresIn) * time.Second)
	} else {
		c.expires = time.Now().Add(5 * time.Minute)
	}
	return c.token, nil
}
