package postgres_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/apperr"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/dbtest"
	workitemapplication "github.com/xiaofeiwu/devmaster/backend/internal/workitem/application"
	workitemdomain "github.com/xiaofeiwu/devmaster/backend/internal/workitem/domain"
)

func TestAgentClaimAndTransitionBoundary(t *testing.T) {
	f := newFixture(t)
	item := f.createTask(t, "agent 修复登录")
	issuer := "http://localhost:8184/realms/orchard"
	agent := workitemapplication.Actor{
		Subject: "agent-sub-1", Type: "AGENT", Issuer: issuer,
		OrganizationID: f.organizationID, Roles: []string{"AGENT_DEV"},
	}
	assigned, err := f.service.Assign(context.Background(), f.actor, workitemapplication.AssignCommand{
		WorkItemID: item.ID, AssigneeID: stringPointer(agent.Subject),
		AssigneeIssuer: stringPointer(issuer), AssigneeType: stringPointer("AGENT"), ExpectedVersion: item.Version,
	})
	if err != nil {
		t.Fatalf("assign agent: %v", err)
	}
	// 人类先把任务放到 TODO；agent 只负责领取后的执行态。
	assigned, err = f.service.Transition(context.Background(), f.actor, workitemapplication.TransitionCommand{
		WorkItemID: assigned.ID, To: workitemdomain.StatusTodo, ExpectedVersion: assigned.Version,
	})
	if err != nil {
		t.Fatalf("human move to TODO: %v", err)
	}

	claimed, claim, err := f.service.Claim(context.Background(), agent, assigned.ID, 120)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claim.LeaseToken == uuid.Nil || claim.ExpiresAt.Before(time.Now()) {
		t.Fatalf("invalid claim: %+v", claim)
	}
	if claimed.AssigneeIssuer == nil || *claimed.AssigneeIssuer != issuer {
		t.Fatalf("assignee issuer not persisted: %+v", claimed.AssigneeIssuer)
	}
	if claimed.AssigneeType == nil || *claimed.AssigneeType != "AGENT" {
		t.Fatalf("assignee type not persisted: %+v", claimed.AssigneeType)
	}
	var actorType, actorIssuer string
	db := dbtest.DB(t)
	if err := db.InOrgTx(context.Background(), f.organizationID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(context.Background(), `
			SELECT actor_type, coalesce(actor_issuer, '')
			  FROM work_item_events
			 WHERE organization_id = $1 AND work_item_id = $2 AND event_type = 'claimed'
			 ORDER BY id DESC LIMIT 1`, f.organizationID, assigned.ID).Scan(&actorType, &actorIssuer)
	}); err != nil {
		t.Fatalf("read claim event: %v", err)
	}
	if actorType != "AGENT" || actorIssuer != issuer {
		t.Fatalf("claim event actor = %s/%s", actorType, actorIssuer)
	}

	run, err := f.service.StartAgentRun(context.Background(), agent, assigned.ID, claim.LeaseToken.String(), "test-run-1", "echo ok")
	if err != nil {
		t.Fatalf("start run: %v", err)
	}
	finishedRun, err := f.service.FinishAgentRun(context.Background(), agent, run.ID, workitemdomain.AgentRunSucceeded, 0, "ok")
	if err != nil || finishedRun.Status != workitemdomain.AgentRunSucceeded {
		t.Fatalf("finish run=%+v err=%v", finishedRun, err)
	}
	runs, err := f.service.ListAgentRuns(context.Background(), agent, assigned.ID)
	if err != nil || len(runs) != 1 || runs[0].ID != run.ID {
		t.Fatalf("list runs=%+v err=%v", runs, err)
	}
	comment, err := f.service.AddAgentComment(context.Background(), agent, assigned.ID, "run note", &run.ID)
	if err != nil || comment.AgentRunID == nil || *comment.AgentRunID != run.ID {
		t.Fatalf("agent comment run id=%+v err=%v", comment.AgentRunID, err)
	}

	renewed, err := f.service.RenewClaim(context.Background(), agent, assigned.ID, claim.LeaseToken, 120)
	if err != nil {
		t.Fatalf("renew: %v", err)
	}
	if renewed.LeaseToken != claim.LeaseToken || !renewed.ExpiresAt.After(claim.ExpiresAt) {
		t.Fatalf("renewed claim=%+v original=%+v", renewed, claim)
	}

	// 同一 agent 重复 claim 返回同一租约；另一个 agent 必须冲突。
	_, again, err := f.service.Claim(context.Background(), agent, assigned.ID, 120)
	if err != nil || again.LeaseToken != claim.LeaseToken {
		t.Fatalf("idempotent claim = %+v, %v", again, err)
	}
	other := agent
	other.Subject = "agent-sub-2"
	reassigned, err := f.service.Assign(context.Background(), f.actor, workitemapplication.AssignCommand{
		WorkItemID: assigned.ID, AssigneeID: stringPointer(other.Subject),
		AssigneeIssuer: stringPointer(issuer), AssigneeType: stringPointer("AGENT"), ExpectedVersion: claimed.Version,
	})
	if err != nil {
		t.Fatalf("reassign to other agent: %v", err)
	}
	_, _, err = f.service.Claim(context.Background(), other, reassigned.ID, 120)
	if kind, ok := apperr.KindOf(err); !ok || kind != apperr.KindConflict {
		t.Fatalf("other agent claim err = %v, want conflict", err)
	}
	// 再指回 agent1，继续验状态边界。
	back, err := f.service.Assign(context.Background(), f.actor, workitemapplication.AssignCommand{
		WorkItemID: reassigned.ID, AssigneeID: stringPointer(agent.Subject),
		AssigneeIssuer: stringPointer(issuer), AssigneeType: stringPointer("AGENT"), ExpectedVersion: reassigned.Version,
	})
	if err != nil {
		t.Fatalf("reassign back: %v", err)
	}

	// agent 只能到 IN_PROGRESS / IN_REVIEW。
	current := back
	for _, target := range []workitemdomain.Status{workitemdomain.StatusInProgress, workitemdomain.StatusInReview} {
		current, err = f.service.Transition(context.Background(), agent, workitemapplication.TransitionCommand{
			WorkItemID: current.ID, To: target, ExpectedVersion: current.Version,
		})
		if err != nil {
			t.Fatalf("agent transition to %s: %v", target, err)
		}
	}
	_, err = f.service.Transition(context.Background(), agent, workitemapplication.TransitionCommand{
		WorkItemID: current.ID, To: workitemdomain.StatusDone, ExpectedVersion: current.Version,
	})
	if err == nil {
		t.Fatal("agent must not transition to DONE")
	}
	if kind, ok := apperr.KindOf(err); !ok || kind != apperr.KindFailedPrecondition {
		t.Fatalf("agent DONE err = %v, want failed_precondition", err)
	}

	if err := f.service.ReleaseClaim(context.Background(), agent, current.ID, claim.LeaseToken); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, _, err := f.service.Claim(context.Background(), agent, current.ID, 120); err != nil {
		t.Fatalf("claim after release: %v", err)
	}
}

func TestAgentClaimExpiryTakeover(t *testing.T) {
	f := newFixture(t)
	item := f.createTask(t, "agent 租约过期")
	issuer := "http://localhost:8184/realms/orchard"
	agent := workitemapplication.Actor{
		Subject: "agent-expiry", Type: "AGENT", Issuer: issuer,
		OrganizationID: f.organizationID, Roles: []string{"AGENT_DEV"},
	}
	assigned, err := f.service.Assign(context.Background(), f.actor, workitemapplication.AssignCommand{
		WorkItemID: item.ID, AssigneeID: stringPointer(agent.Subject),
		AssigneeIssuer: stringPointer(issuer), AssigneeType: stringPointer("AGENT"), ExpectedVersion: item.Version,
	})
	if err != nil {
		t.Fatalf("assign: %v", err)
	}
	assigned, err = f.service.Transition(context.Background(), f.actor, workitemapplication.TransitionCommand{
		WorkItemID: assigned.ID, To: workitemdomain.StatusTodo, ExpectedVersion: assigned.Version,
	})
	if err != nil {
		t.Fatalf("todo: %v", err)
	}
	_, first, err := f.service.Claim(context.Background(), agent, assigned.ID, 120)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	db := dbtest.DB(t)
	if err := db.InOrgTx(context.Background(), f.organizationID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(),
			`UPDATE work_item_claims SET created_at = now() - interval '2 minutes', expires_at = now() - interval '1 second'
			  WHERE organization_id = $1 AND work_item_id = $2`, f.organizationID, assigned.ID)
		return err
	}); err != nil {
		t.Fatalf("expire claim: %v", err)
	}
	_, second, err := f.service.Claim(context.Background(), agent, assigned.ID, 120)
	if err != nil {
		t.Fatalf("take over expired claim: %v", err)
	}
	if second.LeaseToken == first.LeaseToken {
		t.Fatal("expired claim must issue a new lease token")
	}
}
