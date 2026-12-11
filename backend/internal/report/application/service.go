// Package application 是报表的读模型：只查 work_items + work_item_events。
package application

import (
	"context"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/apperr"
	"github.com/xiaofeiwu/devmaster/backend/internal/report/domain"
)

type Actor struct {
	Subject        string
	OrganizationID uuid.UUID
}

type CycleSample struct {
	Type  string
	Hours float64
}

type ThroughputBucket struct {
	Week  time.Time
	Type  string
	Count int
}

type LoadRow struct {
	Assignee   string
	OpenItems  int
	WIPItems   int
	OpenPoints int
}

type CFDPoint struct {
	Date       time.Time
	Todo       int
	InProgress int
	InReview   int
	Done       int
}

// ProjectEngineering 是一个项目的研发执行聚合，给 Business Graph Gateway 的
// 只读场景面用。只有计数与分钟数——投影在源侧生成，不出标题、人员与内部 ID。
type ProjectEngineering struct {
	ProjectCode        string
	ItemsTotal         int
	ItemsByStatus      []Count
	ItemsByType        []Count
	OpenBugsBySeverity []Count
	WorkLogEntries     int
	WorkLogMinutes     int64
	WorkLogsByProduct  []Minutes
	WorkLogsByGrade    []Minutes
}

// Count 是按某个词表原词（状态 / 类型 / 严重度）的分桶计数。
type Count struct {
	Key   string
	Count int
}

// Minutes 是按产品编码或职级编码分桶的工时；红冲是负分钟，合计自然抵消。
type Minutes struct {
	Key     string
	Entries int
	Minutes int64
}

type Repository interface {
	CycleSamples(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID, from, to time.Time) ([]CycleSample, error)
	Throughput(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID, from, to time.Time) ([]ThroughputBucket, error)
	TeamLoad(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID) ([]LoadRow, error)
	CFD(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID, from, to time.Time) ([]CFDPoint, error)
	CFDLive(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID, from, to time.Time) ([]CFDPoint, error)
	CompletedDaily(ctx context.Context, organizationID, productID uuid.UUID, from, to time.Time) (map[string]map[string]int, error)
	UpsertSnapshot(ctx context.Context, organizationID, productID uuid.UUID, point CFDPoint, completed map[string]int) error
	ProjectEngineering(ctx context.Context, organizationID uuid.UUID, projectCode string) (*ProjectEngineering, error)
}

type CycleSummary struct {
	Type  string  `json:"type"`
	P50   float64 `json:"p50_hours"`
	P85   float64 `json:"p85_hours"`
	P95   float64 `json:"p95_hours"`
	Count int     `json:"count"`
}

type Service struct {
	repo Repository
}

func NewService(repo Repository) *Service { return &Service{repo: repo} }

func (s *Service) CycleTime(ctx context.Context, actor Actor, productID *uuid.UUID, from, to time.Time) ([]CycleSummary, error) {
	if err := validateRange(from, to); err != nil {
		return nil, err
	}
	samples, err := s.repo.CycleSamples(ctx, actor.OrganizationID, productID, from, to)
	if err != nil {
		return nil, err
	}
	byType := map[string][]float64{}
	for _, sample := range samples {
		byType[sample.Type] = append(byType[sample.Type], sample.Hours)
	}
	out := make([]CycleSummary, 0, len(byType))
	for itemType, values := range byType {
		summary, ok := domain.Summarize(values, 5)
		if !ok {
			continue
		}
		out = append(out, CycleSummary{
			Type: itemType, P50: round1(summary.P50), P85: round1(summary.P85),
			P95: round1(summary.P95), Count: summary.Count,
		})
	}
	return out, nil
}

func (s *Service) Throughput(ctx context.Context, actor Actor, productID *uuid.UUID, from, to time.Time) ([]ThroughputBucket, error) {
	if err := validateRange(from, to); err != nil {
		return nil, err
	}
	return s.repo.Throughput(ctx, actor.OrganizationID, productID, from, to)
}

func (s *Service) TeamLoad(ctx context.Context, actor Actor, productID *uuid.UUID) ([]LoadRow, error) {
	return s.repo.TeamLoad(ctx, actor.OrganizationID, productID)
}

func (s *Service) CFD(ctx context.Context, actor Actor, productID *uuid.UUID, from, to time.Time) ([]CFDPoint, error) {
	if err := validateRange(from, to); err != nil {
		return nil, err
	}
	if to.Sub(from) > 90*24*time.Hour {
		return nil, apperr.Invalid("range", "cumulative flow supports at most 90 days")
	}
	return s.repo.CFD(ctx, actor.OrganizationID, productID, from, to)
}

// ProjectEngineering 返回一个项目的研发执行聚合。
//
// 项目编号是自由文本（录入时只 trim），这里精确匹配、大小写敏感。组织内既没有
// 带该项目编号的工作项也没有工时时返回 NOT_FOUND——"不存在"与"没有活动"不作区分，
// 对外统一是不可见。
func (s *Service) ProjectEngineering(ctx context.Context, actor Actor, projectCode string) (*ProjectEngineering, error) {
	projectCode, err := normalizeProjectCode(projectCode)
	if err != nil {
		return nil, err
	}
	return s.repo.ProjectEngineering(ctx, actor.OrganizationID, projectCode)
}

func normalizeProjectCode(raw string) (string, error) {
	code := strings.TrimSpace(raw)
	if code == "" {
		return "", apperr.Invalid("project_code", "project_code is required")
	}
	if utf8.RuneCountInString(code) > 64 {
		return "", apperr.Invalid("project_code", "project_code must be at most 64 characters")
	}
	if strings.ContainsFunc(code, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", apperr.Invalid("project_code", "project_code must not contain whitespace or control characters")
	}
	return code, nil
}

// SnapshotRange 把区间内的每日存量与完成数固化成快照。
// 日报只跑当天；回填/压测可传更长区间。
func (s *Service) SnapshotRange(ctx context.Context, actor Actor, productID uuid.UUID, from, to time.Time) (int, error) {
	if err := validateRange(from, to); err != nil {
		return 0, err
	}
	points, err := s.repo.CFDLive(ctx, actor.OrganizationID, &productID, from, to)
	if err != nil {
		return 0, err
	}
	completed, err := s.repo.CompletedDaily(ctx, actor.OrganizationID, productID, from, to)
	if err != nil {
		return 0, err
	}
	for _, point := range points {
		if err := s.repo.UpsertSnapshot(ctx, actor.OrganizationID, productID, point,
			completed[point.Date.Format("2006-01-02")]); err != nil {
			return 0, err
		}
	}
	return len(points), nil
}

func validateRange(from, to time.Time) error {
	if !to.After(from) {
		return apperr.Invalid("range", "to must be after from")
	}
	if to.Sub(from) > 366*24*time.Hour {
		return apperr.Invalid("range", "range must be within 366 days")
	}
	return nil
}

func round1(value float64) float64 {
	return float64(int64(value*10+0.5)) / 10
}
