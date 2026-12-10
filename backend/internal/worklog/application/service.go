// Package application 是工时的用例层。
package application

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/apperr"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/outbox"
	"github.com/xiaofeiwu/devmaster/backend/internal/suite"
	"github.com/xiaofeiwu/devmaster/backend/internal/worklog/domain"
)

type Actor struct {
	Subject        string
	Type           string
	Issuer         string
	OrganizationID uuid.UUID
}

type WorkItemRef struct {
	ID          uuid.UUID
	Key         string
	ProductCode string
	ProjectCode *string
	WBSCode     *string
}

type ListFilter struct {
	WorkItemID *uuid.UUID
	AuthorID   *string
	From       *time.Time
	To         *time.Time
	Limit      int
	Offset     int
}

type Repository interface {
	ResolveWorkItem(ctx context.Context, organizationID uuid.UUID, workItemID *uuid.UUID, key string) (WorkItemRef, error)
	Insert(ctx context.Context, log domain.WorkLog, outboxEvents []outbox.Event) (domain.WorkLog, error)
	Get(ctx context.Context, organizationID, id uuid.UUID) (domain.WorkLog, error)
	List(ctx context.Context, organizationID uuid.UUID, filter ListFilter) ([]domain.WorkLog, int, error)
	FindReversal(ctx context.Context, organizationID, originalID uuid.UUID) (domain.WorkLog, bool, error)
	Sum(ctx context.Context, organizationID uuid.UUID, filter ListFilter) (int, error)
}

type LogCommand struct {
	AgentRunID  *uuid.UUID
	WorkItemID  *uuid.UUID
	WorkItemKey string
	Minutes     int
	WorkDate    time.Time
	Note        *string
	ProjectCode *string
	WBSCode     *string
	GradeCode   *string
	Source      domain.Source
}

// CompanyRefResolver 按组织解析 PPM labor_company_org 映射。
// 返回错误时工时写入失败（不能把无映射的 labor 事件发出去）。
type CompanyRefResolver func(ctx context.Context, organizationID uuid.UUID) (string, error)

type Service struct {
	repo               Repository
	producer           string
	companyRefResolver CompanyRefResolver
	// suiteCompanyRef 是 C-C 劳务双发的组织 code（PPM labor_company_org
	// 显式登记的映射键）。空 = 不双发（dev.v1 单发，兼容未接套件的部署）。
	suiteCompanyRef string
}

func NewService(repo Repository) *Service {
	return &Service{repo: repo, producer: "devmaster-server", suiteCompanyRef: "C001"}
}

// WithSuiteCompanyRef 配置套件劳务双发的 company_ref；空串关闭双发。
func (s *Service) WithSuiteCompanyRef(ref string) *Service {
	s.suiteCompanyRef = strings.TrimSpace(ref)
	return s
}

// WithCompanyRefResolver 接入逐组织 PPM 映射；未接入时沿用 suiteCompanyRef。
func (s *Service) WithCompanyRefResolver(resolver CompanyRefResolver) *Service {
	s.companyRefResolver = resolver
	return s
}

func (s *Service) companyRef(ctx context.Context, organizationID uuid.UUID) (string, error) {
	if s.companyRefResolver == nil {
		return s.suiteCompanyRef, nil
	}
	ref, err := s.companyRefResolver(ctx, organizationID)
	if err != nil {
		return "", apperr.FailedPrecondition("company_ref",
			fmt.Sprintf("tenant PPM company_ref is not usable: %v", err))
	}
	if strings.TrimSpace(ref) == "" {
		return "", apperr.FailedPrecondition("company_ref", "tenant PPM company_ref is empty")
	}
	return ref, nil
}

func (s *Service) Log(ctx context.Context, actor Actor, cmd LogCommand) (domain.WorkLog, error) {
	ref, err := s.repo.ResolveWorkItem(ctx, actor.OrganizationID, cmd.WorkItemID, cmd.WorkItemKey)
	if err != nil {
		return domain.WorkLog{}, err
	}
	projectCode := cmd.ProjectCode
	if projectCode == nil {
		projectCode = ref.ProjectCode
	}
	wbsCode := cmd.WBSCode
	if wbsCode == nil {
		wbsCode = ref.WBSCode
	}
	log, err := domain.NewWorkLog(domain.NewWorkLogInput{
		OrganizationID: actor.OrganizationID,
		WorkItemID:     ref.ID,
		AuthorID:       actor.Subject,
		AuthorType:     actor.Type,
		AuthorIssuer:   actor.Issuer,
		AgentRunID:     cmd.AgentRunID,
		Minutes:        cmd.Minutes,
		WorkDate:       cmd.WorkDate,
		Note:           cmd.Note,
		ProjectCode:    projectCode,
		WBSCode:        wbsCode,
		GradeCode:      cmd.GradeCode,
		Source:         cmd.Source,
	})
	if err != nil {
		return domain.WorkLog{}, err
	}
	log.WorkItemKey = ref.Key

	event, err := outbox.NewEvent(outbox.NewEventParams{
		OrganizationID:   actor.OrganizationID,
		Producer:         s.producer,
		AggregateType:    "work_log",
		AggregateID:      log.ID,
		AggregateVersion: 1,
		EventType:        "dev.v1.work.logged",
		Payload: map[string]any{
			"work_log_id":   log.ID.String(),
			"work_item_key": ref.Key,
			"product_code":  ref.ProductCode,
			"minutes":       log.Minutes,
			"work_date":     log.WorkDate.Format("2006-01-02"),
			"project_code":  deref(log.ProjectCode),
			"wbs_code":      deref(log.WBSCode),
			"author_id":     log.AuthorID,
			"grade_code":    deref(log.GradeCode),
			"source":        string(log.Source),
		},
	})
	if err != nil {
		return domain.WorkLog{}, err
	}
	companyRef, err := s.companyRef(ctx, actor.OrganizationID)
	if err != nil {
		return domain.WorkLog{}, err
	}
	events := []outbox.Event{event}
	// C-C 套件劳务双发：同一业务事实发 labor.work.logged.v1（dev.v1 退役前
	// 并存；同一 work_record_ref 空间，PPM 按 source_system 分源天然不双计）。
	laborEvent, err := suite.LoggedEvent(suite.WorkLoggedInput{
		OrganizationID: actor.OrganizationID,
		WorkLogID:      log.ID,
		PersonRef:      log.AuthorID,
		Minutes:        log.Minutes,
		WorkDate:       log.WorkDate,
		ProjectCode:    deref(log.ProjectCode),
		WBSCode:        deref(log.WBSCode),
		GradeCode:      deref(log.GradeCode),
	}, companyRef, time.Now().UTC())
	if err != nil {
		return domain.WorkLog{}, err
	}
	events = append(events, laborEvent)
	return s.repo.Insert(ctx, log, events)
}

func (s *Service) Get(ctx context.Context, actor Actor, id uuid.UUID) (domain.WorkLog, error) {
	return s.repo.Get(ctx, actor.OrganizationID, id)
}

func (s *Service) List(ctx context.Context, actor Actor, filter ListFilter) ([]domain.WorkLog, int, error) {
	return s.repo.List(ctx, actor.OrganizationID, filter)
}

func (s *Service) Sum(ctx context.Context, actor Actor, filter ListFilter) (int, error) {
	return s.repo.Sum(ctx, actor.OrganizationID, filter)
}

// Reverse 更正一条工时；minutes 为空表示全额。可多次部分冲正，累计不得超过原工时。
func (s *Service) Reverse(ctx context.Context, actor Actor, workLogID uuid.UUID, minutes *int, note *string) (domain.WorkLog, error) {
	original, err := s.repo.Get(ctx, actor.OrganizationID, workLogID)
	if err != nil {
		return domain.WorkLog{}, err
	}
	if original.ReversalOf != nil {
		return domain.WorkLog{}, apperr.FailedPrecondition("reversal_of", "a reversal cannot be reversed")
	}
	amount := original.Minutes
	if minutes != nil {
		amount = *minutes
	}
	reversal, err := domain.NewReversalOf(original, amount, actor.Subject, note)
	if err != nil {
		return domain.WorkLog{}, err
	}
	reversal.WorkItemKey = original.WorkItemKey

	event, err := outbox.NewEvent(outbox.NewEventParams{
		OrganizationID:   actor.OrganizationID,
		Producer:         s.producer,
		AggregateType:    "work_log",
		AggregateID:      reversal.ID,
		AggregateVersion: 1,
		EventType:        "dev.v1.work.reversed",
		Payload: map[string]any{
			"work_log_id":  reversal.ID.String(),
			"reversal_of":  workLogID.String(),
			"minutes":      reversal.Minutes,
			"project_code": deref(reversal.ProjectCode),
			"wbs_code":     deref(reversal.WBSCode),
			"author_id":    reversal.AuthorID,
		},
	})
	if err != nil {
		return domain.WorkLog{}, err
	}
	companyRef, err := s.companyRef(ctx, actor.OrganizationID)
	if err != nil {
		return domain.WorkLog{}, err
	}
	events := []outbox.Event{event}
	// C-C 红冲双发：labor.work.reversed.v1（minutes 恒负，reversal_of 钉原单）。
	laborEvent, err := suite.ReversedEvent(suite.WorkReversedInput{
		OrganizationID: actor.OrganizationID,
		WorkLogID:      reversal.ID,
		ReversalOf:     workLogID,
		PersonRef:      reversal.AuthorID,
		Minutes:        reversal.Minutes,
		ProjectCode:    deref(reversal.ProjectCode),
		WBSCode:        deref(reversal.WBSCode),
	}, companyRef, time.Now().UTC())
	if err != nil {
		return domain.WorkLog{}, err
	}
	events = append(events, laborEvent)
	return s.repo.Insert(ctx, reversal, events)
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
