// Package devmaster 是 devmaster gRPC 的 Go SDK。
//
// 它是薄封装：请求/响应复用 backend/gen/go 的 proto 类型，只补连接、token、
// 组织 metadata、超时和错误映射。这样 SDK 不会变成第二套契约。
package devmaster

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
)

const defaultTimeout = 10 * time.Second

type Config struct {
	Address          string
	TokenSource      TokenSource
	OrganizationCode string
	Timeout          time.Duration
	// TLS 为 nil 时使用明文；生产应传 *tls.Config。
	TLS *tls.Config
}

type Client struct {
	conn        *grpc.ClientConn
	workItems   devv1.WorkItemServiceClient
	workLogs    devv1.WorkLogServiceClient
	products    devv1.ProductServiceClient
	sprints     devv1.SprintServiceClient
	versions    devv1.VersionServiceClient
	idempotency devv1.IdempotencyServiceClient
	tokens      TokenSource
	org         string
	timeout     time.Duration
}

func New(cfg Config) (*Client, error) {
	if strings.TrimSpace(cfg.Address) == "" {
		return nil, errors.New("devmaster: address is required")
	}
	if cfg.TokenSource == nil {
		return nil, errors.New("devmaster: token source is required")
	}
	creds := insecure.NewCredentials()
	if cfg.TLS != nil {
		creds = credentials.NewTLS(cfg.TLS)
	}
	conn, err := grpc.NewClient(cfg.Address, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("devmaster: dial %s: %w", cfg.Address, err)
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &Client{
		conn:        conn,
		workItems:   devv1.NewWorkItemServiceClient(conn),
		workLogs:    devv1.NewWorkLogServiceClient(conn),
		products:    devv1.NewProductServiceClient(conn),
		sprints:     devv1.NewSprintServiceClient(conn),
		versions:    devv1.NewVersionServiceClient(conn),
		idempotency: devv1.NewIdempotencyServiceClient(conn),
		tokens:      cfg.TokenSource,
		org:         strings.TrimSpace(cfg.OrganizationCode),
		timeout:     timeout,
	}, nil
}

func (c *Client) Close() error { return c.conn.Close() }

func (c *Client) prepare(ctx context.Context) (context.Context, context.CancelFunc, error) {
	cancel := func() {}
	if _, ok := ctx.Deadline(); !ok {
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
	}
	token, err := c.tokens.Token(ctx)
	if err != nil {
		cancel()
		return nil, func() {}, fmt.Errorf("devmaster: get token: %w", err)
	}
	if strings.TrimSpace(token) == "" {
		cancel()
		return nil, func() {}, errors.New("devmaster: empty access token")
	}
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	if c.org != "" {
		ctx = metadata.AppendToOutgoingContext(ctx, "x-organization-code", c.org)
	}
	return ctx, cancel, nil
}

// WorkItems 返回工作项客户端（供需要原生 proto 的调用方使用）。
func (c *Client) WorkItems() devv1.WorkItemServiceClient { return c.workItems }

// WorkLogs 返回工时客户端。
func (c *Client) WorkLogs() devv1.WorkLogServiceClient { return c.workLogs }

// Idempotency 返回按键回查客户端：用于给一次可能没送达的写找结局。
func (c *Client) Idempotency() devv1.IdempotencyServiceClient { return c.idempotency }

// CallContext 给高级调用方复用 token/org/超时。
func (c *Client) CallContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	return c.prepare(ctx)
}
