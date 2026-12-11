package grpc

import (
	"context"
	"log/slog"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/auth"
	reportapp "github.com/xiaofeiwu/devmaster/backend/internal/report/application"
)

// EngineeringSceneService 是 Business Graph Gateway 的只读场景面。
//
// 调用方转发其登录人员令牌，鉴权由拦截器完成（组织成员关系逐请求复核）；
// "网关会话不能调业务读写 RPC"由按客户端的方法白名单保证，不在这里。
type EngineeringSceneService struct {
	devv1.UnimplementedEngineeringSceneServiceServer
	service *reportapp.Service
	logger  *slog.Logger
}

func NewEngineeringSceneService(service *reportapp.Service, logger *slog.Logger) *EngineeringSceneService {
	return &EngineeringSceneService{service: service, logger: logger}
}

func (s *EngineeringSceneService) GetProjectEngineering(ctx context.Context, req *devv1.GetProjectEngineeringRequest) (*devv1.GetProjectEngineeringResponse, error) {
	principal, ok := auth.PrincipalFrom(ctx)
	if !ok {
		return nil, status.Error(codes.Unauthenticated, "no authenticated principal in context")
	}
	engineering, err := s.service.ProjectEngineering(ctx, reportapp.Actor{
		Subject: principal.Subject, OrganizationID: principal.OrganizationID,
	}, req.GetProjectCode())
	if err != nil {
		return nil, appError(s.logger, err)
	}
	response := &devv1.GetProjectEngineeringResponse{
		ProjectCode:        engineering.ProjectCode,
		ObservedAt:         timestamppb.Now(),
		ItemTotal:          int32(engineering.ItemsTotal),
		WorkLogEntries:     int32(engineering.WorkLogEntries),
		WorkLogMinutes:     engineering.WorkLogMinutes,
		ItemsByStatus:      countList(engineering.ItemsByStatus),
		ItemsByType:        countList(engineering.ItemsByType),
		OpenBugsBySeverity: countList(engineering.OpenBugsBySeverity),
		WorkLogsByProduct:  minutesList(engineering.WorkLogsByProduct),
		WorkLogsByGrade:    minutesList(engineering.WorkLogsByGrade),
	}
	return response, nil
}

func countList(items []reportapp.Count) []*devv1.EngineeringCount {
	out := make([]*devv1.EngineeringCount, 0, len(items))
	for _, item := range items {
		out = append(out, &devv1.EngineeringCount{Key: item.Key, Count: int32(item.Count)})
	}
	return out
}

func minutesList(items []reportapp.Minutes) []*devv1.EngineeringMinutes {
	out := make([]*devv1.EngineeringMinutes, 0, len(items))
	for _, item := range items {
		out = append(out, &devv1.EngineeringMinutes{Key: item.Key, Entries: int32(item.Entries), Minutes: item.Minutes})
	}
	return out
}
