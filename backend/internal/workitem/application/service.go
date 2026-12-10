// Package application 是工作项的用例层：创建、迁移、评论、链接、搜索。
//
// 状态机的合法性在 domain；这里负责"取当前态 → 应用变更 → 同事务写事件与 outbox"。
package application

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/apperr"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/outbox"
	"github.com/xiaofeiwu/devmaster/backend/internal/workitem/domain"
)

type Actor struct {
	Subject        string
	Type           string
	Issuer         string
	OrganizationID uuid.UUID
	Roles          []string
}

// EventRecord 是 work_item_events 的一行。
type EventRecord struct {
	WorkItemID  uuid.UUID
	EventType   string
	FromStatus  *domain.Status
	ToStatus    *domain.Status
	ActorID     string
	ActorType   string
	ActorIssuer string
	Payload     map[string]any
	OccurredAt  time.Time
}

type Repository interface {
	// ReserveIdentity 分配编号与 rank（product_counters 行锁）。
	ReserveIdentity(ctx context.Context, organizationID, productID uuid.UUID) (key, rank string, err error)
	Create(ctx context.Context, item domain.WorkItem, event EventRecord, outboxEvents []outbox.Event) (domain.WorkItem, error)
	GetByID(ctx context.Context, organizationID, id uuid.UUID) (domain.WorkItem, error)
	GetByKey(ctx context.Context, organizationID uuid.UUID, key string) (domain.WorkItem, error)
	List(ctx context.Context, organizationID uuid.UUID, filter ListFilter) ([]domain.WorkItem, int, error)
	Update(ctx context.Context, item domain.WorkItem, expectedVersion int, events []EventRecord, outboxEvents []outbox.Event) (domain.WorkItem, error)
	Move(ctx context.Context, item domain.WorkItem, expectedVersion int, prevID, nextID *uuid.UUID, event EventRecord, outboxEvents []outbox.Event) (domain.WorkItem, error)
	AddComment(ctx context.Context, comment domain.Comment, event EventRecord) (domain.Comment, error)
	ListComments(ctx context.Context, organizationID, workItemID uuid.UUID) ([]domain.Comment, error)
	AddLink(ctx context.Context, link domain.Link, event EventRecord) (domain.Link, error)
	RemoveLink(ctx context.Context, organizationID, fromID, toID uuid.UUID, linkType domain.LinkType, event EventRecord) error
	ListLinks(ctx context.Context, organizationID, workItemID uuid.UUID) ([]domain.Link, error)
	ListEvents(ctx context.Context, organizationID, workItemID uuid.UUID) ([]EventRecord, error)
	Claim(ctx context.Context, organizationID, workItemID uuid.UUID, agentIssuer, agentSubject string, leaseSeconds int) (domain.Claim, error)
	StartAgentRun(ctx context.Context, organizationID, workItemID uuid.UUID, agentIssuer, agentSubject, leaseToken, runKey, command string) (domain.AgentRun, error)
	FinishAgentRun(ctx context.Context, organizationID, runID uuid.UUID, agentIssuer, agentSubject string, status domain.AgentRunStatus, exitCode int, summary string) (domain.AgentRun, error)
	ListAgentRuns(ctx context.Context, organizationID, workItemID uuid.UUID) ([]domain.AgentRun, error)
	RenewClaim(ctx context.Context, organizationID, workItemID uuid.UUID, agentIssuer, agentSubject string, token uuid.UUID, leaseSeconds int) (domain.Claim, error)
	ReleaseClaim(ctx context.Context, organizationID, workItemID uuid.UUID, agentIssuer, agentSubject string, token uuid.UUID) error
}

type ListFilter struct {
	ProductID      *uuid.UUID
	Type           domain.Type
	Statuses       []domain.Status
	AssigneeID     *string
	AssigneeIssuer *string
	SprintID       *uuid.UUID
	Query          string
	Limit          int
	Offset         int
}

type CreateCommand struct {
	ProductID          uuid.UUID
	Type               domain.Type
	Title              string
	DescriptionMD      string
	AcceptanceCriteria *string
	Priority           domain.Priority
	Severity           *domain.Severity
	Environment        *string
	AssigneeID         *string
	ParentID           *uuid.UUID
	SprintID           *uuid.UUID
	StoryPoints        *int16
	EstimateMinutes    *int32
	Platform           *string
	BuildNumber        *string
	ReproSteps         *string
	ExpectedBehavior   *string
	ActualBehavior     *string
	VersionID          *uuid.UUID
	AffectsVersionID   *uuid.UUID
	ProjectCode        *string
	WBSCode            *string
	ExternalRef        *string
}

type UpdateCommand struct {
	WorkItemID      uuid.UUID
	ExpectedVersion int
	Fields          domain.UpdateFields
}

type TransitionCommand struct {
	WorkItemID      uuid.UUID
	To              domain.Status
	Resolution      *domain.Resolution
	Comment         string
	ExpectedVersion int
}

type MoveCommand struct {
	WorkItemID      uuid.UUID
	To              domain.Status
	PrevID          *uuid.UUID
	NextID          *uuid.UUID
	ExpectedVersion int
	Comment         string
}

type AssignCommand struct {
	WorkItemID      uuid.UUID
	AssigneeID      *string
	AssigneeIssuer  *string
	AssigneeType    *string
	ExpectedVersion int
}

type Service struct {
	repo         Repository
	producer     string
	versionGuard func(ctx context.Context, organizationID, versionID uuid.UUID) error
}

func NewService(repo Repository) *Service {
	return &Service{repo: repo, producer: "devmaster-server"}
}

// SetVersionGuard 注入"版本范围是否可改"的校验（由版本模块实现）。
// 用函数注入而不是直接 import，避免 workitem 依赖 version 造成环。
func (s *Service) SetVersionGuard(guard func(ctx context.Context, organizationID, versionID uuid.UUID) error) {
	s.versionGuard = guard
}

func (s *Service) ensureVersionMutable(ctx context.Context, organizationID uuid.UUID, versionID *uuid.UUID) error {
	if versionID == nil || s.versionGuard == nil {
		return nil
	}
	return s.versionGuard(ctx, organizationID, *versionID)
}

func (s *Service) Create(ctx context.Context, actor Actor, cmd CreateCommand) (domain.WorkItem, error) {
	if cmd.ProductID == uuid.Nil {
		return domain.WorkItem{}, apperr.Invalid("product_id", "must be a valid UUID")
	}
	if err := s.ensureVersionMutable(ctx, actor.OrganizationID, cmd.VersionID); err != nil {
		return domain.WorkItem{}, err
	}
	key, rank, err := s.repo.ReserveIdentity(ctx, actor.OrganizationID, cmd.ProductID)
	if err != nil {
		return domain.WorkItem{}, err
	}
	item, err := domain.NewWorkItem(domain.NewWorkItemInput{
		OrganizationID:     actor.OrganizationID,
		Key:                key,
		ProductID:          cmd.ProductID,
		Type:               cmd.Type,
		Title:              cmd.Title,
		DescriptionMD:      cmd.DescriptionMD,
		AcceptanceCriteria: cmd.AcceptanceCriteria,
		Priority:           cmd.Priority,
		Severity:           cmd.Severity,
		Environment:        cmd.Environment,
		ReporterID:         actor.Subject,
		AssigneeID:         cmd.AssigneeID,
		ParentID:           cmd.ParentID,
		SprintID:           cmd.SprintID,
		StoryPoints:        cmd.StoryPoints,
		EstimateMinutes:    cmd.EstimateMinutes,
		Platform:           cmd.Platform,
		BuildNumber:        cmd.BuildNumber,
		ReproSteps:         cmd.ReproSteps,
		ExpectedBehavior:   cmd.ExpectedBehavior,
		ActualBehavior:     cmd.ActualBehavior,
		VersionID:          cmd.VersionID,
		AffectsVersionID:   cmd.AffectsVersionID,
		Rank:               rank,
		ProjectCode:        cmd.ProjectCode,
		WBSCode:            cmd.WBSCode,
		ExternalRef:        cmd.ExternalRef,
	})
	if err != nil {
		return domain.WorkItem{}, err
	}

	event := EventRecord{
		WorkItemID:  item.ID,
		EventType:   "created",
		ToStatus:    &item.Status,
		ActorID:     actor.Subject,
		ActorType:   actor.Type,
		ActorIssuer: actor.Issuer,
		Payload:     map[string]any{"key": item.Key, "type": string(item.Type)},
		OccurredAt:  item.CreatedAt,
	}
	outboxEvent, err := outbox.NewEvent(outbox.NewEventParams{
		OrganizationID:   actor.OrganizationID,
		Producer:         s.producer,
		AggregateType:    "work_item",
		AggregateID:      item.ID,
		AggregateVersion: 1,
		EventType:        "dev.v1.workitem.created",
		Payload: map[string]any{
			"work_item_id": item.ID.String(),
			"key":          item.Key,
			"product_id":   item.ProductID.String(),
			"type":         string(item.Type),
			"reporter_id":  item.ReporterID,
		},
	})
	if err != nil {
		return domain.WorkItem{}, err
	}
	return s.repo.Create(ctx, item, event, []outbox.Event{outboxEvent})
}

func (s *Service) Get(ctx context.Context, actor Actor, id uuid.UUID) (domain.WorkItem, error) {
	return s.repo.GetByID(ctx, actor.OrganizationID, id)
}

func (s *Service) GetByKey(ctx context.Context, actor Actor, key string) (domain.WorkItem, error) {
	return s.repo.GetByKey(ctx, actor.OrganizationID, key)
}

func (s *Service) List(ctx context.Context, actor Actor, filter ListFilter) ([]domain.WorkItem, int, error) {
	return s.repo.List(ctx, actor.OrganizationID, filter)
}

func (s *Service) Update(ctx context.Context, actor Actor, cmd UpdateCommand) (domain.WorkItem, error) {
	item, err := s.repo.GetByID(ctx, actor.OrganizationID, cmd.WorkItemID)
	if err != nil {
		return domain.WorkItem{}, err
	}
	if cmd.Fields.VersionID != nil && (item.VersionID == nil || *cmd.Fields.VersionID != *item.VersionID) {
		if err := s.ensureVersionMutable(ctx, actor.OrganizationID, cmd.Fields.VersionID); err != nil {
			return domain.WorkItem{}, err
		}
	}
	changed, err := item.ApplyUpdate(cmd.Fields)
	if err != nil {
		return domain.WorkItem{}, err
	}
	if len(changed) == 0 {
		return item, nil
	}
	event := EventRecord{
		WorkItemID:  item.ID,
		EventType:   "updated",
		ActorID:     actor.Subject,
		ActorType:   actor.Type,
		ActorIssuer: actor.Issuer,
		Payload:     map[string]any{"fields": changed},
		OccurredAt:  item.UpdatedAt,
	}
	return s.repo.Update(ctx, item, cmd.ExpectedVersion, []EventRecord{event}, nil)
}

func (s *Service) Transition(ctx context.Context, actor Actor, cmd TransitionCommand) (domain.WorkItem, error) {
	item, err := s.repo.GetByID(ctx, actor.OrganizationID, cmd.WorkItemID)
	if err != nil {
		return domain.WorkItem{}, err
	}
	from, err := item.Transition(cmd.To, domain.TransitionContext{
		Actor:      actor.Subject,
		ActorType:  actor.Type,
		Roles:      actor.Roles,
		ReporterID: item.ReporterID,
		AssigneeID: item.AssigneeID,
		Resolution: cmd.Resolution,
		Comment:    cmd.Comment,
	})
	if err != nil {
		return domain.WorkItem{}, err
	}
	event := EventRecord{
		WorkItemID:  item.ID,
		EventType:   "transitioned",
		FromStatus:  &from,
		ToStatus:    &item.Status,
		ActorID:     actor.Subject,
		ActorType:   actor.Type,
		ActorIssuer: actor.Issuer,
		Payload: map[string]any{
			"resolution": derefResolution(item.Resolution),
			"comment":    strings.TrimSpace(cmd.Comment),
		},
		OccurredAt: item.UpdatedAt,
	}
	outboxEvent, err := outbox.NewEvent(outbox.NewEventParams{
		OrganizationID:   actor.OrganizationID,
		Producer:         s.producer,
		AggregateType:    "work_item",
		AggregateID:      item.ID,
		AggregateVersion: int64(item.Version),
		EventType:        "dev.v1.workitem.transitioned",
		Payload: map[string]any{
			"work_item_id": item.ID.String(),
			"key":          item.Key,
			"from":         string(from),
			"to":           string(item.Status),
			"resolution":   derefResolution(item.Resolution),
			"actor_id":     actor.Subject,
		},
	})
	if err != nil {
		return domain.WorkItem{}, err
	}
	return s.repo.Update(ctx, item, cmd.ExpectedVersion, []EventRecord{event}, []outbox.Event{outboxEvent})
}

// Move 是看板拖拽的唯一入口：状态迁移走同一套守卫，rank 由仓储在行锁内计算。
func (s *Service) Move(ctx context.Context, actor Actor, cmd MoveCommand) (domain.WorkItem, error) {
	item, err := s.repo.GetByID(ctx, actor.OrganizationID, cmd.WorkItemID)
	if err != nil {
		return domain.WorkItem{}, err
	}
	from := item.Status
	var outboxEvents []outbox.Event
	if cmd.To != "" && cmd.To != item.Status {
		from, err = item.Transition(cmd.To, domain.TransitionContext{
			Actor:      actor.Subject,
			ActorType:  actor.Type,
			Roles:      actor.Roles,
			ReporterID: item.ReporterID,
			AssigneeID: item.AssigneeID,
			Comment:    cmd.Comment,
		})
		if err != nil {
			return domain.WorkItem{}, err
		}
		outboxEvent, err := outbox.NewEvent(outbox.NewEventParams{
			OrganizationID:   actor.OrganizationID,
			Producer:         s.producer,
			AggregateType:    "work_item",
			AggregateID:      item.ID,
			AggregateVersion: int64(item.Version),
			EventType:        "dev.v1.workitem.transitioned",
			Payload: map[string]any{
				"work_item_id": item.ID.String(),
				"key":          item.Key,
				"from":         string(from),
				"to":           string(item.Status),
				"actor_id":     actor.Subject,
				"via":          "board",
			},
		})
		if err != nil {
			return domain.WorkItem{}, err
		}
		outboxEvents = append(outboxEvents, outboxEvent)
	} else {
		item.MarkMoved()
	}
	event := EventRecord{
		WorkItemID:  item.ID,
		EventType:   "moved",
		FromStatus:  &from,
		ToStatus:    &item.Status,
		ActorID:     actor.Subject,
		ActorType:   actor.Type,
		ActorIssuer: actor.Issuer,
		Payload: map[string]any{
			"prev_id": derefUUID(cmd.PrevID),
			"next_id": derefUUID(cmd.NextID),
		},
		OccurredAt: item.UpdatedAt,
	}
	return s.repo.Move(ctx, item, cmd.ExpectedVersion, cmd.PrevID, cmd.NextID, event, outboxEvents)
}

func (s *Service) Assign(ctx context.Context, actor Actor, cmd AssignCommand) (domain.WorkItem, error) {
	item, err := s.repo.GetByID(ctx, actor.OrganizationID, cmd.WorkItemID)
	if err != nil {
		return domain.WorkItem{}, err
	}
	previous := item.AssigneeID
	previousIssuer := item.AssigneeIssuer
	previousType := item.AssigneeType
	if err := item.Assign(cmd.AssigneeID, cmd.AssigneeIssuer, cmd.AssigneeType); err != nil {
		return domain.WorkItem{}, err
	}
	event := EventRecord{
		WorkItemID:  item.ID,
		EventType:   "assigned",
		ActorID:     actor.Subject,
		ActorType:   actor.Type,
		ActorIssuer: actor.Issuer,
		Payload: map[string]any{
			"assignee_id":              derefString(item.AssigneeID),
			"assignee_issuer":          derefString(item.AssigneeIssuer),
			"assignee_type":            derefString(item.AssigneeType),
			"previous_assignee_id":     derefString(previous),
			"previous_assignee_issuer": derefString(previousIssuer),
			"previous_assignee_type":   derefString(previousType),
		},
		OccurredAt: item.UpdatedAt,
	}
	outboxEvent, err := outbox.NewEvent(outbox.NewEventParams{
		OrganizationID:   actor.OrganizationID,
		Producer:         s.producer,
		AggregateType:    "work_item",
		AggregateID:      item.ID,
		AggregateVersion: int64(item.Version),
		EventType:        "dev.v1.workitem.assigned",
		Payload: map[string]any{
			"work_item_id":             item.ID.String(),
			"key":                      item.Key,
			"assignee_id":              derefString(item.AssigneeID),
			"assignee_issuer":          derefString(item.AssigneeIssuer),
			"assignee_type":            derefString(item.AssigneeType),
			"previous_assignee_id":     derefString(previous),
			"previous_assignee_issuer": derefString(previousIssuer),
			"previous_assignee_type":   derefString(previousType),
		},
	})
	if err != nil {
		return domain.WorkItem{}, err
	}
	return s.repo.Update(ctx, item, cmd.ExpectedVersion, []EventRecord{event}, []outbox.Event{outboxEvent})
}

func (s *Service) AddComment(ctx context.Context, actor Actor, workItemID uuid.UUID, body string) (domain.Comment, error) {
	return s.AddAgentComment(ctx, actor, workItemID, body, nil)
}

func (s *Service) AddAgentComment(ctx context.Context, actor Actor, workItemID uuid.UUID, body string, runID *uuid.UUID) (domain.Comment, error) {
	comment, err := domain.NewComment(domain.NewCommentInput{
		OrganizationID: actor.OrganizationID,
		WorkItemID:     workItemID,
		AuthorID:       actor.Subject,
		AuthorType:     actor.Type,
		AuthorIssuer:   actor.Issuer,
		AgentRunID:     runID,
		BodyMD:         body,
	})
	if err != nil {
		return domain.Comment{}, err
	}
	event := EventRecord{
		WorkItemID:  workItemID,
		EventType:   "comment.added",
		ActorID:     actor.Subject,
		ActorType:   actor.Type,
		ActorIssuer: actor.Issuer,
		Payload:     map[string]any{"comment_id": comment.ID.String()},
		OccurredAt:  comment.CreatedAt,
	}
	return s.repo.AddComment(ctx, comment, event)
}

func (s *Service) ListComments(ctx context.Context, actor Actor, workItemID uuid.UUID) ([]domain.Comment, error) {
	return s.repo.ListComments(ctx, actor.OrganizationID, workItemID)
}

func (s *Service) AddLink(ctx context.Context, actor Actor, fromID, toID uuid.UUID, linkType domain.LinkType) (domain.Link, error) {
	link, err := domain.NewLink(domain.NewLinkInput{
		OrganizationID: actor.OrganizationID,
		FromID:         fromID,
		ToID:           toID,
		Type:           linkType,
		CreatedBy:      actor.Subject,
	})
	if err != nil {
		return domain.Link{}, err
	}
	event := EventRecord{
		WorkItemID:  fromID,
		EventType:   "linked",
		ActorID:     actor.Subject,
		ActorType:   actor.Type,
		ActorIssuer: actor.Issuer,
		Payload:     map[string]any{"to_id": toID.String(), "link_type": string(linkType)},
		OccurredAt:  link.CreatedAt,
	}
	return s.repo.AddLink(ctx, link, event)
}

func (s *Service) RemoveLink(ctx context.Context, actor Actor, fromID, toID uuid.UUID, linkType domain.LinkType) error {
	if fromID == toID {
		return apperr.Invalid("to_id", "cannot link a work item to itself")
	}
	event := EventRecord{
		WorkItemID:  fromID,
		EventType:   "unlinked",
		ActorID:     actor.Subject,
		ActorType:   actor.Type,
		ActorIssuer: actor.Issuer,
		Payload:     map[string]any{"to_id": toID.String(), "link_type": string(linkType)},
		OccurredAt:  time.Now().UTC(),
	}
	return s.repo.RemoveLink(ctx, actor.OrganizationID, fromID, toID, linkType, event)
}

func (s *Service) ListLinks(ctx context.Context, actor Actor, workItemID uuid.UUID) ([]domain.Link, error) {
	return s.repo.ListLinks(ctx, actor.OrganizationID, workItemID)
}

func (s *Service) ListEvents(ctx context.Context, actor Actor, workItemID uuid.UUID) ([]EventRecord, error) {
	return s.repo.ListEvents(ctx, actor.OrganizationID, workItemID)
}

func derefUUID(value *uuid.UUID) string {
	if value == nil {
		return ""
	}
	return value.String()
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func derefResolution(value *domain.Resolution) string {
	if value == nil {
		return ""
	}
	return string(*value)
}

// Claim 给 agent 建/续一个任务租约。调用前必须已校验 assignee。
func (s *Service) Claim(ctx context.Context, actor Actor, workItemID uuid.UUID, leaseSeconds int) (domain.WorkItem, domain.Claim, error) {
	if actor.Type != "AGENT" || actor.Issuer == "" {
		return domain.WorkItem{}, domain.Claim{}, apperr.FailedPrecondition("actor", "only an agent can claim a work item")
	}
	if leaseSeconds < 60 || leaseSeconds > 3600 {
		return domain.WorkItem{}, domain.Claim{}, apperr.Invalid("lease_seconds", "must be between 60 and 3600")
	}
	item, err := s.repo.GetByID(ctx, actor.OrganizationID, workItemID)
	if err != nil {
		return domain.WorkItem{}, domain.Claim{}, err
	}
	if item.AssigneeID == nil || *item.AssigneeID != actor.Subject ||
		item.AssigneeIssuer == nil || *item.AssigneeIssuer != actor.Issuer {
		return domain.WorkItem{}, domain.Claim{}, apperr.FailedPrecondition("assignee_id", "work item is not assigned to this agent")
	}
	if item.Status.Terminal() {
		return domain.WorkItem{}, domain.Claim{}, apperr.FailedPrecondition("status", "cannot claim a terminal work item")
	}
	claim, err := s.repo.Claim(ctx, actor.OrganizationID, workItemID, actor.Issuer, actor.Subject, leaseSeconds)
	if err != nil {
		return domain.WorkItem{}, domain.Claim{}, err
	}
	return item, claim, nil
}

func (s *Service) RenewClaim(ctx context.Context, actor Actor, workItemID uuid.UUID, token uuid.UUID, leaseSeconds int) (domain.Claim, error) {
	if actor.Type != "AGENT" || actor.Issuer == "" {
		return domain.Claim{}, apperr.FailedPrecondition("actor", "only an agent can renew a claim")
	}
	if token == uuid.Nil || leaseSeconds < 60 || leaseSeconds > 3600 {
		return domain.Claim{}, apperr.Invalid("lease", "lease_token and 60..3600 lease_seconds are required")
	}
	return s.repo.RenewClaim(ctx, actor.OrganizationID, workItemID, actor.Issuer, actor.Subject, token, leaseSeconds)
}

func (s *Service) ReleaseClaim(ctx context.Context, actor Actor, workItemID uuid.UUID, token uuid.UUID) error {
	if actor.Type != "AGENT" || actor.Issuer == "" {
		return apperr.FailedPrecondition("actor", "only an agent can release a claim")
	}
	if token == uuid.Nil {
		return apperr.Invalid("lease_token", "is required")
	}
	return s.repo.ReleaseClaim(ctx, actor.OrganizationID, workItemID, actor.Issuer, actor.Subject, token)
}

// StartAgentRun 在有效 claim 下开一次运行台账。
func (s *Service) StartAgentRun(ctx context.Context, actor Actor, workItemID uuid.UUID, leaseToken, runKey, command string) (domain.AgentRun, error) {
	if actor.Type != "AGENT" || actor.Issuer == "" {
		return domain.AgentRun{}, apperr.FailedPrecondition("actor", "only an agent can start a run")
	}
	if uuid.Validate(leaseToken) != nil || strings.TrimSpace(runKey) == "" || strings.TrimSpace(command) == "" {
		return domain.AgentRun{}, apperr.Invalid("run", "lease_token, run_key and command are required")
	}
	run, err := s.repo.StartAgentRun(ctx, actor.OrganizationID, workItemID, actor.Issuer, actor.Subject, leaseToken, runKey, command)
	if err != nil {
		return domain.AgentRun{}, err
	}
	if run.Status != domain.AgentRunRunning {
		return domain.AgentRun{}, apperr.FailedPrecondition("run", "run is already finished; use a new run key")
	}
	return run, nil
}

func (s *Service) FinishAgentRun(ctx context.Context, actor Actor, runID uuid.UUID, status domain.AgentRunStatus, exitCode int, summary string) (domain.AgentRun, error) {
	if actor.Type != "AGENT" || actor.Issuer == "" {
		return domain.AgentRun{}, apperr.FailedPrecondition("actor", "only an agent can finish a run")
	}
	if status != domain.AgentRunSucceeded && status != domain.AgentRunFailed && status != domain.AgentRunAbandoned {
		return domain.AgentRun{}, apperr.Invalid("status", "must be SUCCEEDED, FAILED or ABANDONED")
	}
	return s.repo.FinishAgentRun(ctx, actor.OrganizationID, runID, actor.Issuer, actor.Subject, status, exitCode, summary)
}

func (s *Service) ListAgentRuns(ctx context.Context, actor Actor, workItemID uuid.UUID) ([]domain.AgentRun, error) {
	return s.repo.ListAgentRuns(ctx, actor.OrganizationID, workItemID)
}
