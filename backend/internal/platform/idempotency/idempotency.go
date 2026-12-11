// Package idempotency 保证写接口"同一个 key 重放返回同一结果"。
//
// 语义与生态其它仓一致：
//   - 同 key 同请求 → 返回缓存响应；
//   - 同 key 异请求 → ABORTED（不能悄悄把两次不同的意图当成一次）；
//   - 保留 7 天，过期后同一个 key 可以重新使用。
//
// 已知边界（docs/17 §3）：记录**不与业务写同事务**，业务提交之后才落。所以
// 落记录不受请求取消影响——客户端超时最爱落在业务提交之后，这时丢记录等于
// 让同键重提再写一次。并发同键、以及"提交后、落记录前"进程崩溃，仍可能双写
// 或丢记录；要彻底关闭需把记录并入业务事务。
package idempotency

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/database"
)

const ttl = 7 * 24 * time.Hour

// 业务写已成功后落记录的预算与这之内的最多尝试次数。
const (
	settleBudget   = 5 * time.Second
	settleAttempts = 3
)

// Do 执行一次幂等写。
//
// 泛型让调用方直接拿到具体响应类型，不必在调用处做 type assertion；
// newResponse 必须返回一个空的 proto 消息（用于反序列化缓存）。
func Do[T proto.Message](
	ctx context.Context,
	db *database.DB,
	organizationID uuid.UUID,
	scope string,
	key string,
	request proto.Message,
	newResponse func() T,
	fn func(context.Context) (T, error),
) (T, error) {
	var zero T
	if key == "" {
		return zero, status.Error(codes.InvalidArgument, "idempotency_key is required for write operations")
	}
	if newResponse == nil {
		return zero, errors.New("idempotency: newResponse must not be nil")
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	if err != nil {
		return zero, fmt.Errorf("marshal idempotent request: %w", err)
	}
	requestHash := sha256.Sum256(raw)
	compositeKey := CompositeKey(organizationID, scope, key)

	if cached, found, err := load(ctx, db, organizationID, compositeKey, requestHash[:]); err != nil {
		return zero, err
	} else if found {
		response := newResponse()
		if err := decodeResponse(cached, response); err != nil {
			return zero, fmt.Errorf("unmarshal cached response: %w", err)
		}
		return response, nil
	}

	response, err := fn(ctx)
	if err != nil {
		return zero, err
	}
	// 业务写已经提交，它现在是事实。记账（编码或落记录）失败都不能把这次调用
	// 报成失败：调用方会把"已生效"当成"没发生"，同键重提就是第二份事实。
	encoded, err := encodeResponse(response)
	if err != nil {
		slog.Error("idempotency response not encoded after a committed write",
			slog.String("scope", scope), slog.Any("error", err))
		return response, nil
	}
	if err := settle(ctx, db, organizationID, scope, compositeKey, requestHash[:], encoded); err != nil {
		slog.Error("idempotency record not saved after a committed write",
			slog.String("scope", scope), slog.Any("error", err))
	}
	return response, nil
}

// Outcome 是回查到的一次已完成的写。
type Outcome struct {
	Response   *anypb.Any
	RecordedAt time.Time
	ExpiresAt  time.Time
}

// ErrUntypedRecord 表示记录落库于"响应不带类型"的旧格式，回查说不出它是什么消息。
// 用原键重放原写方法仍能拿到缓存的响应。
var ErrUntypedRecord = errors.New("idempotency: record predates typed responses")

// Load 按键回查一次已完成的写。
//
// found=false 表示没有未过期的记录。它**不证明没提交**（见包注释）：
// 调用方应继续按"结局未知"处理，不得据此换键重提。
func Load(ctx context.Context, db *database.DB, organizationID uuid.UUID, scope, key string) (Outcome, bool, error) {
	// 写入口落库前会 trim 键（requireWriteOptions），回查用同一口径。
	key = strings.TrimSpace(key)
	if key == "" {
		return Outcome{}, false, status.Error(codes.InvalidArgument, "idempotency_key is required")
	}
	var outcome Outcome
	found := false
	err := db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		var stored []byte
		err := tx.QueryRowContext(ctx, `
			SELECT response_blob, created_at, expires_at
			  FROM idempotency_keys
			 WHERE key = $1 AND expires_at > now()`, CompositeKey(organizationID, scope, key)).
			Scan(&stored, &outcome.RecordedAt, &outcome.ExpiresAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("load idempotency key: %w", err)
		}
		outcome.Response, err = typedResponse(stored)
		if err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil || !found {
		return Outcome{}, false, err
	}
	return outcome, true, nil
}

// CompositeKey 是记录在库里的主键：组织、scope 与调用方的键合在一起。
func CompositeKey(organizationID uuid.UUID, scope, key string) string {
	return fmt.Sprintf("%s:%s:%s", organizationID, scope, key)
}

func load(ctx context.Context, db *database.DB, organizationID uuid.UUID, key string, requestHash []byte) ([]byte, bool, error) {
	var stored, storedRequest []byte
	err := db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT request_hash, response_blob
			  FROM idempotency_keys
			 WHERE key = $1 AND expires_at > now()`, key).Scan(&storedRequest, &stored)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("load idempotency key: %w", err)
	}
	if !equalBytes(storedRequest, requestHash) {
		return nil, false, status.Error(codes.Aborted,
			"idempotency key was already used with a different request")
	}
	return stored, true, nil
}

// settle 在业务写提交之后落幂等记录。
//
// 用脱离请求取消的上下文：客户端超时最爱落在业务提交之后，跟着取消就会丢记录。
// 返回错误只供调用方记日志，业务已是事实。
func settle(ctx context.Context, db *database.DB, organizationID uuid.UUID, scope, key string, requestHash, response []byte) error {
	settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settleBudget)
	defer cancel()
	var err error
	for attempt := 1; attempt <= settleAttempts; attempt++ {
		if err = save(settleCtx, db, organizationID, scope, key, requestHash, response); err == nil {
			return nil
		}
		if settleCtx.Err() != nil {
			break
		}
		if attempt < settleAttempts {
			time.Sleep(time.Duration(attempt) * 50 * time.Millisecond)
		}
	}
	return err
}

func save(ctx context.Context, db *database.DB, organizationID uuid.UUID, scope, key string, requestHash, response []byte) error {
	err := db.InOrgTx(ctx, organizationID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO idempotency_keys (key, organization_id, scope, request_hash, response_blob, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5, now(), now() + make_interval(secs => $6))
			ON CONFLICT (key) DO NOTHING`,
			key, organizationID, scope, requestHash, response, ttl.Seconds())
		return err
	})
	if err != nil {
		return fmt.Errorf("save idempotency key: %w", err)
	}
	return nil
}

// encodeResponse 把响应连同它的类型一起存：回查时不必再知道 scope 对应哪种消息。
func encodeResponse(response proto.Message) ([]byte, error) {
	wrapped, err := anypb.New(response)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(wrapped)
}

// typedResponse 还原带类型的响应。本次改造之前落的记录是不带类型的裸字节。
func typedResponse(stored []byte) (*anypb.Any, error) {
	var wrapped anypb.Any
	if err := proto.Unmarshal(stored, &wrapped); err == nil && isTyped(&wrapped) {
		return &wrapped, nil
	}
	return nil, ErrUntypedRecord
}

// decodeResponse 解出缓存的响应。旧格式的裸字节在保留期内仍可能被重放，
// 所以认不出类型时按原消息直接解。
func decodeResponse(stored []byte, target proto.Message) error {
	var wrapped anypb.Any
	if err := proto.Unmarshal(stored, &wrapped); err == nil && isTyped(&wrapped) && wrapped.MessageIs(target) {
		return wrapped.UnmarshalTo(target)
	}
	return proto.Unmarshal(stored, target)
}

// isTyped 判断一段字节是不是本次改造后落的 Any。旧记录恰好能解成 Any 时
// type_url 不会带这个前缀，据此区分。
func isTyped(wrapped *anypb.Any) bool {
	return strings.HasPrefix(wrapped.GetTypeUrl(), "type.googleapis.com/")
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
