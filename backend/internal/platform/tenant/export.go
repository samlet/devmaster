package tenant

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/database"
)

var (
	ErrGone           = errors.New("tenant resource is gone")
	ErrExportTooLarge = errors.New("export too large")
)

const exportMaxRows = 50000

var exportTables = []string{
	"products", "work_items", "work_item_events", "work_item_links", "comments",
	"boards", "sprints", "sprint_scope_events", "sprint_snapshots",
	"versions", "release_records", "work_logs", "work_item_commits",
	"repo_sync_cursors", "report_daily_snapshots",
}

type Exporter struct {
	control *Store
	runtime *database.DB
	dir     string
}

func NewExporter(control *Store, runtime *database.DB, dir string) *Exporter {
	if dir == "" {
		dir = ".runtime/exports"
	}
	return &Exporter{control: control, runtime: runtime, dir: dir}
}

type ExportResult struct {
	ID          uuid.UUID
	Digest      string
	Counts      map[string]int
	GeneratedAt time.Time
	Bytes       int
	ExpiresAt   time.Time
}

// ListMembers 返回组织全部成员（含 SUSPENDED），供导出与控制面展示。
func (s *Store) ListMembers(ctx context.Context, organizationID uuid.UUID) ([]Member, error) {
	rows, err := s.db.SQL.QueryContext(ctx, `
		SELECT organization_id, issuer, subject, coalesce(anchor_id, ''),
		       principal_type, array_to_json(roles)::text, status
		  FROM organization_members
		 WHERE organization_id = $1
		 ORDER BY issuer, subject`, organizationID)
	if err != nil {
		return nil, fmt.Errorf("list organization members: %w", err)
	}
	defer rows.Close()

	var members []Member
	for rows.Next() {
		var (
			member   Member
			rolesRaw string
		)
		if err := rows.Scan(&member.OrganizationID, &member.Issuer, &member.Subject,
			&member.AnchorID, &member.PrincipalType, &rolesRaw, &member.Status); err != nil {
			return nil, fmt.Errorf("scan organization member: %w", err)
		}
		if err := json.Unmarshal([]byte(rolesRaw), &member.Roles); err != nil {
			return nil, fmt.Errorf("decode organization member roles: %w", err)
		}
		members = append(members, member)
	}
	return members, rows.Err()
}

func (e *Exporter) Export(ctx context.Context, ref string) (ExportResult, error) {
	binding, err := e.control.FindBinding(ctx, ref)
	if err != nil {
		return ExportResult{}, err
	}
	if err := os.MkdirAll(e.dir, 0o700); err != nil {
		return ExportResult{}, fmt.Errorf("create export dir: %w", err)
	}

	members, err := e.control.ListMembers(ctx, binding.Organization.ID)
	if err != nil {
		return ExportResult{}, err
	}
	data := map[string]any{
		"organization":         binding.Organization,
		"organization_members": members,
	}
	counts := map[string]int{
		"organization_members": len(members),
	}

	for _, table := range exportTables {
		raw, count, err := e.exportTable(ctx, binding.Organization.ID, table)
		if err != nil {
			return ExportResult{}, err
		}
		data[table] = json.RawMessage(raw)
		counts[table] = count
	}

	dataJSON, err := json.Marshal(data)
	if err != nil {
		return ExportResult{}, fmt.Errorf("marshal export data: %w", err)
	}
	digest := sha256.Sum256(dataJSON)
	id := uuid.New()
	expiresAt := time.Now().UTC().Add(30 * time.Minute)
	envelope := map[string]any{
		"version":         1,
		"exportedAt":      time.Now().UTC().Format(time.RFC3339),
		"organizationRef": binding.Organization.Ref(),
		"code":            binding.Organization.Code,
		"counts":          counts,
		"digest":          "sha256:" + hex.EncodeToString(digest[:]),
		"data":            json.RawMessage(dataJSON),
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return ExportResult{}, fmt.Errorf("marshal export envelope: %w", err)
	}
	bodyRef := filepath.Join(e.dir, id.String()+".json")
	if err := os.WriteFile(bodyRef, body, 0o600); err != nil {
		return ExportResult{}, fmt.Errorf("write export body: %w", err)
	}
	countsJSON, _ := json.Marshal(counts)
	_, err = e.control.db.SQL.ExecContext(ctx, `
		INSERT INTO tenant_export_deliveries
			(id, organization_id, digest, counts, body_ref, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		id, binding.Organization.ID, digest[:], countsJSON, bodyRef, expiresAt)
	if err != nil {
		_ = os.Remove(bodyRef)
		return ExportResult{}, fmt.Errorf("insert export delivery: %w", err)
	}
	return ExportResult{
		ID: id, Digest: "sha256:" + hex.EncodeToString(digest[:]),
		Counts: counts, GeneratedAt: time.Now().UTC(), Bytes: len(body), ExpiresAt: expiresAt,
	}, nil
}

func (e *Exporter) exportTable(ctx context.Context, organizationID uuid.UUID, table string) ([]byte, int, error) {
	var raw string
	err := e.runtime.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		query := fmt.Sprintf(`
			SELECT coalesce(json_agg(row_to_json(t) ORDER BY t::text), '[]'::json)::text
			  FROM (SELECT * FROM %s WHERE organization_id = $1) t`, table)
		return tx.QueryRowContext(ctx, query, organizationID).Scan(&raw)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("export %s: %w", table, err)
	}
	var rows []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		return nil, 0, fmt.Errorf("decode export %s: %w", table, err)
	}
	if len(rows) > exportMaxRows {
		return nil, 0, fmt.Errorf("%w: %s has %d rows", ErrExportTooLarge, table, len(rows))
	}
	return []byte(raw), len(rows), nil
}

// Redeem 读取一次性导出正文，并在事务内核销；重复/过期返回 ErrGone。
func (e *Exporter) Redeem(ctx context.Context, ref string) ([]byte, error) {
	id, err := uuid.Parse(ref)
	if err != nil {
		return nil, ErrGone
	}
	var (
		bodyRef   string
		expiresAt time.Time
		redeemed  sql.NullTime
	)
	err = e.control.db.SQL.QueryRowContext(ctx, `
		SELECT body_ref, expires_at, redeemed_at
		  FROM tenant_export_deliveries WHERE id = $1`, id).
		Scan(&bodyRef, &expiresAt, &redeemed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrGone
	}
	if err != nil {
		return nil, fmt.Errorf("load export delivery: %w", err)
	}
	if redeemed.Valid || time.Now().After(expiresAt) {
		return nil, ErrGone
	}
	body, err := os.ReadFile(bodyRef)
	if err != nil {
		return nil, fmt.Errorf("read export body: %w", err)
	}
	result, err := e.control.db.SQL.ExecContext(ctx, `
		UPDATE tenant_export_deliveries
		   SET redeemed_at = now()
		 WHERE id = $1 AND redeemed_at IS NULL AND expires_at > now()`, id)
	if err != nil {
		return nil, fmt.Errorf("redeem export delivery: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected == 0 {
		return nil, ErrGone
	}
	return body, nil
}
