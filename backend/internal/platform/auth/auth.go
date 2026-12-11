// Package auth 做两件事：验证 OIDC token，以及按方法矩阵授权。
//
// 矩阵是 fail-closed 的：未登记的方法一律拒绝。好处是默认安全，
// 代价是漏登记的 RPC 在编译期完全正常、第一次调用才 403 —— 所以有一个
// 覆盖率测试盯着它（见 auth_test.go）。
package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/config"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
)

type organizationClaim struct {
	ID string `json:"id"`
}

type Principal struct {
	Subject string
	// Type 是 HUMAN | AGENT；租户内 agent 只能持有 AGENT_DEV。
	Type string
	// Issuer 是 token 的实际签发方。人身份键是 (issuer, sub)；
	// 双 issuer 过渡期不能再用全局 cfg.Auth.Issuer 代替。
	Issuer string
	// ClientID 是 token 的 azp（换发令牌的客户端）。它回答"哪个应用在调"，
	// 不是"这个人是谁"——只用于按客户端的方法白名单。
	ClientID           string
	OrganizationID     uuid.UUID
	OrganizationCode   string
	OrganizationStatus string
	Roles              []string
}

func (p Principal) HasRole(role string) bool {
	return containsString(p.Roles, role)
}

func containsString(values []string, want string) bool {
	for _, item := range values {
		if item == want {
			return true
		}
	}
	return false
}

type principalKey struct{}

func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, principal)
}

func PrincipalFrom(ctx context.Context) (Principal, bool) {
	principal, ok := ctx.Value(principalKey{}).(Principal)
	return principal, ok
}

// Rule 是一个方法的最小权限要求。
type Rule struct {
	RequireOrganization bool
	// Roles 是 AND：列出的角色都必须有。
	Roles []string
	// AnyRoles 是 OR：至少有一个即可；与 Roles 同时出现时两者都要满足。
	AnyRoles []string
	// Write=true 的租户写方法在组织非 ACTIVE 时拒绝（SUSPENDED/ARCHIVED 只读）。
	Write bool
}

// MethodRules 是授权矩阵。新增 RPC 必须在这里登记。
var MethodRules = map[string]Rule{
	"/dev.v1.SystemService/Health": {RequireOrganization: false},

	"/dev.v1.ProductService/GetProduct":    {RequireOrganization: true},
	"/dev.v1.ProductService/ListProducts":  {RequireOrganization: true},
	"/dev.v1.ProductService/CreateProduct": {RequireOrganization: true, Roles: []string{"DEV_ADMIN"}, Write: true},

	// 工作项：读侧所有登录用户；写侧要求 DEV_MEMBER。
	// 更细的守卫在领域层（取消需要 DEV_LEAD、验证缺陷需要报告人或 DEV_LEAD），
	// 那些是业务规则，不该被压成角色矩阵。
	"/dev.v1.WorkItemService/GetWorkItem":        {RequireOrganization: true},
	"/dev.v1.WorkItemService/ListWorkItems":      {RequireOrganization: true},
	"/dev.v1.WorkItemService/SearchWorkItems":    {RequireOrganization: true},
	"/dev.v1.WorkItemService/ListComments":       {RequireOrganization: true},
	"/dev.v1.WorkItemService/ListLinks":          {RequireOrganization: true},
	"/dev.v1.WorkItemService/ListWorkItemEvents": {RequireOrganization: true},
	"/dev.v1.WorkItemService/CreateWorkItem":     {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},
	"/dev.v1.WorkItemService/UpdateWorkItem":     {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},
	"/dev.v1.WorkItemService/TransitionWorkItem": {RequireOrganization: true, AnyRoles: []string{"DEV_MEMBER", "AGENT_DEV"}, Write: true},
	"/dev.v1.WorkItemService/AssignWorkItem":     {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},
	"/dev.v1.WorkItemService/ClaimWorkItem":      {RequireOrganization: true, Roles: []string{"AGENT_DEV"}, Write: true},
	"/dev.v1.WorkItemService/RenewClaim":         {RequireOrganization: true, Roles: []string{"AGENT_DEV"}, Write: true},
	"/dev.v1.WorkItemService/ReleaseClaim":       {RequireOrganization: true, Roles: []string{"AGENT_DEV"}, Write: true},
	"/dev.v1.WorkItemService/StartAgentRun":      {RequireOrganization: true, Roles: []string{"AGENT_DEV"}, Write: true},
	"/dev.v1.WorkItemService/FinishAgentRun":     {RequireOrganization: true, Roles: []string{"AGENT_DEV"}, Write: true},
	"/dev.v1.WorkItemService/ListAgentRuns":      {RequireOrganization: true},
	"/dev.v1.WorkItemService/AddComment":         {RequireOrganization: true, AnyRoles: []string{"DEV_MEMBER", "AGENT_DEV"}, Write: true},
	"/dev.v1.WorkItemService/AddLink":            {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},
	"/dev.v1.WorkItemService/RemoveLink":         {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},

	"/dev.v1.SprintService/GetSprint":         {RequireOrganization: true},
	"/dev.v1.SprintService/ListSprints":       {RequireOrganization: true},
	"/dev.v1.SprintService/GetSprintStats":    {RequireOrganization: true},
	"/dev.v1.SprintService/GetBurndown":       {RequireOrganization: true},
	"/dev.v1.SprintService/CreateSprint":      {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},
	"/dev.v1.SprintService/UpdateSprint":      {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},
	"/dev.v1.SprintService/StartSprint":       {RequireOrganization: true, Roles: []string{"DEV_LEAD"}, Write: true},
	"/dev.v1.SprintService/CloseSprint":       {RequireOrganization: true, Roles: []string{"DEV_LEAD"}, Write: true},
	"/dev.v1.SprintService/AddSprintItems":    {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},
	"/dev.v1.SprintService/RemoveSprintItems": {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},
	"/dev.v1.SprintService/SnapshotSprint":    {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},

	"/dev.v1.BoardService/GetBoard":     {RequireOrganization: true},
	"/dev.v1.BoardService/MoveWorkItem": {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},

	"/dev.v1.VersionService/GetVersion":         {RequireOrganization: true},
	"/dev.v1.VersionService/ListVersions":       {RequireOrganization: true},
	"/dev.v1.VersionService/GetRelease":         {RequireOrganization: true},
	"/dev.v1.VersionService/ListReleases":       {RequireOrganization: true},
	"/dev.v1.VersionService/CreateVersion":      {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},
	"/dev.v1.VersionService/UpdateVersion":      {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},
	"/dev.v1.VersionService/AssignVersionItems": {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},
	// 提交发布是不可逆动作（会冻结范围），要求 lead。
	"/dev.v1.VersionService/SubmitRelease": {RequireOrganization: true, Roles: []string{"DEV_LEAD"}, Write: true},

	"/dev.v1.WorkLogService/GetWorkLog":     {RequireOrganization: true},
	"/dev.v1.WorkLogService/ListWorkLogs":   {RequireOrganization: true},
	"/dev.v1.WorkLogService/SumWorkLogs":    {RequireOrganization: true},
	"/dev.v1.WorkLogService/LogWork":        {RequireOrganization: true, AnyRoles: []string{"DEV_MEMBER", "AGENT_DEV"}, Write: true},
	"/dev.v1.WorkLogService/ReverseWorkLog": {RequireOrganization: true, Roles: []string{"DEV_MEMBER"}, Write: true},

	// 集成只读面：it-solution 的 devmaster-service 客户端带 org_ids 调用。
	"/dev.v1.VersionRegistryService/CheckVersion": {RequireOrganization: true},

	// 按幂等键回查（pump 的 UNKNOWN 收敛出口）：只读，组织内成员即可。
	"/dev.v1.IdempotencyService/GetWriteOutcome": {RequireOrganization: true},
	// Business Graph Gateway 的只读场景面。可见范围就是该组织，与业务读 RPC 相同；
	// "网关会话不能调业务读写 RPC"由 auth.client_allowlists 保证，不压在方法规则里。
	"/dev.v1.EngineeringSceneService/GetProjectEngineering": {RequireOrganization: true},
}

// TenantResolver 是 auth 对控制面的最小依赖：解析租户与成员关系。
// 定义成接口而不是直接依赖 *tenant.Store，测试可以注入假实现。
type TenantResolver interface {
	ResolveOrganization(ctx context.Context, issuer, keycloakOrgID, alias string) (tenant.Organization, error)
	GetOrganization(ctx context.Context, id uuid.UUID) (tenant.Organization, error)
	ResolveMember(ctx context.Context, organizationID uuid.UUID, issuer, subject string) (tenant.Member, error)
}

type Authenticator struct {
	enabled   bool
	verifiers map[string]*oidc.IDTokenVerifier
	tenants   TenantResolver
	demo      Principal
	// clientAllowlists 按客户端（azp）限定可调方法的全集；不在名单的客户端不受影响。
	clientAllowlists map[string][]string
}

func New(ctx context.Context, cfg config.AuthConfig) (*Authenticator, error) {
	allowlists, err := normalizeClientAllowlists(cfg.ClientAllowlists)
	if err != nil {
		return nil, err
	}
	if !cfg.Enabled {
		orgID, err := uuid.Parse(cfg.DemoOrganizationID)
		if err != nil {
			return nil, fmt.Errorf("auth.demo_organization_id: %w", err)
		}
		return &Authenticator{
			enabled: false,
			demo: Principal{
				Subject:            cfg.DemoSubject,
				Type:               "HUMAN",
				Issuer:             "demo",
				OrganizationID:     orgID,
				OrganizationCode:   "devmaster-local",
				OrganizationStatus: tenant.StatusActive,
				Roles:              cfg.DemoRoles,
			},
		}, nil
	}
	issuers := cfg.EffectiveIssuers()
	if len(issuers) == 0 {
		return nil, fmt.Errorf("auth: no issuers configured")
	}
	verifiers := make(map[string]*oidc.IDTokenVerifier, len(issuers))
	for _, item := range issuers {
		if strings.TrimSpace(item.Issuer) == "" || strings.TrimSpace(item.Audience) == "" {
			return nil, fmt.Errorf("auth issuer %q: issuer and audience are required", item.Issuer)
		}
		provider, err := oidc.NewProvider(ctx, item.Issuer)
		if err != nil {
			return nil, fmt.Errorf("discover OIDC provider %s: %w", item.Issuer, err)
		}
		verifiers[item.Issuer] = provider.Verifier(&oidc.Config{ClientID: item.Audience})
	}
	return &Authenticator{enabled: true, verifiers: verifiers, clientAllowlists: allowlists}, nil
}

// normalizeClientAllowlists 校验并复制"按客户端的方法白名单"。
//
// 名单里出现未登记的方法多半是 RPC 改名后忘了同步。放过去是静默的：要么多拒
// 一个本该放行的调用，要么（名单为空时）把该客户端全拒。所以启动即拒。
func normalizeClientAllowlists(configured map[string][]string) (map[string][]string, error) {
	if len(configured) == 0 {
		return nil, nil
	}
	out := make(map[string][]string, len(configured))
	for client, methods := range configured {
		client = strings.TrimSpace(client)
		if client == "" {
			return nil, errors.New("auth client_allowlists: client id is required")
		}
		allowed := make([]string, 0, len(methods))
		for _, method := range methods {
			method = strings.TrimSpace(method)
			if _, ok := MethodRules[method]; !ok {
				return nil, fmt.Errorf("auth client_allowlists[%s]: %s is not registered in the authorization matrix", client, method)
			}
			allowed = append(allowed, method)
		}
		out[client] = allowed
	}
	return out, nil
}

// WithTenantResolver 注入控制面解析器。启用 auth 时未注入会 fail-closed。
func (a *Authenticator) WithTenantResolver(resolver TenantResolver) *Authenticator {
	a.tenants = resolver
	return a
}

// UnaryInterceptor 验证身份并注入 Principal，然后按矩阵授权。
func (a *Authenticator) UnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		// 反射是开发工具；生产应由网关关闭，这里不额外开口子。
		if strings.HasPrefix(info.FullMethod, "/grpc.reflection.") {
			return handler(ctx, req)
		}
		rule, ok := MethodRules[info.FullMethod]
		if !ok {
			return nil, status.Errorf(codes.PermissionDenied,
				"%s is not registered in the authorization matrix", info.FullMethod)
		}

		principal, err := a.principalFrom(ctx)
		if err != nil {
			return nil, err
		}
		// 按客户端的方法白名单：名单内的客户端只能调列出的方法。给只读接入方用
		// ——拿到 devmaster 受众的人员令牌，不等于那个应用能调业务读写 RPC。
		if allowed, restricted := a.clientAllowlists[principal.ClientID]; restricted && !containsString(allowed, info.FullMethod) {
			return nil, status.Errorf(codes.PermissionDenied,
				"client %q is not allowed to call %s", principal.ClientID, info.FullMethod)
		}
		if rule.RequireOrganization && principal.OrganizationID == uuid.Nil {
			return nil, status.Error(codes.Unauthenticated, "token has no organization")
		}
		if rule.Write && principal.OrganizationStatus != tenant.StatusActive {
			return nil, status.Error(codes.PermissionDenied, "organization is not active (read-only)")
		}
		for _, role := range rule.Roles {
			if !principal.HasRole(role) {
				return nil, status.Errorf(codes.PermissionDenied, "role %s is required", role)
			}
		}
		if len(rule.AnyRoles) > 0 {
			matched := false
			for _, role := range rule.AnyRoles {
				if principal.HasRole(role) {
					matched = true
					break
				}
			}
			if !matched {
				return nil, status.Errorf(codes.PermissionDenied, "one of roles %v is required", rule.AnyRoles)
			}
		}
		return handler(WithPrincipal(ctx, principal), req)
	}
}

func (a *Authenticator) principalFrom(ctx context.Context) (Principal, error) {
	if !a.enabled {
		return a.demo, nil
	}
	raw, err := bearerToken(ctx)
	if err != nil {
		return Principal{}, err
	}
	issuer, err := tokenIssuer(raw)
	if err != nil {
		return Principal{}, status.Errorf(codes.Unauthenticated, "invalid token: %v", err)
	}
	verifier, ok := a.verifiers[issuer]
	if !ok {
		return Principal{}, status.Error(codes.Unauthenticated, "token issuer is not configured")
	}
	token, err := verifier.Verify(ctx, raw)
	if err != nil {
		return Principal{}, status.Errorf(codes.Unauthenticated, "invalid token: %v", err)
	}
	var claims struct {
		Organization    map[string]organizationClaim `json:"organization"`
		OrganizationID  string                       `json:"org_id"`
		OrganizationIDs []string                     `json:"org_ids"`
		Azp             string                       `json:"azp"`
	}
	if err := token.Claims(&claims); err != nil {
		return Principal{}, status.Errorf(codes.Unauthenticated, "invalid claims: %v", err)
	}
	if a.tenants == nil {
		return Principal{}, status.Error(codes.Internal, "tenant resolver is not configured")
	}
	org, err := a.organizationFromClaims(ctx, issuer, claims.Organization, claims.OrganizationID, claims.OrganizationIDs)
	if err != nil {
		return Principal{}, err
	}
	member, err := a.tenants.ResolveMember(ctx, org.ID, issuer, token.Subject)
	if errors.Is(err, tenant.ErrNotFound) {
		return Principal{}, status.Error(codes.PermissionDenied, "principal is not a member of this organization")
	}
	if err != nil {
		return Principal{}, status.Errorf(codes.Internal, "resolve organization membership: %v", err)
	}
	if !member.Active() {
		return Principal{}, status.Error(codes.PermissionDenied, "organization membership is suspended")
	}
	if len(member.Roles) == 0 {
		return Principal{}, status.Error(codes.PermissionDenied, "organization membership has no roles")
	}
	// realm_access.roles 不参与租户授权；roles 一律取自 organization_members。
	principalType := member.PrincipalType
	if principalType == "" {
		principalType = "HUMAN"
	}
	return Principal{
		Subject:            token.Subject,
		Type:               principalType,
		Issuer:             issuer,
		ClientID:           strings.TrimSpace(claims.Azp),
		OrganizationID:     org.ID,
		OrganizationCode:   org.Code,
		OrganizationStatus: org.Status,
		Roles:              member.Roles,
	}, nil
}

func (a *Authenticator) organizationFromClaims(
	ctx context.Context,
	issuer string,
	organizations map[string]organizationClaim,
	single string,
	many []string,
) (tenant.Organization, error) {
	if len(organizations) > 0 {
		aliases := make([]string, 0, len(organizations))
		for alias := range organizations {
			aliases = append(aliases, alias)
		}
		selected := ""
		switch len(aliases) {
		case 1:
			selected = aliases[0]
		default:
			selected = metadataValue(ctx, "x-organization-code")
			if selected == "" {
				return tenant.Organization{}, status.Errorf(codes.Unauthenticated,
					"token belongs to %d organizations; x-organization-code is required", len(aliases))
			}
			if _, ok := organizations[selected]; !ok {
				return tenant.Organization{}, status.Error(codes.Unauthenticated,
					"x-organization-code is not present in the token organization claim")
			}
		}
		claim := organizations[selected]
		org, err := a.tenants.ResolveOrganization(ctx, issuer, claim.ID, selected)
		if errors.Is(err, tenant.ErrNotFound) {
			return tenant.Organization{}, status.Error(codes.Unauthenticated,
				"organization is not registered in devmaster")
		}
		if err != nil {
			return tenant.Organization{}, status.Errorf(codes.Internal, "resolve organization: %v", err)
		}
		return org, nil
	}

	// legacy org_id/org_ids：值是本地 organization UUID，不是 Keycloak org id。
	requested := strings.TrimSpace(single)
	if requested == "" {
		switch len(many) {
		case 0:
			return tenant.Organization{}, status.Error(codes.Unauthenticated, "token has no organization claim")
		case 1:
			requested = strings.TrimSpace(many[0])
		default:
			requested = metadataValue(ctx, "x-organization-id")
			if requested == "" {
				return tenant.Organization{}, status.Errorf(codes.Unauthenticated,
					"token belongs to %d organizations; x-organization-id is required", len(many))
			}
			found := false
			for _, item := range many {
				if strings.TrimSpace(item) == requested {
					found = true
					break
				}
			}
			if !found {
				return tenant.Organization{}, status.Error(codes.Unauthenticated,
					"x-organization-id is not present in the token org_ids claim")
			}
		}
	}
	orgID, err := uuid.Parse(requested)
	if err != nil {
		return tenant.Organization{}, status.Errorf(codes.Unauthenticated, "organization is not a UUID: %q", requested)
	}
	org, err := a.tenants.GetOrganization(ctx, orgID)
	if errors.Is(err, tenant.ErrNotFound) {
		return tenant.Organization{}, status.Error(codes.Unauthenticated, "organization is not registered in devmaster")
	}
	if err != nil {
		return tenant.Organization{}, status.Errorf(codes.Internal, "resolve organization: %v", err)
	}
	return org, nil
}

func tokenIssuer(raw string) (string, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", fmt.Errorf("decode token payload: %w", err)
	}
	var claims struct {
		Issuer string `json:"iss"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", fmt.Errorf("decode token claims: %w", err)
	}
	if strings.TrimSpace(claims.Issuer) == "" {
		return "", fmt.Errorf("token has no iss claim")
	}
	return claims.Issuer, nil
}

func metadataValue(ctx context.Context, key string) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	values := md.Get(key)
	if len(values) == 0 {
		return ""
	}
	return strings.TrimSpace(values[0])
}

func bearerToken(ctx context.Context) (string, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", status.Error(codes.Unauthenticated, "missing metadata")
	}
	values := md.Get("authorization")
	if len(values) == 0 {
		return "", status.Error(codes.Unauthenticated, "missing authorization header")
	}
	const prefix = "bearer "
	value := values[0]
	if len(value) < len(prefix) || !strings.EqualFold(value[:len(prefix)], prefix) {
		return "", status.Error(codes.Unauthenticated, "authorization must be Bearer")
	}
	return strings.TrimSpace(value[len(prefix):]), nil
}
