package idempotency_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/database"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/dbtest"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/idempotency"
)

const scope = "workitem.create"

func newResponse() *devv1.CreateWorkItemResponse { return &devv1.CreateWorkItemResponse{} }

func write(ctx context.Context, db *database.DB, org uuid.UUID, scope, key string,
	req *devv1.CreateWorkItemRequest, calls *int) (*devv1.CreateWorkItemResponse, error) {
	return idempotency.Do(ctx, db, org, scope, key, req, newResponse,
		func(context.Context) (*devv1.CreateWorkItemResponse, error) {
			*calls++
			return &devv1.CreateWorkItemResponse{WorkItem: &devv1.WorkItem{Key: "HOSP-1", Title: req.GetTitle()}}, nil
		})
}

func setup(t *testing.T) (*database.DB, uuid.UUID) {
	t.Helper()
	db := dbtest.DB(t)
	dbtest.Cleanup(t)
	org := uuid.New()
	dbtest.Organization(t, org)
	return db, org
}

func TestDoReplaysCachedResponse(t *testing.T) {
	db, org := setup(t)
	ctx := context.Background()
	req := &devv1.CreateWorkItemRequest{Title: "登录页白屏", Type: devv1.WorkItemType_WORK_ITEM_TYPE_BUG}
	calls := 0

	first, err := write(ctx, db, org, scope, "pump:work-item:a1", req, &calls)
	if err != nil {
		t.Fatalf("首次写入报错：%v", err)
	}
	// 改标题模拟"草稿在提交之后被改过"以外的情形：同一份请求原键重放。
	replayed, err := write(ctx, db, org, scope, "pump:work-item:a1", req, &calls)
	if err != nil {
		t.Fatalf("同键重放报错：%v", err)
	}
	if calls != 1 {
		t.Fatalf("同键重放不应再执行业务写，calls=%d", calls)
	}
	if !proto.Equal(first, replayed) {
		t.Fatalf("重放应返回同一份响应：first=%v replayed=%v", first, replayed)
	}
}

func TestDoRejectsSameKeyDifferentRequest(t *testing.T) {
	db, org := setup(t)
	ctx := context.Background()
	calls := 0
	if _, err := write(ctx, db, org, scope, "pump:work-item:a2",
		&devv1.CreateWorkItemRequest{Title: "原意图"}, &calls); err != nil {
		t.Fatalf("首次写入报错：%v", err)
	}

	_, err := write(ctx, db, org, scope, "pump:work-item:a2",
		&devv1.CreateWorkItemRequest{Title: "改过的意图"}, &calls)
	if status.Code(err) != codes.Aborted {
		t.Fatalf("同键异体应返回 Aborted，得到 %v", err)
	}
	if calls != 1 {
		t.Fatalf("同键异体不得执行业务写，calls=%d", calls)
	}
}

// 客户端超时最爱落在业务提交之后。这时请求上下文已被取消，幂等记录仍必须落，
// 且这次调用不能被报成失败——否则调用方会把"已生效"当成"没发生"。
func TestDoPersistsRecordAfterRequestCancellation(t *testing.T) {
	db, org := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := &devv1.CreateWorkItemRequest{Title: "提交后才超时"}
	calls := 0

	committed, err := idempotency.Do(ctx, db, org, scope, "pump:work-item:a3", req, newResponse,
		func(context.Context) (*devv1.CreateWorkItemResponse, error) {
			calls++
			cancel()
			return &devv1.CreateWorkItemResponse{WorkItem: &devv1.WorkItem{Key: "HOSP-1", Title: req.GetTitle()}}, nil
		})
	if err != nil {
		t.Fatalf("业务已提交，调用不得报失败：%v", err)
	}

	outcome, found, err := idempotency.Load(context.Background(), db, org, scope, "pump:work-item:a3")
	if err != nil || !found {
		t.Fatalf("请求取消后记录仍应可回查：found=%v err=%v", found, err)
	}
	cached := newResponse()
	if !outcome.Response.MessageIs(cached) || outcome.Response.UnmarshalTo(cached) != nil || !proto.Equal(committed, cached) {
		t.Fatalf("回查到的响应与已提交的不一致：%v", outcome.Response)
	}

	replayed, err := write(context.Background(), db, org, scope, "pump:work-item:a3", req, &calls)
	if err != nil || calls != 1 || !proto.Equal(committed, replayed) {
		t.Fatalf("同键重提应回放而非再写一次：calls=%d err=%v", calls, err)
	}
}

func TestLoadReportsNotFound(t *testing.T) {
	db, org := setup(t)

	outcome, found, err := idempotency.Load(context.Background(), db, org, scope, "pump:work-item:never")
	if err != nil || found {
		t.Fatalf("未写过的键应 found=false：found=%v err=%v outcome=%+v", found, err, outcome)
	}
	if _, found, err := idempotency.Load(context.Background(), db, org, scope, "  "); err == nil || found {
		t.Fatalf("空键应报 InvalidArgument：found=%v err=%v", found, err)
	}
}

// 改造之前落的记录是不带类型的裸字节，保留期内仍可能被重放。
func TestLegacyUntypedRecordStillReplays(t *testing.T) {
	db, org := setup(t)
	ctx := context.Background()
	req := &devv1.CreateWorkItemRequest{Title: "旧格式记录"}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	hash := sha256.Sum256(raw)
	legacy, err := proto.Marshal(&devv1.CreateWorkItemResponse{WorkItem: &devv1.WorkItem{Key: "HOSP-LEGACY"}})
	if err != nil {
		t.Fatalf("marshal legacy response: %v", err)
	}
	if err := db.InOrgTx(ctx, org, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO idempotency_keys (key, organization_id, scope, request_hash, response_blob, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, now(), now() + interval '7 days')`,
			idempotency.CompositeKey(org, scope, "pump:work-item:legacy"), org, scope, hash[:], legacy)
		return err
	}); err != nil {
		t.Fatalf("植入旧格式记录失败：%v", err)
	}

	calls := 0
	replayed, err := write(ctx, db, org, scope, "pump:work-item:legacy", req, &calls)
	if err != nil || calls != 0 || replayed.GetWorkItem().GetKey() != "HOSP-LEGACY" {
		t.Fatalf("旧格式记录应按原消息重放：calls=%d err=%v key=%q", calls, err, replayed.GetWorkItem().GetKey())
	}

	if _, _, err := idempotency.Load(ctx, db, org, scope, "pump:work-item:legacy"); !errors.Is(err, idempotency.ErrUntypedRecord) {
		t.Fatalf("旧格式记录回查应报 ErrUntypedRecord，得到 %v", err)
	}
}

func TestKeysAreScopedByOrganizationAndScope(t *testing.T) {
	db, org := setup(t)
	other := uuid.New()
	dbtest.Organization(t, other)
	ctx := context.Background()
	req := &devv1.CreateWorkItemRequest{Title: "同键不同范围"}
	calls := 0

	for _, item := range []struct {
		org   uuid.UUID
		scope string
	}{{org, scope}, {org, "workitem.update"}, {other, scope}} {
		if _, err := write(ctx, db, item.org, item.scope, "same-key", req, &calls); err != nil {
			t.Fatalf("写入 (%s) 报错：%v", item.scope, err)
		}
	}
	if calls != 3 {
		t.Fatalf("不同组织或 scope 的同把键互不相干，calls=%d", calls)
	}
	if _, found, err := idempotency.Load(ctx, db, org, scope, "same-key"); err != nil || !found {
		t.Fatalf("本组织应能回查：found=%v err=%v", found, err)
	}
	if _, found, err := idempotency.Load(ctx, db, other, scope, "same-key"); err != nil || !found {
		t.Fatalf("另一组织应能回查自己的同名键：found=%v err=%v", found, err)
	}
	// 键的空间是"组织 + scope + 键"：scope 不同就查不到对方的记录。
	if _, found, err := idempotency.Load(ctx, db, org, "workitem.update", "no-such-key"); err != nil || found {
		t.Fatalf("不存在的键应查不到：found=%v err=%v", found, err)
	}
	if _, found, err := idempotency.Load(ctx, db, other, "workitem.update", "same-key"); err != nil || found {
		t.Fatalf("scope 不同则查不到：found=%v err=%v", found, err)
	}
}
