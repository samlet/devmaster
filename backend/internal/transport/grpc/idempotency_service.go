package grpc

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/auth"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/database"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/idempotency"
)

// IdempotencyService 按键回查一次写的结局，给 pump 这类提交泵做 UNKNOWN 的收敛出口。
type IdempotencyService struct {
	devv1.UnimplementedIdempotencyServiceServer
	db     *database.DB
	logger *slog.Logger
}

func NewIdempotencyService(db *database.DB, logger *slog.Logger) *IdempotencyService {
	return &IdempotencyService{db: db, logger: logger}
}

func (s *IdempotencyService) GetWriteOutcome(ctx context.Context, req *devv1.GetWriteOutcomeRequest) (*devv1.GetWriteOutcomeResponse, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "no authenticated principal in context")
	}
	scope := strings.TrimSpace(req.GetScope())
	key := strings.TrimSpace(req.GetIdempotencyKey())
	if scope == "" || key == "" {
		return nil, status.Error(codes.InvalidArgument, "scope and idempotency_key are required")
	}
	outcome, found, err := idempotency.Load(ctx, s.db, principal.OrganizationID, scope, key)
	if errors.Is(err, idempotency.ErrUntypedRecord) {
		// 旧格式记录：说不出缓存的是哪种消息。收敛出口是原键重放原写方法。
		return nil, status.Error(codes.FailedPrecondition,
			"recorded response has no type (written before typed records); replay the original write with the same key")
	}
	if err != nil {
		if status.Code(err) == codes.InvalidArgument {
			return nil, err
		}
		return nil, appError(s.logger, err)
	}
	if !found {
		// "没查到"不是"没提交"：记录在业务写提交之后才落，且保留 7 天。
		return nil, status.Error(codes.NotFound, "no recorded write for this idempotency key (absence does not prove it did not happen)")
	}
	return &devv1.GetWriteOutcomeResponse{
		Scope:          scope,
		IdempotencyKey: key,
		Response:       outcome.Response,
		RecordedAt:     timestamppb.New(outcome.RecordedAt),
		ExpiresAt:      timestamppb.New(outcome.ExpiresAt),
	}, nil
}
