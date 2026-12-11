package auth

import (
	"context"
	"encoding/base64"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/config"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
)

var serviceDescs = []grpc.ServiceDesc{
	devv1.ProductService_ServiceDesc,
	devv1.WorkItemService_ServiceDesc,
	devv1.SprintService_ServiceDesc,
	devv1.BoardService_ServiceDesc,
	devv1.VersionService_ServiceDesc,
	devv1.WorkLogService_ServiceDesc,
	devv1.VersionRegistryService_ServiceDesc,
	devv1.SystemService_ServiceDesc,
	devv1.IdempotencyService_ServiceDesc,
	devv1.EngineeringSceneService_ServiceDesc,
}

// TestMethodRulesCoverEveryRPC 守住 fail-closed 矩阵的完整性。
//
// 矩阵的设计是"未登记一律拒绝"。漏登记的 RPC 编译期正常，第一次调用才 403，
// 而且错误信息看起来像"账号没权限"，很容易查错方向。这个测试把它提前到 go test。
func TestMethodRulesCoverEveryRPC(t *testing.T) {
	registered := map[string]struct{}{}
	for _, desc := range serviceDescs {
		for _, method := range desc.Methods {
			full := fmt.Sprintf("/%s/%s", desc.ServiceName, method.MethodName)
			registered[full] = struct{}{}
			if _, ok := MethodRules[full]; !ok {
				t.Errorf("%s 没有在 MethodRules 里登记：调用时会返回 PermissionDenied", full)
			}
		}
	}
	for full := range MethodRules {
		if _, ok := registered[full]; !ok {
			t.Errorf("MethodRules 里的 %s 不对应任何已注册的 RPC（改名后忘了删？）", full)
		}
	}
}

func TestDemoPrincipalIsInjectedWhenAuthDisabled(t *testing.T) {
	authenticator, err := New(context.Background(), config.AuthConfig{
		Enabled:            false,
		DemoSubject:        "local-dev",
		DemoOrganizationID: "00000000-0000-0000-0000-000000000001",
		DemoRoles:          []string{"DEV_ADMIN"},
	})
	if err != nil {
		t.Fatalf("New 报错：%v", err)
	}
	var captured Principal
	handler := func(ctx context.Context, _ any) (any, error) {
		principal, ok := PrincipalFrom(ctx)
		if !ok {
			t.Fatal("handler 里没有 principal")
		}
		captured = principal
		return "ok", nil
	}
	if _, err := authenticator.UnaryInterceptor()(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/dev.v1.ProductService/CreateProduct"}, handler); err != nil {
		t.Fatalf("拦截器报错：%v", err)
	}
	if captured.Subject != "local-dev" || !captured.HasRole("DEV_ADMIN") {
		t.Fatalf("demo principal 不对：%+v", captured)
	}
	if captured.Issuer != "demo" || captured.OrganizationCode != "devmaster-local" ||
		captured.OrganizationStatus != tenant.StatusActive {
		t.Fatalf("demo principal 的租户字段不对：%+v", captured)
	}
}

func TestUnregisteredMethodIsRejected(t *testing.T) {
	authenticator, err := New(context.Background(), config.AuthConfig{
		Enabled:            false,
		DemoSubject:        "local-dev",
		DemoOrganizationID: "00000000-0000-0000-0000-000000000001",
	})
	if err != nil {
		t.Fatalf("New 报错：%v", err)
	}
	_, err = authenticator.UnaryInterceptor()(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/dev.v1.ProductService/DeleteEverything"}, func(context.Context, any) (any, error) {
			t.Fatal("未登记的方法不应进入 handler")
			return nil, nil
		})
	if err == nil {
		t.Fatal("未登记的方法应当被拒绝")
	}
}

type fakeTenants struct {
	org          tenant.Organization
	member       tenant.Member
	resolveCalls int
	getCalls     int
	lastIssuer   string
	lastKC       string
	lastAlias    string
}

func (f *fakeTenants) ResolveOrganization(_ context.Context, issuer, keycloakOrgID, alias string) (tenant.Organization, error) {
	f.resolveCalls++
	f.lastIssuer, f.lastKC, f.lastAlias = issuer, keycloakOrgID, alias
	if f.org.ID == uuid.Nil {
		return tenant.Organization{}, tenant.ErrNotFound
	}
	return f.org, nil
}

func (f *fakeTenants) GetOrganization(_ context.Context, id uuid.UUID) (tenant.Organization, error) {
	f.getCalls++
	if f.org.ID != id {
		return tenant.Organization{}, tenant.ErrNotFound
	}
	return f.org, nil
}

func (f *fakeTenants) ResolveMember(_ context.Context, organizationID uuid.UUID, issuer, subject string) (tenant.Member, error) {
	if f.member.OrganizationID != organizationID || f.member.Issuer != issuer || f.member.Subject != subject {
		return tenant.Member{}, tenant.ErrNotFound
	}
	return f.member, nil
}

func TestTokenIssuer(t *testing.T) {
	payload := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://idp.example.com/realms/orchard"}`))
	got, err := tokenIssuer("header." + payload + ".signature")
	if err != nil {
		t.Fatalf("tokenIssuer 报错：%v", err)
	}
	if got != "https://idp.example.com/realms/orchard" {
		t.Fatalf("issuer=%q", got)
	}
	if _, err := tokenIssuer("not-a-jwt"); err == nil {
		t.Fatal("非 JWT 应当报错")
	}
}

func TestOrganizationFromClaimsSingleOrganization(t *testing.T) {
	orgID := uuid.New()
	fake := &fakeTenants{org: tenant.Organization{ID: orgID, Code: "acme", Status: tenant.StatusActive}}
	a := &Authenticator{enabled: true, tenants: fake}

	org, err := a.organizationFromClaims(context.Background(), "https://idp/realms/orchard",
		map[string]organizationClaim{"acme": {ID: "kc-org-1"}}, "", nil)
	if err != nil {
		t.Fatalf("organizationFromClaims 报错：%v", err)
	}
	if org.ID != orgID || fake.resolveCalls != 1 || fake.lastKC != "kc-org-1" || fake.lastAlias != "acme" {
		t.Fatalf("解析结果不对：org=%+v fake=%+v", org, fake)
	}
}

func TestOrganizationFromClaimsMultipleRequiresSelection(t *testing.T) {
	fake := &fakeTenants{org: tenant.Organization{ID: uuid.New(), Code: "acme", Status: tenant.StatusActive}}
	a := &Authenticator{enabled: true, tenants: fake}
	claims := map[string]organizationClaim{
		"acme": {ID: "kc-1"},
		"beta": {ID: "kc-2"},
	}
	if _, err := a.organizationFromClaims(context.Background(), "iss", claims, "", nil); err == nil {
		t.Fatal("多组织未选择应当报错")
	}

	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-organization-code", "beta"))
	if _, err := a.organizationFromClaims(ctx, "iss", claims, "", nil); err != nil {
		t.Fatalf("显式选择 beta 应当通过：%v", err)
	}
	if fake.lastAlias != "beta" || fake.lastKC != "kc-2" {
		t.Fatalf("选择未传给 resolver：%+v", fake)
	}
}

func TestOrganizationFromClaimsLegacyOrgIDs(t *testing.T) {
	orgID := uuid.New()
	fake := &fakeTenants{org: tenant.Organization{ID: orgID, Code: "devmaster-local", Status: tenant.StatusActive}}
	a := &Authenticator{enabled: true, tenants: fake}

	org, err := a.organizationFromClaims(context.Background(), "iss", nil, "", []string{orgID.String()})
	if err != nil {
		t.Fatalf("legacy 单 org 应当通过：%v", err)
	}
	if org.ID != orgID || fake.getCalls != 1 {
		t.Fatalf("legacy 解析不对：org=%+v fake=%+v", org, fake)
	}

	if _, err := a.organizationFromClaims(context.Background(), "iss", nil, "", []string{orgID.String(), uuid.NewString()}); err == nil {
		t.Fatal("legacy 多 org 未选择应当报错")
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-organization-id", orgID.String()))
	if _, err := a.organizationFromClaims(ctx, "iss", nil, "", []string{orgID.String(), uuid.NewString()}); err != nil {
		t.Fatalf("legacy 显式选择应当通过：%v", err)
	}
}

func TestSuspendedTenantIsReadOnly(t *testing.T) {
	authenticator := &Authenticator{
		enabled: false,
		demo: Principal{
			Subject:            "suspended-user",
			OrganizationID:     uuid.MustParse("00000000-0000-0000-0000-000000000001"),
			OrganizationStatus: tenant.StatusSuspended,
			Roles:              []string{"DEV_ADMIN", "DEV_LEAD", "DEV_MEMBER"},
		},
	}
	interceptor := authenticator.UnaryInterceptor()
	handler := func(context.Context, any) (any, error) { return "ok", nil }

	_, err := interceptor(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/dev.v1.ProductService/CreateProduct"}, handler)
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("SUSPENDED 写操作应拒绝，err=%v", err)
	}

	called := false
	_, err = interceptor(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/dev.v1.ProductService/GetProduct"},
		func(ctx context.Context, _ any) (any, error) {
			called = true
			_, ok := PrincipalFrom(ctx)
			if !ok {
				t.Fatal("读操作也应注入 principal")
			}
			return "ok", nil
		})
	if err != nil || !called {
		t.Fatalf("SUSPENDED 读操作应放行，err=%v called=%v", err, called)
	}
}

func TestNewRejectsUnknownMethodsInClientAllowlists(t *testing.T) {
	_, err := New(context.Background(), config.AuthConfig{
		Enabled:            false,
		DemoOrganizationID: "00000000-0000-0000-0000-000000000001",
		ClientAllowlists: map[string][]string{
			"graph-ui": {"/dev.v1.EngineeringSceneService/GetProjectEngineering"},
		},
	})
	if err != nil {
		t.Fatalf("已登记的方法不应被拒：%v", err)
	}
	if _, err := New(context.Background(), config.AuthConfig{
		Enabled:            false,
		DemoOrganizationID: "00000000-0000-0000-0000-000000000001",
		ClientAllowlists: map[string][]string{
			"graph-ui": {"/dev.v1.EngineeringSceneService/GetProjects"},
		},
	}); err == nil {
		t.Fatal("名单里出现未登记的方法应当在启动时被拒（多半是 RPC 改名后忘了同步）")
	}
	if _, err := New(context.Background(), config.AuthConfig{
		Enabled:            false,
		DemoOrganizationID: "00000000-0000-0000-0000-000000000001",
		ClientAllowlists:   map[string][]string{"  ": {"/dev.v1.SystemService/Health"}},
	}); err == nil {
		t.Fatal("空客户端 id 应当被拒")
	}
}

func TestClientAllowlistRestrictsOnlyListedClients(t *testing.T) {
	authenticator := &Authenticator{
		enabled: false,
		demo: Principal{
			Subject:            "gateway-user",
			ClientID:           "graph-ui",
			OrganizationID:     uuid.MustParse("00000000-0000-0000-0000-000000000001"),
			OrganizationStatus: tenant.StatusActive,
			Roles:              []string{"DEV_MEMBER"},
		},
		clientAllowlists: map[string][]string{
			"graph-ui": {"/dev.v1.EngineeringSceneService/GetProjectEngineering"},
		},
	}
	interceptor := authenticator.UnaryInterceptor()
	ok := func(context.Context, any) (any, error) { return "ok", nil }

	if _, err := interceptor(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/dev.v1.EngineeringSceneService/GetProjectEngineering"}, ok); err != nil {
		t.Fatalf("名单内的方法应放行：%v", err)
	}
	// 场景读取放行不等于该会话能调业务读写 RPC。
	for _, method := range []string{
		"/dev.v1.WorkItemService/CreateWorkItem",
		"/dev.v1.WorkItemService/GetWorkItem",
		"/dev.v1.WorkLogService/LogWork",
	} {
		if _, err := interceptor(context.Background(), nil,
			&grpc.UnaryServerInfo{FullMethod: method}, ok); status.Code(err) != codes.PermissionDenied {
			t.Fatalf("%s 不在名单内，应被拒，err=%v", method, err)
		}
	}

	// 不在名单里的客户端行为不变：照常按方法矩阵授权。
	authenticator.demo.ClientID = "devmaster-cli"
	if _, err := interceptor(context.Background(), nil,
		&grpc.UnaryServerInfo{FullMethod: "/dev.v1.WorkItemService/GetWorkItem"}, ok); err != nil {
		t.Fatalf("未受限客户端应照常放行：%v", err)
	}
}
