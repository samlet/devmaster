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
