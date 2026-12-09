package tenant

import (
	"context"
	"fmt"
)

type Binding struct {
	Organization   Organization
	TenantRef      string
	SubscriptionID string
}

// FindBinding 按 tenant_ref 或 org_<uuid> 找绑定与组织。
func (s *Store) FindBinding(ctx context.Context, ref string) (Binding, error) {
	tx, err := s.db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return Binding{}, fmt.Errorf("begin binding transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	orgID, tenantRef, subscriptionID, _, err := s.findBindingTx(ctx, tx, ref)
	if err != nil {
		return Binding{}, err
	}
	org, err := s.getOrganizationTx(ctx, tx, orgID)
	if err != nil {
		return Binding{}, err
	}
	return Binding{Organization: org, TenantRef: tenantRef, SubscriptionID: subscriptionID}, nil
}

type Usage struct {
	Binding
	Seats int
}

// Usage 返回当前席位事实。生产席位应以 Keycloak Organization 成员为准；
// 这里先返回本地成员数，P4 再接 Keycloak Admin API 并保留该字段口径。
func (s *Store) Usage(ctx context.Context, ref string) (Usage, error) {
	binding, err := s.FindBinding(ctx, ref)
	if err != nil {
		return Usage{}, err
	}
	var seats int
	err = s.db.SQL.QueryRowContext(ctx, `
		SELECT count(*) FROM organization_members
		 WHERE organization_id = $1 AND status = 'ACTIVE'`, binding.Organization.ID).Scan(&seats)
	if err != nil {
		return Usage{}, fmt.Errorf("count tenant members: %w", err)
	}
	return Usage{Binding: binding, Seats: seats}, nil
}
