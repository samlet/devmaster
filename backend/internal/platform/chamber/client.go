// Package chamber 是 Chamber（商会协作网络）的最小 gRPC 客户端。
//
// 它只做一件事：问一句"本企业在本商会的这个部署登记还有效吗"，供控制台与 CLI
// 做**只读诊断**。它刻意不是写操作的门：
//
//   - 企业内部的研发工作不该因为商会信用结论或会费状态停摆（docs/18 §5，
//     chamber 仓 chamber-org-dimension-v1.md 红线 7）；
//   - 商会不可达时更不能拦写，否则 chamber 变成 devmaster 的可用性依赖。
//
// 所以本客户端的所有失败都归成"未知"，由调用方展示告警，不影响任何业务写入。
//
// 身份是**机器凭据**（`deployment:read` scope 的 client credentials），不是人员
// 令牌：这不是"某个人能看什么"，而是"这个部署登记是否有效"这种系统事实。
// 服务端还要求 x-expected-tenant-id，避免一把凭据在多个 Chamber 租户间被借用。
package chamber

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	chamberv1 "github.com/xiaofeiwu/devmaster/backend/internal/platform/chamber/chamberv1"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/config"
)

// 部署资质 code。与 chamber 仓 docs/supply-chain-nodes.md 的登记表一一对应；
// 拼错会在第一次调用时拿到 DENIED（"没有该资质"），所以只在这里定义一次。
const DeploymentCodeDevmaster = "DEVMASTER-ORG"

// DeploymentScope 是 Chamber 侧为这个诊断开的独立窄 scope。必须在换令牌时
// 显式请求——它挂在 optional scope 上，不请求就是空 scope。
const DeploymentScope = "deployment:read"

// State 是诊断结论。刻意只有三态：有效 / 无效 / 未知（问不到）。
//
// 之所以把"未知"单独列出来而不是并入 Invalid：运维看到"商会登记已撤销"和
// "连不上商会"要采取的动作完全不同，前者找人，后者查网络。
type State string

const (
	StateValid   State = "VALID"
	StateInvalid State = "INVALID"
	StateUnknown State = "UNKNOWN"
)

// Verdict 是一次诊断结果。Reason 由 Chamber 给出（INVALID 时说明是哪一闸没过）。
type Verdict struct {
	State            State
	Reason           string
	MembershipRef    string
	QualificationRef string
	// ValidUntil 只在 StateValid 且登记有期限时非 nil。
	ValidUntil *time.Time
	// CheckedAt 是本次诊断的时间；调用方据此决定展示的"新鲜度"。
	CheckedAt time.Time
}

// Client 是 Chamber GovernanceService 的诊断客户端。零值不可用，用 New 构造。
type Client struct {
	governance chamberv1.GovernanceServiceClient
	conn       *grpc.ClientConn
	tokens     oauth2.TokenSource
	tenantID   string
	timeout    time.Duration
}

// WithTokenSource 替换令牌源。生产用 New 里建的 client credentials；
// 测试（bufconn）与将来接入其他凭据形态时从这里注入。
func (c *Client) WithTokenSource(tokens oauth2.TokenSource) *Client {
	if tokens != nil {
		c.tokens = tokens
	}
	return c
}

// New 建立连接与令牌源。dialOptions 仅供测试注入（bufconn 等）。
//
// 与 artifact 不同，这里允许"配置不全时不建客户端"由调用方决定：诊断是旁路，
// 未配置时整体关闭比启动失败合理。但一旦调用 New，配置错就必须报错——
// 半配的客户端会在每次诊断时静默给出 UNKNOWN，掩盖真正的配置问题。
func New(ctx context.Context, cfg config.ChamberConfig, dialOptions ...grpc.DialOption) (*Client, error) {
	if err := validateConfig(cfg); err != nil {
		return nil, err
	}
	options := []grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}
	options = append(options, dialOptions...)
	conn, err := grpc.NewClient(cfg.Address, options...)
	if err != nil {
		return nil, fmt.Errorf("dial chamber %s: %w", cfg.Address, err)
	}
	credentials := clientcredentials.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		TokenURL:     cfg.TokenURL,
		// scope 必须显式请求：chamber 侧 deployment:read 挂在 optional scope 上，
		// 不请求就只有空 scope，服务端按"scope 不许可"拒绝（PermissionDenied）。
		// 少了这一行，客户端能拿到令牌但每个请求都被拒。
		Scopes: []string{DeploymentScope},
	}
	tokens := credentials.TokenSource(ctx)
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	return &Client{
		governance: chamberv1.NewGovernanceServiceClient(conn),
		conn:       conn,
		tokens:     tokens,
		tenantID:   strings.TrimSpace(cfg.TenantID),
		timeout:    timeout,
	}, nil
}

func validateConfig(cfg config.ChamberConfig) error {
	missing := make([]string, 0, 5)
	for name, value := range map[string]string{
		"address": cfg.Address, "token_url": cfg.TokenURL,
		"client_id": cfg.ClientID, "client_secret": cfg.ClientSecret,
		"tenant_id": cfg.TenantID,
	} {
		if strings.TrimSpace(value) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("chamber client config is incomplete: missing %s", strings.Join(missing, ", "))
	}
	if cfg.TLS {
		return errors.New("chamber client does not support TLS yet; terminate TLS in front of a loopback listener")
	}
	return nil
}

func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// CheckDeployment 问一次"这个部署登记是否仍然有效"。
//
// 返回值 err 只用于**调用方自己的**问题（ctx 取消、配置 bug）；Chamber 给出的
// DENIED 是正常返回值（StateInvalid），网络/权限/超时一律折叠成 StateUnknown。
// 这样调用方不需要区分"商会说无效"与"问不到"以外的任何情况。
func (c *Client) CheckDeployment(ctx context.Context, organizationRef, memberRef, deploymentRef string) (Verdict, error) {
	if strings.TrimSpace(organizationRef) == "" || strings.TrimSpace(memberRef) == "" ||
		strings.TrimSpace(deploymentRef) == "" {
		return Verdict{}, errors.New("organizationRef, memberRef and deploymentRef are required")
	}
	callCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	// 机器令牌 + 目标租户声明：服务端会把它与凭据绑定核对，防止一把凭据
	// 被用到别的 Chamber 租户上。
	token, err := c.tokens.Token()
	if err != nil {
		return Verdict{State: StateUnknown, Reason: "chamber credential unavailable", CheckedAt: time.Now().UTC()}, nil
	}
	callCtx = metadata.AppendToOutgoingContext(callCtx,
		"authorization", "Bearer "+token.AccessToken,
		"x-expected-tenant-id", c.tenantID)

	resp, err := c.governance.EvaluateDeploymentIdentity(callCtx, &chamberv1.EvaluateDeploymentIdentityRequest{
		OrganizationRef:   organizationRef,
		OrgRef:            memberRef,
		QualificationCode: DeploymentCodeDevmaster,
		DeploymentRef:     deploymentRef,
	})
	now := time.Now().UTC()
	if err != nil {
		// 权限、超时、不可达都归"未知"：诊断失败不该长得像"登记已撤销"。
		return Verdict{State: StateUnknown, Reason: describeTransportError(err), CheckedAt: now}, nil
	}
	verdict := Verdict{
		Reason:           resp.GetReason(),
		MembershipRef:    resp.GetMembershipRef(),
		QualificationRef: resp.GetQualificationRef(),
		CheckedAt:        now,
	}
	switch resp.GetDecision() {
	case chamberv1.SchedulingDecision_SCHEDULING_DECISION_ADMITTED:
		verdict.State = StateValid
		if validUntil := resp.GetValidUntil(); validUntil != nil {
			t := validUntil.AsTime().UTC()
			verdict.ValidUntil = &t
		}
	case chamberv1.SchedulingDecision_SCHEDULING_DECISION_DENIED:
		verdict.State = StateInvalid
	default:
		// 服务端回了个未定义枚举：宁可说"未知"也不猜。
		verdict.State = StateUnknown
		verdict.Reason = "chamber returned an unrecognized decision"
	}
	return verdict, nil
}

// describeTransportError 把 gRPC 错误压成一句人话，供控制台直接展示。
// 刻意不含内部地址与凭据。
func describeTransportError(err error) string {
	message := err.Error()
	switch {
	case strings.Contains(message, "deadline exceeded"), strings.Contains(message, "DeadlineExceeded"):
		return "chamber did not answer in time"
	case strings.Contains(message, "unavailable"), strings.Contains(message, "connection"):
		return "chamber is unreachable"
	case strings.Contains(message, "PermissionDenied"), strings.Contains(message, "permission denied"):
		return "chamber rejected the deployment diagnostic credential"
	case strings.Contains(message, "Unauthenticated"), strings.Contains(message, "unauthenticated"):
		return "chamber rejected the deployment diagnostic credential"
	default:
		return "chamber diagnostic failed"
	}
}
