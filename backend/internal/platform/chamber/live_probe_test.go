package chamber_test

import (
	"os"
	"testing"
	"time"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/chamber"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/config"
)

// TestLiveChamberDeployment 是跨仓真栈探针：真实 Keycloak 机器令牌 → 真实
// chamber gRPC → 真实 PG/RLS，验证四件事一起成立——令牌断言（aud /
// chamber_machine / 无 organization）、optional scope 被显式请求、目标租户
// 头核对、以及三态映射。
//
// 为什么必须门控而不进默认测试：它依赖一个跑着的 chamber、一个配好
// deployment:read 的 orchard client，以及库里已登记的会员 + 部署资质。
// 缺任何一样都会红，而那不是代码回归。
//
// 门控：DEVMASTER_CHAMBER_LIVE_PROBE=1。其余参数从环境读，缺则视为配置错误
// 而不是跳过——开了总开关却没给明细，通常是打错字。
func TestLiveChamberDeployment(t *testing.T) {
	if os.Getenv("DEVMASTER_CHAMBER_LIVE_PROBE") != "1" {
		t.Skip("set DEVMASTER_CHAMBER_LIVE_PROBE=1 with the CHAMBER_LIVE_* variables")
	}
	env := func(name string) string {
		value := os.Getenv(name)
		if value == "" {
			t.Fatalf("DEVMASTER_CHAMBER_LIVE_PROBE requires %s", name)
		}
		return value
	}
	cfg := config.ChamberConfig{
		Enabled:      true,
		Address:      env("CHAMBER_LIVE_ADDRESS"),
		TokenURL:     env("CHAMBER_LIVE_TOKEN_URL"),
		ClientID:     env("CHAMBER_LIVE_CLIENT_ID"),
		ClientSecret: env("CHAMBER_LIVE_CLIENT_SECRET"),
		TenantID:     env("CHAMBER_LIVE_TENANT_ID"),
		Timeout:      5 * time.Second,
	}
	organizationRef := env("CHAMBER_LIVE_ORGANIZATION_REF")
	memberRef := env("CHAMBER_LIVE_MEMBER_REF")
	deploymentRef := env("CHAMBER_LIVE_DEPLOYMENT_REF")

	client, err := chamber.New(t.Context(), cfg)
	if err != nil {
		t.Fatalf("chamber client: %v", err)
	}
	defer client.Close()

	valid, err := client.CheckDeployment(t.Context(), organizationRef, memberRef, deploymentRef)
	if err != nil {
		t.Fatalf("check approved registration: %v", err)
	}
	if valid.State != chamber.StateValid {
		t.Fatalf("approved registration = %s (%s), want VALID", valid.State, valid.Reason)
	}
	if valid.MembershipRef == "" || valid.QualificationRef == "" {
		t.Fatalf("admitted verdict must carry both refs: %+v", valid)
	}

	// 同一个部署引用换一家没入会的企业：必须是 DENIED 而不是 UNKNOWN——
	// 后者会掩盖"这台机器其实连不上"的故障。
	other, err := client.CheckDeployment(t.Context(), organizationRef, memberRef+"-NOT-A-MEMBER", deploymentRef)
	if err != nil {
		t.Fatalf("check unknown enterprise: %v", err)
	}
	if other.State != chamber.StateInvalid {
		t.Fatalf("unknown enterprise = %s (%s), want INVALID", other.State, other.Reason)
	}
	if other.Reason == "" {
		t.Fatal("DENIED must explain which gate failed")
	}
}
