package tenant_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/dbtest"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/tenant"
)

// 商会绑定全有全无：只给一半必须在开户事务之前就拒绝。
// 这里用零值 Store 是刻意的——校验先于 BeginTx，任何触碰数据库的实现
// 都会以 panic 的形式让这条测试失败，而不是静默放过半套绑定。
func TestProvisionRejectsHalfChamberBinding(t *testing.T) {
	store := tenant.NewStore(nil)
	base := tenant.ProvisionInput{
		TenantRef:    "tenant_" + uuid.NewString(),
		ProvisionKey: "sub-x/1",
		Code:         "half-binding",
		AdminIssuer:  "https://idp.example.com/realms/orchard",
		AdminSubjects: []string{
			"admin-1",
		},
	}

	cases := []struct {
		name string
		in   tenant.ProvisionInput
	}{
		{
			name: "only chamber organization ref",
			in: func() tenant.ProvisionInput {
				v := base
				v.ChamberOrganizationRef = "chamber:test:" + uuid.NewString()
				return v
			}(),
		},
		{
			name: "only chamber member ref",
			in: func() tenant.ProvisionInput {
				v := base
				v.ChamberMemberRef = "ACME-PAPER"
				return v
			}(),
		},
		{
			name: "organization ref is a numeric id",
			in: func() tenant.ProvisionInput {
				v := base
				v.ChamberOrganizationRef = "9"
				v.ChamberMemberRef = "ACME-PAPER"
				return v
			}(),
		},
		{
			name: "organization ref carries the enterprise code instead",
			in: func() tenant.ProvisionInput {
				v := base
				v.ChamberOrganizationRef = "ACME-PAPER"
				v.ChamberMemberRef = "ACME-PAPER"
				return v
			}(),
		},
		{
			name: "member ref carries a space",
			in: func() tenant.ProvisionInput {
				v := base
				v.ChamberOrganizationRef = "chamber:test:" + uuid.NewString()
				v.ChamberMemberRef = "ACME PAPER"
				return v
			}(),
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := store.Provision(context.Background(), c.in)
			if !errors.Is(err, tenant.ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
		})
	}
}

// 完整绑定：两条引用都落库，读取侧成对返回。
func TestProvisionPersistsChamberBinding(t *testing.T) {
	dbtest.Require(t)
	dbtest.Cleanup(t)
	store := tenant.NewStore(dbtest.ControlDB(t))

	chamberOrgRef := "chamber:it-" + uuid.NewString()[:8] + ":" + uuid.NewString()
	memberRef := "IT-" + uuid.NewString()[:8]
	code := "ch-" + uuid.NewString()[:8]

	result, err := store.Provision(context.Background(), tenant.ProvisionInput{
		TenantRef:              "tenant_" + uuid.NewString(),
		ProvisionKey:           "sub-" + uuid.NewString() + "/1",
		Code:                   code,
		DisplayName:            "商会绑定测试租户",
		ChamberOrganizationRef: chamberOrgRef,
		ChamberMemberRef:       memberRef,
		AdminIssuer:            "https://idp.example.com/realms/orchard",
		AdminSubjects:          []string{"admin-1"},
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}

	refs, err := store.ChamberBinding(context.Background(), result.Organization.ID)
	if err != nil {
		t.Fatalf("chamber binding: %v", err)
	}
	if refs.OrganizationRef != chamberOrgRef || refs.MemberRef != memberRef {
		t.Fatalf("binding = %+v, want %s / %s", refs, chamberOrgRef, memberRef)
	}
}

// 只有一条时读取侧返回 ErrNotFound：调用方必须 fail-closed，不能把半套
// 绑定当成"已配置商会"。
func TestChamberBindingRequiresBothRefs(t *testing.T) {
	dbtest.Require(t)
	dbtest.Cleanup(t)
	db := dbtest.ControlDB(t)
	store := tenant.NewStore(db)

	code := "ch2-" + uuid.NewString()[:8]
	result, err := store.Provision(context.Background(), tenant.ProvisionInput{
		TenantRef:    "tenant_" + uuid.NewString(),
		ProvisionKey: "sub-" + uuid.NewString() + "/1",
		Code:         code,
		DisplayName:  "半套绑定测试租户",
		AdminIssuer:  "https://idp.example.com/realms/orchard",
		AdminSubjects: []string{
			"admin-1",
		},
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}

	// 绕过开户入口直接写半套，模拟人工补录 / 历史数据。
	if _, err := db.SQL.ExecContext(context.Background(), `
		INSERT INTO organization_external_refs (organization_id, system, external_id)
		VALUES ($1, 'chamber', $2)`,
		result.Organization.ID, "chamber:test:"+uuid.NewString()); err != nil {
		t.Fatalf("seed half binding: %v", err)
	}

	_, err = store.ChamberBinding(context.Background(), result.Organization.ID)
	if !errors.Is(err, tenant.ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}
