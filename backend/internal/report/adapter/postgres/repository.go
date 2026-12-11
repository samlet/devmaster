// Package postgres 是报表的 SQL 读模型。
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	boarddomain "github.com/xiaofeiwu/devmaster/backend/internal/board/domain"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/apperr"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/database"
	"github.com/xiaofeiwu/devmaster/backend/internal/report/application"
	workitemdomain "github.com/xiaofeiwu/devmaster/backend/internal/workitem/domain"
)

const doneStatuses = `('DONE','CLOSED','VERIFIED','WONTFIX')`

type Repository struct {
	db *database.DB
}

var _ application.Repository = (*Repository)(nil)

func NewRepository(db *database.DB) *Repository { return &Repository{db: db} }

func (r *Repository) CycleSamples(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID, from, to time.Time) ([]application.CycleSample, error) {
	var samples []application.CycleSample
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		// 先在事件表里按 item 聚合出首次完成时间，再 join 工作项取 type/created_at。
		// 先 join 再 GROUP BY 会把 10 万项的 join 结果整体聚合，慢一个数量级。
		query := `
			WITH first_done AS (
				SELECT e.work_item_id, min(e.occurred_at) AS done_at
				  FROM work_item_events e
				 WHERE e.organization_id = $1
				   AND e.to_status IN ` + doneStatuses + `
				   AND e.occurred_at >= $2 AND e.occurred_at < $3`
		args := []any{organizationID, from, to}
		if productID != nil {
			args = append(args, *productID)
			query += fmt.Sprintf(" AND e.product_id = $%d", len(args))
		}
		query += `
				 GROUP BY e.work_item_id
			)
			SELECT w.type, extract(epoch FROM (d.done_at - w.created_at)) / 3600.0
			  FROM first_done d JOIN work_items w ON w.id = d.work_item_id`
		if productID != nil {
			query += fmt.Sprintf(" WHERE w.product_id = $%d", len(args))
		}
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("cycle samples: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var sample application.CycleSample
			if err := rows.Scan(&sample.Type, &sample.Hours); err != nil {
				return err
			}
			samples = append(samples, sample)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return samples, nil
}

func (r *Repository) Throughput(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID, from, to time.Time) ([]application.ThroughputBucket, error) {
	if productID != nil {
		buckets, err := r.throughputFromSnapshots(ctx, organizationID, *productID, from, to)
		if err != nil {
			return nil, err
		}
		if len(buckets) > 0 {
			return buckets, nil
		}
	}
	return r.throughputLive(ctx, organizationID, productID, from, to)
}

func (r *Repository) throughputFromSnapshots(ctx context.Context, organizationID, productID uuid.UUID, from, to time.Time) ([]application.ThroughputBucket, error) {
	var buckets []application.ThroughputBucket
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT date_trunc('week', s.snapshot_date)::date, t.key, sum(t.value::int)
			  FROM report_daily_snapshots s,
			       jsonb_each_text(s.completed_by_type) AS t(key, value)
			 WHERE s.organization_id = $1 AND s.product_id = $2
			   AND s.snapshot_date >= $3 AND s.snapshot_date < $4
			 GROUP BY 1, 2 ORDER BY 1, 2`, organizationID, productID, from, to)
		if err != nil {
			return fmt.Errorf("throughput snapshots: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var bucket application.ThroughputBucket
			if err := rows.Scan(&bucket.Week, &bucket.Type, &bucket.Count); err != nil {
				return err
			}
			buckets = append(buckets, bucket)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return buckets, nil
}

func (r *Repository) throughputLive(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID, from, to time.Time) ([]application.ThroughputBucket, error) {
	var buckets []application.ThroughputBucket
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		query := `
			WITH done AS (
				SELECT w.id, w.type, min(e.occurred_at) AS done_at
				  FROM work_items w
				  JOIN work_item_events e ON e.work_item_id = w.id
				 WHERE w.organization_id = $1
				   AND e.to_status IN ` + doneStatuses + `
				   AND e.occurred_at >= $2 AND e.occurred_at < $3`
		args := []any{organizationID, from, to}
		if productID != nil {
			args = append(args, *productID)
			query += fmt.Sprintf(" AND e.product_id = $%d", len(args))
		}
		query += `
				 GROUP BY w.id, w.type
			)
			SELECT date_trunc('week', done_at)::date, type, count(*)
			  FROM done GROUP BY 1, 2 ORDER BY 1, 2`
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("throughput: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var bucket application.ThroughputBucket
			if err := rows.Scan(&bucket.Week, &bucket.Type, &bucket.Count); err != nil {
				return err
			}
			buckets = append(buckets, bucket)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return buckets, nil
}

func (r *Repository) TeamLoad(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID) ([]application.LoadRow, error) {
	var rowsOut []application.LoadRow
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		query := `
			SELECT coalesce(nullif(btrim(assignee_id), ''), 'UNASSIGNED'),
			       count(*) FILTER (WHERE status NOT IN ('DONE','CLOSED','VERIFIED','WONTFIX','CANCELLED')),
			       count(*) FILTER (WHERE status IN ('IN_PROGRESS','IN_REVIEW','RESOLVED')),
			       coalesce(sum(story_points) FILTER (
			           WHERE status NOT IN ('DONE','CLOSED','VERIFIED','WONTFIX','CANCELLED')), 0)
			  FROM work_items
			 WHERE organization_id = $1`
		args := []any{organizationID}
		if productID != nil {
			args = append(args, *productID)
			query += fmt.Sprintf(" AND product_id = $%d", len(args))
		}
		query += ` GROUP BY 1 ORDER BY 2 DESC, 1`
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("team load: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var row application.LoadRow
			if err := rows.Scan(&row.Assignee, &row.OpenItems, &row.WIPItems, &row.OpenPoints); err != nil {
				return err
			}
			rowsOut = append(rowsOut, row)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return rowsOut, nil
}

// CFD 用"当前存量 − 窗口内事件"倒推窗口起点，再按天正推。
//
// 只扫窗口内的事件（14 天约 5 万条），不对全部历史做 DISTINCT ON；
// 10 万项下这是 1.5s → 100ms 级别的差别。
func (r *Repository) CFD(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID, from, to time.Time) ([]application.CFDPoint, error) {
	if productID != nil {
		points, err := r.cfdFromSnapshots(ctx, organizationID, *productID, from, to)
		if err != nil {
			return nil, err
		}
		if len(points) > 0 {
			return points, nil
		}
	}
	return r.cfdLive(ctx, organizationID, productID, from, to)
}

func (r *Repository) cfdFromSnapshots(ctx context.Context, organizationID, productID uuid.UUID, from, to time.Time) ([]application.CFDPoint, error) {
	var points []application.CFDPoint
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT snapshot_date, todo, in_progress, in_review, done
			  FROM report_daily_snapshots
			 WHERE organization_id = $1 AND product_id = $2
			   AND snapshot_date >= $3 AND snapshot_date < $4
			 ORDER BY snapshot_date`, organizationID, productID, from, to)
		if err != nil {
			return fmt.Errorf("cfd snapshots: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var point application.CFDPoint
			if err := rows.Scan(&point.Date, &point.Todo, &point.InProgress, &point.InReview, &point.Done); err != nil {
				return err
			}
			points = append(points, point)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return points, nil
}

func (r *Repository) CFDLive(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID, from, to time.Time) ([]application.CFDPoint, error) {
	return r.cfdLive(ctx, organizationID, productID, from, to)
}

func (r *Repository) cfdLive(ctx context.Context, organizationID uuid.UUID, productID *uuid.UUID, from, to time.Time) ([]application.CFDPoint, error) {
	var points []application.CFDPoint
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		counts := map[boarddomain.Column]int{}
		currentQuery := `SELECT status, count(*) FROM work_items WHERE organization_id = $1`
		currentArgs := []any{organizationID}
		if productID != nil {
			currentArgs = append(currentArgs, *productID)
			currentQuery += fmt.Sprintf(" AND product_id = $%d", len(currentArgs))
		}
		currentQuery += " GROUP BY status"
		rows, err := tx.QueryContext(ctx, currentQuery, currentArgs...)
		if err != nil {
			return fmt.Errorf("cfd current: %w", err)
		}
		for rows.Next() {
			var (
				status string
				count  int
			)
			if err := rows.Scan(&status, &count); err != nil {
				rows.Close()
				return err
			}
			if column, ok := boarddomain.ColumnFor(workitemdomain.Status(status)); ok {
				counts[column] += count
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		type event struct {
			at   time.Time
			from *string
			to   string
		}
		now := time.Now().UTC()
		eventQuery := `
			SELECT e.occurred_at, e.from_status, e.to_status
			  FROM work_item_events e
			 WHERE e.organization_id = $1 AND e.occurred_at >= $2 AND e.occurred_at <= $3
			   AND e.to_status IS NOT NULL`
		eventArgs := []any{organizationID, from, now}
		if productID != nil {
			eventArgs = append(eventArgs, *productID)
			eventQuery += fmt.Sprintf(" AND e.product_id = $%d", len(eventArgs))
		}
		eventQuery += ` ORDER BY e.occurred_at, e.id`
		eventRows, err := tx.QueryContext(ctx, eventQuery, eventArgs...)
		if err != nil {
			return fmt.Errorf("cfd events: %w", err)
		}
		var events []event
		for eventRows.Next() {
			var current event
			if err := eventRows.Scan(&current.at, &current.from, &current.to); err != nil {
				eventRows.Close()
				return err
			}
			events = append(events, current)
		}
		eventRows.Close()
		if err := eventRows.Err(); err != nil {
			return err
		}

		// 倒推：把窗口内的事件从当前存量里减回去，得到 from 时点的存量。
		for i := len(events) - 1; i >= 0; i-- {
			if column, ok := boarddomain.ColumnFor(workitemdomain.Status(events[i].to)); ok {
				counts[column]--
			}
			if events[i].from != nil {
				if column, ok := boarddomain.ColumnFor(workitemdomain.Status(*events[i].from)); ok {
					counts[column]++
				}
			}
		}

		index := 0
		for day := from.UTC().Truncate(24 * time.Hour); day.Before(to); day = day.AddDate(0, 0, 1) {
			end := day.AddDate(0, 0, 1)
			for index < len(events) && events[index].at.Before(end) {
				if column, ok := boarddomain.ColumnFor(workitemdomain.Status(events[index].to)); ok {
					counts[column]++
				}
				if events[index].from != nil {
					if column, ok := boarddomain.ColumnFor(workitemdomain.Status(*events[index].from)); ok {
						counts[column]--
					}
				}
				index++
			}
			points = append(points, application.CFDPoint{
				Date:       day,
				Todo:       counts[boarddomain.ColumnTodo],
				InProgress: counts[boarddomain.ColumnInProgress],
				InReview:   counts[boarddomain.ColumnInReview],
				Done:       counts[boarddomain.ColumnDone],
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return points, nil
}

// CompletedDaily 返回窗口内每天首次完成的类型分布，供快照固化。
func (r *Repository) CompletedDaily(ctx context.Context, organizationID, productID uuid.UUID, from, to time.Time) (map[string]map[string]int, error) {
	out := map[string]map[string]int{}
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			WITH done AS (
				SELECT w.id, w.type, min(e.occurred_at) AS done_at
				  FROM work_items w
				  JOIN work_item_events e ON e.work_item_id = w.id
				 WHERE w.organization_id = $1 AND e.product_id = $2
				   AND e.to_status IN `+doneStatuses+`
				   AND e.occurred_at >= $3 AND e.occurred_at < $4
				 GROUP BY w.id, w.type
			)
			SELECT done_at::date, type, count(*) FROM done GROUP BY 1, 2`,
			organizationID, productID, from, to)
		if err != nil {
			return fmt.Errorf("completed daily: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var (
				day      time.Time
				itemType string
				count    int
			)
			if err := rows.Scan(&day, &itemType, &count); err != nil {
				return err
			}
			key := day.Format("2006-01-02")
			if out[key] == nil {
				out[key] = map[string]int{}
			}
			out[key][itemType] += count
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Repository) UpsertSnapshot(ctx context.Context, organizationID, productID uuid.UUID, point application.CFDPoint, completed map[string]int) error {
	if completed == nil {
		completed = map[string]int{}
	}
	encoded, err := json.Marshal(completed)
	if err != nil {
		return err
	}
	return r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO report_daily_snapshots
				(organization_id, product_id, snapshot_date, todo, in_progress, in_review, done, completed_by_type)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (organization_id, product_id, snapshot_date) DO UPDATE
			   SET todo = EXCLUDED.todo, in_progress = EXCLUDED.in_progress,
			       in_review = EXCLUDED.in_review, done = EXCLUDED.done,
			       completed_by_type = EXCLUDED.completed_by_type`,
			organizationID, productID, point.Date, point.Todo, point.InProgress,
			point.InReview, point.Done, encoded)
		if err != nil {
			return fmt.Errorf("upsert report snapshot: %w", err)
		}
		return nil
	})
}

// openBugs 是"未到终态"的缺陷口径，与团队负载报表的 open 集合一致。
const openBugs = `('BACKLOG','TODO','OPEN','IN_PROGRESS','IN_REVIEW','RESOLVED','VERIFIED','REOPENED')`

// ProjectEngineering 在一个组织内按项目编号聚合研发执行事实。
//
// 三条查询各自只读一张表/一个 join，都走 (organization_id, project_code) 索引；
// 分配置桶在 Go 侧做：SQL 只出原词与计数，不在数据库里做词表映射（词表是领域常量）。
// 组织内既没有带该项目编号的工作项、也没有工时时返回 apperr.NotFound——对外统一"不可见"。
func (r *Repository) ProjectEngineering(ctx context.Context, organizationID uuid.UUID, projectCode string) (*application.ProjectEngineering, error) {
	out := &application.ProjectEngineering{ProjectCode: projectCode}
	found := false
	err := r.db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*) FROM work_items
			 WHERE organization_id = $1 AND project_code = $2`,
			organizationID, projectCode).Scan(&out.ItemsTotal); err != nil {
			return fmt.Errorf("project engineering: count items: %w", err)
		}
		if out.ItemsTotal > 0 {
			found = true
		}
		if err := fillCounts(ctx, tx, `
			SELECT status, count(*) FROM work_items
			 WHERE organization_id = $1 AND project_code = $2
			 GROUP BY status ORDER BY status`,
			organizationID, projectCode, &out.ItemsByStatus); err != nil {
			return err
		}
		if err := fillCounts(ctx, tx, `
			SELECT type, count(*) FROM work_items
			 WHERE organization_id = $1 AND project_code = $2
			 GROUP BY type ORDER BY type`,
			organizationID, projectCode, &out.ItemsByType); err != nil {
			return err
		}
		if err := fillCounts(ctx, tx, `
			SELECT severity, count(*) FROM work_items
			 WHERE organization_id = $1 AND project_code = $2
			   AND type = 'BUG' AND severity IS NOT NULL
			   AND status IN `+openBugs+`
			 GROUP BY severity ORDER BY severity`,
			organizationID, projectCode, &out.OpenBugsBySeverity); err != nil {
			return err
		}

		nilKey := "UNSPECIFIED"
		if err := fillMinutes(ctx, tx, `
			SELECT coalesce(nullif(btrim(p.key), ''), '`+nilKey+`'), count(*), coalesce(sum(l.minutes), 0)
			  FROM work_logs l
			  JOIN work_items w ON w.organization_id = l.organization_id AND w.id = l.work_item_id
			  LEFT JOIN products p ON p.organization_id = w.organization_id AND p.id = w.product_id
			 WHERE l.organization_id = $1 AND l.project_code = $2
			 GROUP BY 1 ORDER BY 1`,
			organizationID, projectCode, &out.WorkLogEntries, &out.WorkLogMinutes, &out.WorkLogsByProduct); err != nil {
			return err
		}
		if out.WorkLogEntries > 0 {
			found = true
		}
		if err := fillMinutes(ctx, tx, `
			SELECT coalesce(nullif(btrim(grade_code), ''), '`+nilKey+`'), count(*), coalesce(sum(minutes), 0)
			  FROM work_logs
			 WHERE organization_id = $1 AND project_code = $2
			 GROUP BY 1 ORDER BY 1`,
			organizationID, projectCode, &out.WorkLogEntries, &out.WorkLogMinutes, &out.WorkLogsByGrade); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, apperr.NotFound(fmt.Sprintf("project %s has no engineering activity in this organization", projectCode))
	}
	return out, nil
}

// fillCounts 按词表原词分桶。
func fillCounts(ctx context.Context, tx *sql.Tx, query string, organizationID uuid.UUID, projectCode string, target *[]application.Count) error {
	rows, err := tx.QueryContext(ctx, query, organizationID, projectCode)
	if err != nil {
		return fmt.Errorf("project engineering: counts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item application.Count
		if err := rows.Scan(&item.Key, &item.Count); err != nil {
			return err
		}
		*target = append(*target, item)
	}
	return rows.Err()
}

// fillMinutes 按产品/职级分桶。两个查询各扫一遍工时，合计（entries/minutes）
// 取第二遍的结果覆盖第一遍：两遍的分组口径不同，但总量相同。
func fillMinutes(ctx context.Context, tx *sql.Tx, query string, organizationID uuid.UUID, projectCode string, entries *int, minutes *int64, target *[]application.Minutes) error {
	rows, err := tx.QueryContext(ctx, query, organizationID, projectCode)
	if err != nil {
		return fmt.Errorf("project engineering: minutes: %w", err)
	}
	defer rows.Close()
	var (
		totalEntries int
		totalMinutes int64
	)
	for rows.Next() {
		var item application.Minutes
		if err := rows.Scan(&item.Key, &item.Entries, &item.Minutes); err != nil {
			return err
		}
		totalEntries += item.Entries
		totalMinutes += item.Minutes
		*target = append(*target, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	*entries, *minutes = totalEntries, totalMinutes
	return nil
}
