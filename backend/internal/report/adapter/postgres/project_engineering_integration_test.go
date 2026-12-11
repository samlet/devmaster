package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/apperr"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/dbtest"
	productpostgres "github.com/xiaofeiwu/devmaster/backend/internal/product/adapter/postgres"
	productdomain "github.com/xiaofeiwu/devmaster/backend/internal/product/domain"
	reportpostgres "github.com/xiaofeiwu/devmaster/backend/internal/report/adapter/postgres"
	reportapp "github.com/xiaofeiwu/devmaster/backend/internal/report/application"
	workitempostgres "github.com/xiaofeiwu/devmaster/backend/internal/workitem/adapter/postgres"
	workitemapp "github.com/xiaofeiwu/devmaster/backend/internal/workitem/application"
	workitemdomain "github.com/xiaofeiwu/devmaster/backend/internal/workitem/domain"
	worklogpostgres "github.com/xiaofeiwu/devmaster/backend/internal/worklog/adapter/postgres"
	worklogdomain "github.com/xiaofeiwu/devmaster/backend/internal/worklog/domain"
)

func strPtr(value string) *string                                        { return &value }
func severityPtr(value workitemdomain.Severity) *workitemdomain.Severity { return &value }

func TestProjectEngineeringProjectsOnlyTheProject(t *testing.T) {
	db := dbtest.DB(t)
	dbtest.Cleanup(t)
	org := uuid.New()
	dbtest.Organization(t, org)
	ctx := context.Background()

	product, err := productdomain.NewProduct(productdomain.NewProductInput{
		OrganizationID: org, Key: "HOSP", Name: "酒店 PMS",
	})
	if err != nil {
		t.Fatalf("构造产品失败：%v", err)
	}
	if _, err := productpostgres.NewRepository(db).Create(ctx, product, nil); err != nil {
		t.Fatalf("创建产品失败：%v", err)
	}
	repo := workitempostgres.NewRepository(db)

	// 同一项目：一个进行中的任务、一个严重度 MAJOR 的未终态缺陷、一个已完成的缺陷。
	items := []workitemdomain.NewWorkItemInput{
		{
			OrganizationID: org, ProductID: product.ID, Type: workitemdomain.TypeTask,
			Title: "接入日志", ProjectCode: strPtr("PRJ-100"), ReporterID: "alice",
		},
		{
			OrganizationID: org, ProductID: product.ID, Type: workitemdomain.TypeBug,
			Title: "登录页白屏", ProjectCode: strPtr("PRJ-100"), ReporterID: "alice",
			Severity: severityPtr(workitemdomain.SeverityMajor),
		},
		{
			OrganizationID: org, ProductID: product.ID, Type: workitemdomain.TypeBug,
			Title: "早已修好的缺陷", ProjectCode: strPtr("PRJ-100"), ReporterID: "alice",
			Severity: severityPtr(workitemdomain.SeverityTrivial),
		},
		// 别的项目：不得计入 PRJ-100。
		{
			OrganizationID: org, ProductID: product.ID, Type: workitemdomain.TypeTask,
			Title: "另一个项目", ProjectCode: strPtr("PRJ-200"), ReporterID: "bob",
		},
		// 没有项目编号：不进任何项目视图。
		{
			OrganizationID: org, ProductID: product.ID, Type: workitemdomain.TypeStory,
			Title: "未挂项目", ReporterID: "bob",
		},
	}
	created := make([]uuid.UUID, len(items))
	for i, input := range items {
		key, rank, err := repo.ReserveIdentity(ctx, org, product.ID)
		if err != nil {
			t.Fatalf("分配编号 %d 失败：%v", i, err)
		}
		input.Key, input.Rank = key, rank
		item, err := workitemdomain.NewWorkItem(input)
		if err != nil {
			t.Fatalf("构造工作项 %d 失败：%v", i, err)
		}
		if i == 2 {
			// 直接置终态：走迁移会触发"进行中必须有指派"与缺陷解决的前置，
			// 而本测试只关心聚合口径。
			item.Status = workitemdomain.StatusClosed
			item.ResolvedAt = timePtr(time.Now().UTC())
		}
		event := workitemapp.EventRecord{
			WorkItemID: item.ID, EventType: "created", ToStatus: &item.Status,
			ActorID: "alice", ActorType: "HUMAN", OccurredAt: item.CreatedAt,
		}
		if _, err := repo.Create(ctx, item, event, nil); err != nil {
			t.Fatalf("创建工作项 %d 失败：%v", i, err)
		}
		created[i] = item.ID
	}

	worklogs := worklogpostgres.NewRepository(db)
	logs := []worklogdomain.NewWorkLogInput{
		{
			OrganizationID: org, WorkItemID: created[0], AuthorID: "alice",
			Minutes: 90, GradeCode: strPtr("P5"), ProjectCode: strPtr("PRJ-100"), Source: worklogdomain.SourceManual,
		},
		{
			OrganizationID: org, WorkItemID: created[1], AuthorID: "alice",
			Minutes: 30, GradeCode: strPtr("P5"), ProjectCode: strPtr("PRJ-100"), Source: worklogdomain.SourceManual,
		},
		// 别项目的工时不计入。
		{
			OrganizationID: org, WorkItemID: created[3], AuthorID: "bob",
			Minutes: 600, GradeCode: strPtr("P6"), ProjectCode: strPtr("PRJ-200"), Source: worklogdomain.SourceManual,
		},
	}
	for i, input := range logs {
		log, err := worklogdomain.NewWorkLog(input)
		if err != nil {
			t.Fatalf("构造工时 %d 失败：%v", i, err)
		}
		if _, err := worklogs.Insert(ctx, log, nil); err != nil {
			t.Fatalf("创建工时 %d 失败：%v", i, err)
		}
	}

	service := reportapp.NewService(reportpostgres.NewRepository(db))
	engineering, err := service.ProjectEngineering(ctx, reportapp.Actor{Subject: "alice", OrganizationID: org}, "PRJ-100")
	if err != nil {
		t.Fatalf("查项目研发全景失败：%v", err)
	}
	if engineering.ItemsTotal != 3 {
		t.Fatalf("应只统计 PRJ-100 的 3 个工作项，得到 %d", engineering.ItemsTotal)
	}
	if got := countOf(engineering.ItemsByType, "BUG"); got != 2 {
		t.Fatalf("缺陷应为 2 个，得到 %d（%+v）", got, engineering.ItemsByType)
	}
	if got := countOf(engineering.ItemsByStatus, "CLOSED"); got != 1 {
		t.Fatalf("已关闭应为 1 个，得到 %d（%+v）", got, engineering.ItemsByStatus)
	}
	if got := countOf(engineering.OpenBugsBySeverity, "MAJOR"); got != 1 {
		t.Fatalf("未终态严重缺陷应为 1 个，得到 %d（%+v）", got, engineering.OpenBugsBySeverity)
	}
	if got := countOf(engineering.OpenBugsBySeverity, "TRIVIAL"); got != 0 {
		t.Fatalf("已关闭的缺陷不得计入未终态，得到 %d", got)
	}
	if engineering.WorkLogEntries != 2 || engineering.WorkLogMinutes != 120 {
		t.Fatalf("工时应为 2 条 120 分钟，得到 %d 条 %d 分钟", engineering.WorkLogEntries, engineering.WorkLogMinutes)
	}
	if got := minutesOf(engineering.WorkLogsByProduct, "HOSP"); got != 120 {
		t.Fatalf("按产品的工时合计应为 120，得到 %d（%+v）", got, engineering.WorkLogsByProduct)
	}
	if got := minutesOf(engineering.WorkLogsByGrade, "P5"); got != 120 {
		t.Fatalf("按职级的工时合计应为 120，得到 %d（%+v）", got, engineering.WorkLogsByGrade)
	}

	// 组织内没有这个项目：NOT_FOUND（对外统一"不可见"）。
	_, err = service.ProjectEngineering(ctx, reportapp.Actor{Subject: "alice", OrganizationID: org}, "NOPE-1")
	if kind, ok := apperr.KindOf(err); !ok || kind != apperr.KindNotFound {
		t.Fatalf("未知项目应返回 NOT_FOUND，得到 %v", err)
	}
	// 别的组织看不到本项目：同样是 NOT_FOUND，不是空结果。
	other := uuid.New()
	dbtest.Organization(t, other)
	if _, err := service.ProjectEngineering(ctx, reportapp.Actor{Subject: "carol", OrganizationID: other}, "PRJ-100"); err == nil {
		t.Fatal("跨组织读取必须失败")
	}
	// 编号里有空白是调用方 bug，归 INVALID。
	if _, err := service.ProjectEngineering(ctx, reportapp.Actor{Subject: "alice", OrganizationID: org}, "PRJ 100"); err == nil {
		t.Fatal("含空白的项目编号应被拒")
	}
}

func timePtr(value time.Time) *time.Time { return &value }

func countOf(items []reportapp.Count, key string) int {
	for _, item := range items {
		if item.Key == key {
			return item.Count
		}
	}
	return 0
}

func minutesOf(items []reportapp.Minutes, key string) int64 {
	for _, item := range items {
		if item.Key == key {
			return item.Minutes
		}
	}
	return 0
}
