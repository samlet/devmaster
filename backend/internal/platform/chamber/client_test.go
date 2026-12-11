package chamber_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/chamber"
	chamberv1 "github.com/xiaofeiwu/devmaster/backend/internal/platform/chamber/chamberv1"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/config"
)

// fakeChamber 是只实现一个方法的假服务端：它同时记录收到的元数据，
// 好让测试断言"机器令牌 + 目标租户"确实发出去了。
type fakeChamber struct {
	chamberv1.UnimplementedGovernanceServiceServer
	respond func(context.Context, *chamberv1.EvaluateDeploymentIdentityRequest) (*chamberv1.EvaluateDeploymentIdentityResponse, error)
	auth    []string
	tenant  []string
}

func (f *fakeChamber) EvaluateDeploymentIdentity(ctx context.Context, req *chamberv1.EvaluateDeploymentIdentityRequest) (*chamberv1.EvaluateDeploymentIdentityResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.auth = md.Get("authorization")
	f.tenant = md.Get("x-expected-tenant-id")
	return f.respond(ctx, req)
}

type harness struct {
	client *chamber.Client
	fake   *fakeChamber
}

func newHarness(t *testing.T, respond func(context.Context, *chamberv1.EvaluateDeploymentIdentityRequest) (*chamberv1.EvaluateDeploymentIdentityResponse, error)) harness {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	fake := &fakeChamber{respond: respond}
	server := grpc.NewServer()
	chamberv1.RegisterGovernanceServiceServer(server, fake)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	// bufconn 用 DialContext 直连内存 listener；oauth2 令牌源需要 token_url，
	// 这里指向一个必然失败的本机端口——正常情况下它会被先读到的显式令牌覆盖，
	// 见下面的 withStaticToken。
	dialer := func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }
	cfg := config.ChamberConfig{
		Enabled:      true,
		Address:      "passthrough:///bufnet",
		TokenURL:     "http://127.0.0.1:1/token",
		ClientID:     "devmaster-deployment-read",
		ClientSecret: "secret",
		TenantID:     "11111111-1111-4111-8111-111111111111",
		Timeout:      500 * time.Millisecond,
	}
	client, err := chamber.New(t.Context(), cfg,
		grpc.WithContextDialer(dialer), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	// bufconn 下没有真实 OIDC；用常量令牌源替换，好让断言聚焦在协议与状态映射上。
	client.WithTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test-token"}))
	t.Cleanup(func() { _ = client.Close() })
	return harness{client: client, fake: fake}
}

func TestCheckDeploymentReportsValid(t *testing.T) {
	until := time.Now().Add(30 * 24 * time.Hour).UTC().Truncate(time.Second)
	h := newHarness(t, func(_ context.Context, req *chamberv1.EvaluateDeploymentIdentityRequest) (*chamberv1.EvaluateDeploymentIdentityResponse, error) {
		if req.GetQualificationCode() != chamber.DeploymentCodeDevmaster {
			t.Errorf("qualification code = %q, want %q", req.GetQualificationCode(), chamber.DeploymentCodeDevmaster)
		}
		if req.GetOrganizationRef() != "chamber:prod:abc" || req.GetOrgRef() != "ACME-PAPER" ||
			req.GetDeploymentRef() != "devmaster://org/u1" {
			t.Errorf("request did not carry the binding verbatim: %+v", req)
		}
		return &chamberv1.EvaluateDeploymentIdentityResponse{
			Decision:         chamberv1.SchedulingDecision_SCHEDULING_DECISION_ADMITTED,
			MembershipRef:    "chamber-membership:7",
			QualificationRef: "chamber-qualification:9",
			ValidUntil:       timestamppb.New(until),
		}, nil
	})

	verdict, err := h.client.CheckDeployment(t.Context(), "chamber:prod:abc", "ACME-PAPER", "devmaster://org/u1")
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if verdict.State != chamber.StateValid {
		t.Fatalf("state = %s, want VALID (%s)", verdict.State, verdict.Reason)
	}
	if verdict.ValidUntil == nil || !verdict.ValidUntil.Equal(until) {
		t.Fatalf("valid_until = %v, want %s", verdict.ValidUntil, until)
	}
	if verdict.MembershipRef == "" || verdict.QualificationRef == "" {
		t.Fatalf("verdict must carry both refs: %+v", verdict)
	}
	if verdict.CheckedAt.IsZero() {
		t.Fatal("CheckedAt must be set so callers can show freshness")
	}
	// 机器令牌与目标租户必须真的发出去：服务端靠这两个值核对凭据绑定。
	if len(h.fake.auth) != 1 || h.fake.auth[0] != "Bearer test-token" {
		t.Fatalf("authorization metadata = %v, want a single bearer token", h.fake.auth)
	}
	if len(h.fake.tenant) != 1 || h.fake.tenant[0] != "11111111-1111-4111-8111-111111111111" {
		t.Fatalf("x-expected-tenant-id = %v, want the configured tenant", h.fake.tenant)
	}
}

// DENIED 是正常返回值，不是错误；reason 必须原样带出来。
func TestCheckDeploymentReportsInvalid(t *testing.T) {
	h := newHarness(t, func(context.Context, *chamberv1.EvaluateDeploymentIdentityRequest) (*chamberv1.EvaluateDeploymentIdentityResponse, error) {
		return &chamberv1.EvaluateDeploymentIdentityResponse{
			Decision: chamberv1.SchedulingDecision_SCHEDULING_DECISION_DENIED,
			Reason:   "no ACTIVE membership for this enterprise",
		}, nil
	})
	verdict, err := h.client.CheckDeployment(t.Context(), "chamber:prod:abc", "ACME-PAPER", "devmaster://org/u1")
	if err != nil {
		t.Fatalf("DENIED must not surface as an error: %v", err)
	}
	if verdict.State != chamber.StateInvalid {
		t.Fatalf("state = %s, want INVALID", verdict.State)
	}
	if verdict.Reason != "no ACTIVE membership for this enterprise" {
		t.Fatalf("reason = %q", verdict.Reason)
	}
}

// 服务端报错必须归"未知"，不能长得像"登记已撤销"——两者的处置动作完全不同。
func TestCheckDeploymentFoldsServerErrorsIntoUnknown(t *testing.T) {
	for name, code := range map[string]codes.Code{
		"unavailable":     codes.Unavailable,
		"permission":      codes.PermissionDenied,
		"unauthenticated": codes.Unauthenticated,
		"deadline":        codes.DeadlineExceeded,
		"internal":        codes.Internal,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, func(context.Context, *chamberv1.EvaluateDeploymentIdentityRequest) (*chamberv1.EvaluateDeploymentIdentityResponse, error) {
				return nil, status.Error(code, "boom")
			})
			verdict, err := h.client.CheckDeployment(t.Context(), "chamber:prod:abc", "ACME-PAPER", "devmaster://org/u1")
			if err != nil {
				t.Fatalf("transport failure must not bubble up: %v", err)
			}
			if verdict.State != chamber.StateUnknown {
				t.Fatalf("state = %s, want UNKNOWN", verdict.State)
			}
			if verdict.Reason == "" {
				t.Fatal("UNKNOWN must still explain itself")
			}
		})
	}
}

// 未定义的枚举值不猜：说"未知"。
func TestCheckDeploymentReportsUnknownDecisionAsUnknown(t *testing.T) {
	h := newHarness(t, func(context.Context, *chamberv1.EvaluateDeploymentIdentityRequest) (*chamberv1.EvaluateDeploymentIdentityResponse, error) {
		return &chamberv1.EvaluateDeploymentIdentityResponse{
			Decision: chamberv1.SchedulingDecision_SCHEDULING_DECISION_UNSPECIFIED,
		}, nil
	})
	verdict, err := h.client.CheckDeployment(t.Context(), "chamber:prod:abc", "ACME-PAPER", "devmaster://org/u1")
	if err != nil {
		t.Fatalf("check: %v", err)
	}
	if verdict.State != chamber.StateUnknown {
		t.Fatalf("state = %s, want UNKNOWN for an unspecified decision", verdict.State)
	}
}

// 入参不全在发请求之前就拒——这是调用方 bug，不是"登记无效"。
func TestCheckDeploymentRejectsEmptyInput(t *testing.T) {
	h := newHarness(t, func(context.Context, *chamberv1.EvaluateDeploymentIdentityRequest) (*chamberv1.EvaluateDeploymentIdentityResponse, error) {
		t.Fatal("no request should be sent for empty input")
		return nil, nil
	})
	for _, c := range []struct{ org, member, deployment string }{
		{"", "ACME", "devmaster://org/u1"},
		{"chamber:prod:abc", "", "devmaster://org/u1"},
		{"chamber:prod:abc", "ACME", ""},
	} {
		if _, err := h.client.CheckDeployment(t.Context(), c.org, c.member, c.deployment); err == nil {
			t.Fatalf("empty input %+v was accepted", c)
		}
	}
}

// 换令牌时必须显式请求 deployment:read。
//
// 这个用例是补一个真栈才暴露的缺陷：chamber 把 deployment:read 挂在 optional
// scope 上，oauth2 不请求就拿到空 scope 的令牌，服务端按"scope 不许可"拒绝。
// bufconn 用例注入静态令牌源，绕过了换令牌这一步，所以那里测不出来。
func TestNewRequestsDeploymentScope(t *testing.T) {
	var form url.Values
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse token form: %v", err)
		}
		form = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"live-token","token_type":"Bearer","expires_in":300}`))
	}))
	defer tokenServer.Close()

	client, err := chamber.New(t.Context(), config.ChamberConfig{
		Enabled: true, Address: "127.0.0.1:1", TokenURL: tokenServer.URL,
		ClientID: "devmaster-deployment-read", ClientSecret: "secret",
		TenantID: "11111111-1111-4111-8111-111111111111",
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer client.Close()

	// 触发一次换令牌：连不上 gRPC 没关系，断言只看令牌请求本身。
	_, _ = client.CheckDeployment(t.Context(), "chamber:prod:x", "ACME", "devmaster://org/u1")

	if got := form.Get("grant_type"); got != "client_credentials" {
		t.Fatalf("grant_type = %q, want client_credentials", got)
	}
	if got := form.Get("scope"); got != chamber.DeploymentScope {
		t.Fatalf("scope = %q, want %q; without it chamber returns an empty-scope token and rejects every call",
			got, chamber.DeploymentScope)
	}
}

// 配置不全必须在校验处报错，而不是每次诊断静默给"未知"。
func TestNewRejectsIncompleteConfig(t *testing.T) {
	base := config.ChamberConfig{
		Enabled: true, Address: "127.0.0.1:6411", TokenURL: "http://127.0.0.1:8184/token",
		ClientID: "c", ClientSecret: "s", TenantID: "11111111-1111-4111-8111-111111111111",
	}
	for name, mutate := range map[string]func(*config.ChamberConfig){
		"no address":       func(c *config.ChamberConfig) { c.Address = "" },
		"no token url":     func(c *config.ChamberConfig) { c.TokenURL = "" },
		"no client id":     func(c *config.ChamberConfig) { c.ClientID = "" },
		"no client secret": func(c *config.ChamberConfig) { c.ClientSecret = "" },
		"no tenant":        func(c *config.ChamberConfig) { c.TenantID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base
			mutate(&cfg)
			if _, err := chamber.New(t.Context(), cfg); err == nil {
				t.Fatal("incomplete config was accepted")
			}
		})
	}
}

// TLS 未实现时必须明确拒绝，而不是静默用明文连远端。
func TestNewRejectsTLS(t *testing.T) {
	cfg := config.ChamberConfig{
		Enabled: true, Address: "chamber.example:6411", TokenURL: "https://idp/token",
		ClientID: "c", ClientSecret: "s", TenantID: "11111111-1111-4111-8111-111111111111", TLS: true,
	}
	if _, err := chamber.New(t.Context(), cfg); err == nil {
		t.Fatal("tls=true was accepted by a client that only speaks plaintext")
	}
}
