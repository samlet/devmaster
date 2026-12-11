package tenant

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// ExternalRef 读取租户在某个外部系统中的显式映射（如 PPM 的 labor company_ref）。
// 查不到返回 ErrNotFound；调用方必须 fail-closed，不能回落默认组织。
func (s *Store) ExternalRef(ctx context.Context, organizationID uuid.UUID, system string) (string, error) {
	var externalID string
	err := s.db.SQL.QueryRowContext(ctx, `
		SELECT external_id FROM organization_external_refs
		 WHERE organization_id = $1 AND system = $2`,
		organizationID, system).Scan(&externalID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("load external ref %s: %w", system, err)
	}
	return externalID, nil
}

// ChamberRefs 是商会维度的两条绑定：商会组织引用（哪家商会认的）与本企业
// 会员码（这家企业在商会里是谁）。二者必须成对出现——只给一半的绑定无法
// 调用准入（EvaluateProviderAdmission 两者都要），所以读取侧也不返回半套。
type ChamberRefs struct {
	OrganizationRef string
	MemberRef       string
}

// ChamberBinding 读取商会绑定。两条都在才返回；缺任意一条返回 ErrNotFound，
// 由调用方 fail-closed（不回落默认商会、不把空值当通配符）。
func (s *Store) ChamberBinding(ctx context.Context, organizationID uuid.UUID) (ChamberRefs, error) {
	rows, err := s.db.SQL.QueryContext(ctx, `
		SELECT system, external_id FROM organization_external_refs
		 WHERE organization_id = $1 AND system IN ('chamber', 'chamber_member')`,
		organizationID)
	if err != nil {
		return ChamberRefs{}, fmt.Errorf("load chamber refs: %w", err)
	}
	defer rows.Close()
	var refs ChamberRefs
	for rows.Next() {
		var system, externalID string
		if err := rows.Scan(&system, &externalID); err != nil {
			return ChamberRefs{}, fmt.Errorf("scan chamber ref: %w", err)
		}
		switch system {
		case "chamber":
			refs.OrganizationRef = externalID
		case "chamber_member":
			refs.MemberRef = externalID
		}
	}
	if err := rows.Err(); err != nil {
		return ChamberRefs{}, fmt.Errorf("read chamber refs: %w", err)
	}
	if refs.OrganizationRef == "" || refs.MemberRef == "" {
		return ChamberRefs{}, ErrNotFound
	}
	return refs, nil
}
