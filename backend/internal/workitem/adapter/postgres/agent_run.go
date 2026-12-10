package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/apperr"
	"github.com/xiaofeiwu/devmaster/backend/internal/workitem/domain"
)

func (r *Repository) StartAgentRun(ctx context.Context, organizationID, workItemID uuid.UUID,
	agentIssuer, agentSubject, leaseToken, runKey, command string) (domain.AgentRun, error) {
	var run domain.AgentRun
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		var existing domain.AgentRun
		err := tx.QueryRowContext(ctx, `
			SELECT id, status, run_key, command, exit_code, summary, started_at, finished_at
			  FROM agent_runs
			 WHERE organization_id = $1 AND run_key = $2`,
			organizationID, runKey).Scan(&existing.ID, &existing.Status, &existing.RunKey,
			&existing.Command, new(sql.NullInt64), new(sql.NullString),
			&existing.StartedAt, new(sql.NullTime))
		if err == nil {
			existing.OrganizationID = organizationID
			existing.WorkItemID = workItemID
			existing.AgentIssuer = agentIssuer
			existing.AgentSubject = agentSubject
			run = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("load existing run: %w", err)
		}
		var exists bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS(
				SELECT 1 FROM work_item_claims
				 WHERE organization_id = $1 AND work_item_id = $2
				   AND agent_issuer = $3 AND agent_subject = $4
				   AND lease_token = $5 AND expires_at > now()
			)`, organizationID, workItemID, agentIssuer, agentSubject, leaseToken).Scan(&exists); err != nil {
			return fmt.Errorf("check claim: %w", err)
		}
		if !exists {
			return apperr.FailedPrecondition("claim", "no active claim for this agent")
		}
		var exitCode sql.NullInt64
		var summary sql.NullString
		var finished sql.NullTime
		err = tx.QueryRowContext(ctx, `
			INSERT INTO agent_runs
				(organization_id, work_item_id, agent_issuer, agent_subject, run_key, command)
			VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING id, status, run_key, command, exit_code, summary, started_at, finished_at`,
			organizationID, workItemID, agentIssuer, agentSubject, runKey, command).
			Scan(&run.ID, &run.Status, &run.RunKey, &run.Command, &exitCode, &summary, &run.StartedAt, &finished)
		if err != nil {
			return fmt.Errorf("insert agent run: %w", err)
		}
		if exitCode.Valid {
			value := int(exitCode.Int64)
			run.ExitCode = &value
		}
		if summary.Valid {
			run.Summary = &summary.String
		}
		if finished.Valid {
			run.FinishedAt = &finished.Time
		}
		run.OrganizationID = organizationID
		run.WorkItemID = workItemID
		run.AgentIssuer = agentIssuer
		run.AgentSubject = agentSubject
		return nil
	})
	return run, err
}

func (r *Repository) FinishAgentRun(ctx context.Context, organizationID, runID uuid.UUID,
	agentIssuer, agentSubject string, status domain.AgentRunStatus, exitCode int, summary string) (domain.AgentRun, error) {
	var run domain.AgentRun
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		var code sql.NullInt64
		var note sql.NullString
		var finished sql.NullTime
		err := tx.QueryRowContext(ctx, `
			UPDATE agent_runs
			   SET status = $1, exit_code = $2, summary = nullif($3, ''),
			       finished_at = now()
			 WHERE organization_id = $4 AND id = $5
			   AND agent_issuer = $6 AND agent_subject = $7 AND status = 'RUNNING'
			 RETURNING id, work_item_id, status, command, exit_code, summary, started_at, finished_at`,
			string(status), exitCode, summary, organizationID, runID, agentIssuer, agentSubject).
			Scan(&run.ID, &run.WorkItemID, &run.Status, &run.Command, &code, &note, &run.StartedAt, &finished)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.NotFound("agent run not found or already finished")
		}
		if err != nil {
			return fmt.Errorf("finish agent run: %w", err)
		}
		if code.Valid {
			value := int(code.Int64)
			run.ExitCode = &value
		}
		if note.Valid {
			run.Summary = &note.String
		}
		if finished.Valid {
			run.FinishedAt = &finished.Time
		}
		run.OrganizationID = organizationID
		run.AgentIssuer = agentIssuer
		run.AgentSubject = agentSubject
		return nil
	})
	return run, err
}

func (r *Repository) ListAgentRuns(ctx context.Context, organizationID, workItemID uuid.UUID) ([]domain.AgentRun, error) {
	var runs []domain.AgentRun
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, work_item_id, agent_issuer, agent_subject, status, run_key, command,
			       exit_code, summary, started_at, finished_at
			  FROM agent_runs
			 WHERE organization_id = $1 AND work_item_id = $2
			 ORDER BY started_at DESC`, organizationID, workItemID)
		if err != nil {
			return fmt.Errorf("list agent runs: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var (
				run      domain.AgentRun
				code     sql.NullInt64
				note     sql.NullString
				finished sql.NullTime
			)
			if err := rows.Scan(&run.ID, &run.WorkItemID, &run.AgentIssuer, &run.AgentSubject,
				&run.Status, &run.RunKey, &run.Command, &code, &note, &run.StartedAt, &finished); err != nil {
				return fmt.Errorf("scan agent run: %w", err)
			}
			if code.Valid {
				value := int(code.Int64)
				run.ExitCode = &value
			}
			if note.Valid {
				run.Summary = &note.String
			}
			if finished.Valid {
				run.FinishedAt = &finished.Time
			}
			run.OrganizationID = organizationID
			runs = append(runs, run)
		}
		return rows.Err()
	})
	if runs == nil {
		runs = []domain.AgentRun{}
	}
	return runs, err
}
