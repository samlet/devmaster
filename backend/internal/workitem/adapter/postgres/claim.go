package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/apperr"
	"github.com/xiaofeiwu/devmaster/backend/internal/workitem/application"
	"github.com/xiaofeiwu/devmaster/backend/internal/workitem/domain"
)

// Claim 建/续一个 agent 任务租约。同一工作项只能有一个未过期 claim；
// 过期后可以被另一个 agent 抢占，lease_token 会重新生成。
func (r *Repository) Claim(ctx context.Context, organizationID, workItemID uuid.UUID,
	agentIssuer, agentSubject string, leaseSeconds int) (domain.Claim, error) {
	var claim domain.Claim
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		var (
			existingIssuer  string
			existingSubject string
			existingToken   uuid.UUID
			existingExpiry  sql.NullTime
			createdAt       sql.NullTime
		)
		err := tx.QueryRowContext(ctx, `
			SELECT agent_issuer, agent_subject, lease_token, expires_at, created_at
			  FROM work_item_claims
			 WHERE organization_id = $1 AND work_item_id = $2
			 FOR UPDATE`, organizationID, workItemID).
			Scan(&existingIssuer, &existingSubject, &existingToken, &existingExpiry, &createdAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if err := tx.QueryRowContext(ctx, `
				INSERT INTO work_item_claims
					(organization_id, work_item_id, agent_issuer, agent_subject, expires_at)
				VALUES ($1, $2, $3, $4, now() + make_interval(secs => $5))
				RETURNING lease_token, expires_at, created_at`,
				organizationID, workItemID, agentIssuer, agentSubject, leaseSeconds).
				Scan(&claim.LeaseToken, &claim.ExpiresAt, &claim.CreatedAt); err != nil {
				return fmt.Errorf("insert claim: %w", err)
			}
			if err := insertEvent(ctx, tx, organizationID, application.EventRecord{
				WorkItemID: workItemID, EventType: "claimed", ActorID: agentSubject,
				ActorType: "AGENT", ActorIssuer: agentIssuer,
				Payload:    map[string]any{"lease_token": claim.LeaseToken.String(), "expires_at": claim.ExpiresAt},
				OccurredAt: time.Now().UTC(),
			}); err != nil {
				return err
			}
		case err != nil:
			return fmt.Errorf("load claim: %w", err)
		case existingExpiry.Valid && existingExpiry.Time.After(time.Now().UTC()):
			if existingIssuer != agentIssuer || existingSubject != agentSubject {
				return apperr.Conflict("claim", "work item is already claimed by another agent")
			}
			claim.LeaseToken = existingToken
			claim.ExpiresAt = existingExpiry.Time
			claim.CreatedAt = createdAt.Time
		default:
			if err := tx.QueryRowContext(ctx, `
				UPDATE work_item_claims
				   SET agent_issuer = $3, agent_subject = $4,
				       lease_token = gen_random_uuid(),
				       expires_at = now() + make_interval(secs => $5),
				       created_at = now()
				 WHERE organization_id = $1 AND work_item_id = $2
				 RETURNING lease_token, expires_at, created_at`,
				organizationID, workItemID, agentIssuer, agentSubject, leaseSeconds).
				Scan(&claim.LeaseToken, &claim.ExpiresAt, &claim.CreatedAt); err != nil {
				return fmt.Errorf("take over claim: %w", err)
			}
			if err := insertEvent(ctx, tx, organizationID, application.EventRecord{
				WorkItemID: workItemID, EventType: "claimed", ActorID: agentSubject,
				ActorType: "AGENT", ActorIssuer: agentIssuer,
				Payload:    map[string]any{"lease_token": claim.LeaseToken.String(), "expires_at": claim.ExpiresAt},
				OccurredAt: time.Now().UTC(),
			}); err != nil {
				return err
			}
		}
		claim.OrganizationID = organizationID
		claim.WorkItemID = workItemID
		claim.AgentIssuer = agentIssuer
		claim.AgentSubject = agentSubject
		return nil
	})
	return claim, err
}

func (r *Repository) RenewClaim(ctx context.Context, organizationID, workItemID uuid.UUID,
	agentIssuer, agentSubject string, token uuid.UUID, leaseSeconds int) (domain.Claim, error) {
	var claim domain.Claim
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `
			UPDATE work_item_claims
			   SET expires_at = now() + make_interval(secs => $6)
			 WHERE organization_id = $1 AND work_item_id = $2
			   AND agent_issuer = $3 AND agent_subject = $4
			   AND lease_token = $5 AND expires_at > now()
			 RETURNING lease_token, expires_at, created_at`,
			organizationID, workItemID, agentIssuer, agentSubject, token, leaseSeconds).
			Scan(&claim.LeaseToken, &claim.ExpiresAt, &claim.CreatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return apperr.NotFound("claim not found or expired")
		}
		if err != nil {
			return fmt.Errorf("renew claim: %w", err)
		}
		claim.OrganizationID = organizationID
		claim.WorkItemID = workItemID
		claim.AgentIssuer = agentIssuer
		claim.AgentSubject = agentSubject
		return nil
	})
	return claim, err
}

func (r *Repository) ReleaseClaim(ctx context.Context, organizationID, workItemID uuid.UUID,
	agentIssuer, agentSubject string, token uuid.UUID) error {
	return r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `
			DELETE FROM work_item_claims
			 WHERE organization_id = $1 AND work_item_id = $2
			   AND agent_issuer = $3 AND agent_subject = $4 AND lease_token = $5`,
			organizationID, workItemID, agentIssuer, agentSubject, token)
		if err != nil {
			return fmt.Errorf("release claim: %w", err)
		}
		if affected, _ := result.RowsAffected(); affected == 0 {
			return nil
		}
		return insertEvent(ctx, tx, organizationID, application.EventRecord{
			WorkItemID: workItemID, EventType: "claim.released", ActorID: agentSubject,
			ActorType: "AGENT", ActorIssuer: agentIssuer,
			Payload:    map[string]any{"lease_token": token.String()},
			OccurredAt: time.Now().UTC(),
		})
	})
}
