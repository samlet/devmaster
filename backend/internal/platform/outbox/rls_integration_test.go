package outbox_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/dbtest"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/outbox"
)

func TestOutboxRLSAppVsRelay(t *testing.T) {
	app := dbtest.DB(t)
	relay := dbtest.RelayDB(t)
	dbtest.Cleanup(t)

	orgA, orgB := uuid.New(), uuid.New()
	dbtest.Organization(t, orgA)
	dbtest.Organization(t, orgB)
	for _, org := range []uuid.UUID{orgA, orgB} {
		event, err := outbox.NewEvent(outbox.NewEventParams{
			OrganizationID:   org,
			Producer:         "test",
			AggregateType:    "product",
			AggregateID:      uuid.New(),
			AggregateVersion: 1,
			EventType:        "dev.v1.product.created",
			Payload:          map[string]any{"org": org.String()},
		})
		if err != nil {
			t.Fatalf("new event: %v", err)
		}
		if err := app.InOrgTx(context.Background(), org, func(tx *sql.Tx) error {
			return outbox.NewRepository().Insert(context.Background(), tx, event)
		}); err != nil {
			t.Fatalf("insert event for %s: %v", org, err)
		}
	}

	count := func(db interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}, guc bool, org uuid.UUID) int {
		t.Helper()
		var n int
		if guc {
			if err := app.InOrgTx(context.Background(), org, func(tx *sql.Tx) error {
				return tx.QueryRowContext(context.Background(), `SELECT count(*) FROM outbox_events`).Scan(&n)
			}); err != nil {
				t.Fatalf("count with guc: %v", err)
			}
			return n
		}
		if err := db.QueryRowContext(context.Background(), `SELECT count(*) FROM outbox_events`).Scan(&n); err != nil {
			t.Fatalf("count without guc: %v", err)
		}
		return n
	}

	if got := count(app.SQL, false, uuid.Nil); got != 0 {
		t.Fatalf("app without GUC sees %d outbox rows, want 0", got)
	}
	if got := count(app.SQL, true, orgA); got != 1 {
		t.Fatalf("app with org A sees %d outbox rows, want 1", got)
	}
	if got := count(app.SQL, true, orgB); got != 1 {
		t.Fatalf("app with org B sees %d outbox rows, want 1", got)
	}
	var relayCount int
	if err := relay.SQL.QueryRowContext(context.Background(), `SELECT count(*) FROM outbox_events`).Scan(&relayCount); err != nil {
		t.Fatalf("relay count: %v", err)
	}
	if relayCount != 2 {
		t.Fatalf("relay sees %d outbox rows, want 2", relayCount)
	}

	_, err := app.SQL.ExecContext(context.Background(),
		`UPDATE outbox_events SET attempts = attempts WHERE organization_id = $1`, orgA)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("app must not UPDATE outbox, err=%v", err)
	}
	if _, err := relay.SQL.ExecContext(context.Background(),
		`UPDATE outbox_events SET attempts = attempts WHERE organization_id = $1`, orgA); err != nil {
		t.Fatalf("relay update failed: %v", err)
	}
}

func TestInboxRLSAppOnly(t *testing.T) {
	app := dbtest.DB(t)
	relay := dbtest.RelayDB(t)
	dbtest.Cleanup(t)

	orgA, orgB := uuid.New(), uuid.New()
	dbtest.Organization(t, orgA)
	dbtest.Organization(t, orgB)
	for _, org := range []uuid.UUID{orgA, orgB} {
		eventID := uuid.NewString()
		if err := app.InOrgTx(context.Background(), org, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(context.Background(), `
				INSERT INTO inbox_events
					(organization_id, source_system, event_id, event_type, payload, payload_sha256, status)
				VALUES ($1, 'test', $2, 'dev.v1.test', '{}'::jsonb, decode(repeat('00', 32), 'hex'), 'RECEIVED')`,
				org, eventID)
			return err
		}); err != nil {
			t.Fatalf("insert inbox for %s: %v", org, err)
		}
	}

	var n int
	if err := app.InOrgTx(context.Background(), orgA, func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `SELECT count(*) FROM inbox_events`).Scan(&n)
	}); err != nil || n != 1 {
		t.Fatalf("app with org A sees %d inbox rows, err=%v", n, err)
	}
	if err := app.SQL.QueryRowContext(context.Background(), `SELECT count(*) FROM inbox_events`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("app without GUC sees %d inbox rows, err=%v", n, err)
	}
	var ignored int
	err := relay.SQL.QueryRowContext(context.Background(), `SELECT count(*) FROM inbox_events`).Scan(&ignored)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Fatalf("relay must not read inbox, err=%v", err)
	}
}
