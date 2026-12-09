// Package database 负责连接池与"按组织开事务"。
//
// 组织隔离靠两件事同时成立：
//  1. 每条业务查询都带 organization_id 谓词（应用层）；
//  2. 数据库 RLS 用 app.organization_id 兜底（迁移里 FORCE ROW LEVEL SECURITY）。
//
// 第 2 条要求每个事务先把这个 GUC 设进去，否则 RLS 谓词恒为 NULL，
// 查询会"看不到任何行"——不是报错，是静默空结果，很容易被当成没数据。
package database

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib" // pgx 的 database/sql 驱动

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/config"
)

type DB struct {
	SQL *sql.DB
}

func Open(ctx context.Context, cfg config.DatabaseConfig, logger *slog.Logger) (*DB, error) {
	return OpenDSN(ctx, cfg.DSN(), cfg.MaxOpenConns, cfg.MaxIdleConns, cfg.ConnMaxLifetime, logger)
}

// OpenDSN 按显式 DSN 开连接。P2 起 server/worker/consumer/relay 各自用自己的角色
// 连接，不再共用 cfg.DSN()；这里不解析业务配置，只负责连接与日志。
func OpenDSN(ctx context.Context, dsn string, maxOpen, maxIdle int, lifetime time.Duration, logger *slog.Logger) (*DB, error) {
	pool, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	pool.SetMaxOpenConns(maxOpen)
	pool.SetMaxIdleConns(maxIdle)
	pool.SetConnMaxLifetime(lifetime)

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.PingContext(pingCtx); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("ping database %s: %w", redactedDSN(dsn), err)
	}
	logger.Info("database connected", slog.String("target", redactedDSN(dsn)))
	return &DB{SQL: pool}, nil
}

// VerifyRuntimeRole 在启动时证明运行角色真的受 RLS 约束。
// 误配成 owner/superuser 时 RLS 会静默失效，必须在进程起来前拒绝。
func VerifyRuntimeRole(ctx context.Context, db *DB) error {
	var (
		current   string
		superuser bool
		bypassRLS bool
		canLogin  bool
	)
	err := db.SQL.QueryRowContext(ctx, `
		SELECT current_user, rolsuper, rolbypassrls, rolcanlogin
		  FROM pg_roles WHERE rolname = current_user`).
		Scan(&current, &superuser, &bypassRLS, &canLogin)
	if err != nil {
		return fmt.Errorf("verify runtime role: %w", err)
	}
	if superuser {
		return fmt.Errorf("runtime role %s is superuser; RLS is bypassed", current)
	}
	if bypassRLS {
		return fmt.Errorf("runtime role %s has BYPASSRLS; RLS is bypassed", current)
	}
	if !canLogin {
		return fmt.Errorf("runtime role %s cannot login", current)
	}
	var owned int
	if err := db.SQL.QueryRowContext(ctx, `
		SELECT count(*) FROM pg_tables
		 WHERE schemaname = 'public' AND tableowner = current_user`).Scan(&owned); err != nil {
		return fmt.Errorf("verify runtime role ownership: %w", err)
	}
	if owned > 0 {
		return fmt.Errorf("runtime role %s owns %d table(s); it must be non-owner", current, owned)
	}
	var canCreate bool
	if err := db.SQL.QueryRowContext(ctx,
		`SELECT has_schema_privilege(current_user, 'public', 'CREATE')`).Scan(&canCreate); err != nil {
		return fmt.Errorf("verify runtime schema privilege: %w", err)
	}
	if canCreate {
		return fmt.Errorf("runtime role %s can CREATE in public schema; revoke it", current)
	}
	return nil
}

// VerifyRelayRole 只允许 devmaster_relay 这类显式 BYPASSRLS 的运维角色。
func VerifyRelayRole(ctx context.Context, db *DB) error {
	var (
		current   string
		superuser bool
		bypassRLS bool
		canLogin  bool
	)
	err := db.SQL.QueryRowContext(ctx, `
		SELECT current_user, rolsuper, rolbypassrls, rolcanlogin
		  FROM pg_roles WHERE rolname = current_user`).
		Scan(&current, &superuser, &bypassRLS, &canLogin)
	if err != nil {
		return fmt.Errorf("verify relay role: %w", err)
	}
	if superuser {
		return fmt.Errorf("relay role %s is superuser; use a dedicated BYPASSRLS role", current)
	}
	if !bypassRLS {
		return fmt.Errorf("relay role %s must have BYPASSRLS to scan all tenants", current)
	}
	if !canLogin {
		return fmt.Errorf("relay role %s cannot login", current)
	}
	return nil
}

func redactedDSN(dsn string) string {
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Host == "" {
		return "database"
	}
	user := ""
	if parsed.User != nil {
		user = parsed.User.Username() + "@"
	}
	return fmt.Sprintf("%s%s/%s", user, parsed.Host, strings.TrimPrefix(parsed.Path, "/"))
}

func (d *DB) Close() error { return d.SQL.Close() }

// InOrgTx 在事务内设置组织上下文后执行 fn。
//
// set_config(..., true) 的第三个参数是 is_local：事务结束自动失效，
// 不会把组织串到连接池里下一个借到这条连接的请求上。用 SET 会串。
func (d *DB) InOrgTx(ctx context.Context, organizationID uuid.UUID, fn func(*sql.Tx) error) error {
	if organizationID == uuid.Nil {
		return fmt.Errorf("organization_id is required")
	}
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`SELECT set_config('app.organization_id', $1, true)`, organizationID.String()); err != nil {
		return fmt.Errorf("set organization context: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

// Ping 供健康检查使用。
func (d *DB) Ping(ctx context.Context) error { return d.SQL.PingContext(ctx) }
