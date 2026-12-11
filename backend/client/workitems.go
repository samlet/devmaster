package devmaster

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
	workitemdomain "github.com/xiaofeiwu/devmaster/backend/internal/workitem/domain"
)

type ListOptions struct {
	ProductID      string
	Statuses       []string
	AssigneeID     string
	AssigneeIssuer string
	Query          string
	OnlyMine       bool
	PageSize       int32
	PageToken      string
}

func (c *Client) ListWorkItems(ctx context.Context, opts ListOptions) (*devv1.ListWorkItemsResponse, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	request := &devv1.ListWorkItemsRequest{
		ProductId:      strings.TrimSpace(opts.ProductID),
		AssigneeId:     strings.TrimSpace(opts.AssigneeID),
		AssigneeIssuer: strings.TrimSpace(opts.AssigneeIssuer),
		Query:          strings.TrimSpace(opts.Query),
		OnlyMine:       opts.OnlyMine,
		Page:           &devv1.PageRequest{PageSize: opts.PageSize, PageToken: opts.PageToken},
	}
	for _, raw := range opts.Statuses {
		status, parseErr := ParseStatus(raw)
		if parseErr != nil {
			return nil, parseErr
		}
		request.Statuses = append(request.Statuses, status)
	}
	response, err := c.workItems.ListWorkItems(callCtx, request)
	if err != nil {
		return nil, wrapError(err)
	}
	return response, nil
}

func (c *Client) GetWorkItem(ctx context.Context, idOrKey string) (*devv1.WorkItem, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	raw := strings.TrimSpace(idOrKey)
	if raw == "" {
		return nil, fmt.Errorf("devmaster: work item id/key is required")
	}
	if _, parseErr := uuid.Parse(raw); parseErr == nil {
		response, err := c.workItems.GetWorkItem(callCtx, &devv1.GetWorkItemRequest{Id: raw})
		if err != nil {
			return nil, wrapError(err)
		}
		return response.WorkItem, nil
	}
	response, err := c.workItems.GetWorkItem(callCtx, &devv1.GetWorkItemRequest{Key: raw})
	if err != nil {
		return nil, wrapError(err)
	}
	return response.WorkItem, nil
}

type CreateInput struct {
	ProductID      string
	Type           string
	Title          string
	DescriptionMD  string
	Priority       string
	AssigneeID     string
	AssigneeIssuer string
}

func (c *Client) CreateWorkItem(ctx context.Context, input CreateInput, idempotencyKey string) (*devv1.WorkItem, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	itemType, err := parseType(input.Type)
	if err != nil {
		return nil, err
	}
	priority, err := parsePriority(input.Priority)
	if err != nil {
		return nil, err
	}
	request := &devv1.CreateWorkItemRequest{
		Options:       &devv1.WriteOptions{IdempotencyKey: strings.TrimSpace(idempotencyKey)},
		ProductId:     strings.TrimSpace(input.ProductID),
		Type:          itemType,
		Title:         strings.TrimSpace(input.Title),
		DescriptionMd: input.DescriptionMD,
		Priority:      priority,
		AssigneeId:    strings.TrimSpace(input.AssigneeID),
	}
	if input.AssigneeIssuer != "" {
		// CreateWorkItem 没有 assignee_issuer 字段；先建再分配。
		request.AssigneeId = ""
	}
	response, err := c.workItems.CreateWorkItem(callCtx, request)
	if err != nil {
		return nil, wrapError(err)
	}
	item := response.WorkItem
	if input.AssigneeIssuer != "" && input.AssigneeID != "" {
		return c.AssignWorkItem(ctx, item.Id, input.AssigneeID, input.AssigneeIssuer,
			int64(item.Version), idempotencyKey+":assign")
	}
	return item, nil
}

func (c *Client) AssignWorkItem(ctx context.Context, id, assigneeID, assigneeIssuer string,
	expectedVersion int64, idempotencyKey string) (*devv1.WorkItem, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	request := &devv1.AssignWorkItemRequest{
		Options: &devv1.WriteOptions{
			IdempotencyKey:  strings.TrimSpace(idempotencyKey),
			ExpectedVersion: expectedVersion,
		},
		Id: strings.TrimSpace(id),
	}
	if assigneeID != "" {
		request.AssigneeId = &assigneeID
	}
	if assigneeIssuer != "" {
		request.AssigneeIssuer = &assigneeIssuer
	}
	response, err := c.workItems.AssignWorkItem(callCtx, request)
	if err != nil {
		return nil, wrapError(err)
	}
	return response.WorkItem, nil
}

func (c *Client) TransitionWorkItem(ctx context.Context, id, to, comment string,
	expectedVersion int64, idempotencyKey string) (*devv1.WorkItem, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	status, err := ParseStatus(to)
	if err != nil {
		return nil, err
	}
	response, err := c.workItems.TransitionWorkItem(callCtx, &devv1.TransitionWorkItemRequest{
		Options: &devv1.WriteOptions{
			IdempotencyKey:  strings.TrimSpace(idempotencyKey),
			ExpectedVersion: expectedVersion,
		},
		Id:      strings.TrimSpace(id),
		To:      status,
		Comment: comment,
	})
	if err != nil {
		return nil, wrapError(err)
	}
	return response.WorkItem, nil
}

func (c *Client) AddComment(ctx context.Context, workItemID, body, agentRunID, idempotencyKey string) (*devv1.Comment, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.workItems.AddComment(callCtx, &devv1.AddCommentRequest{
		Options:    &devv1.WriteOptions{IdempotencyKey: strings.TrimSpace(idempotencyKey)},
		WorkItemId: strings.TrimSpace(workItemID),
		BodyMd:     body,
		AgentRunId: strings.TrimSpace(agentRunID),
	})
	if err != nil {
		return nil, wrapError(err)
	}
	return response.Comment, nil
}

func (c *Client) ListComments(ctx context.Context, workItemID string) ([]*devv1.Comment, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.workItems.ListComments(callCtx, &devv1.ListCommentsRequest{
		WorkItemId: strings.TrimSpace(workItemID),
	})
	if err != nil {
		return nil, wrapError(err)
	}
	return response.Comments, nil
}

func (c *Client) LogWork(ctx context.Context, workItemID string, minutes int32, workDate, note,
	agentRunID, idempotencyKey string) (*devv1.WorkLog, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.workLogs.LogWork(callCtx, &devv1.LogWorkRequest{
		Options:    &devv1.WriteOptions{IdempotencyKey: strings.TrimSpace(idempotencyKey)},
		WorkItemId: strings.TrimSpace(workItemID),
		Minutes:    minutes,
		WorkDate:   workDate,
		Note:       note,
		AgentRunId: strings.TrimSpace(agentRunID),
	})
	if err != nil {
		return nil, wrapError(err)
	}
	return response.WorkLog, nil
}

func ParseStatus(raw string) (devv1.WorkItemStatus, error) {
	value, ok := devv1.WorkItemStatus_value["WORK_ITEM_STATUS_"+strings.ToUpper(strings.TrimSpace(raw))]
	if !ok {
		return devv1.WorkItemStatus_WORK_ITEM_STATUS_UNSPECIFIED,
			fmt.Errorf("devmaster: unknown work item status %q", raw)
	}
	return devv1.WorkItemStatus(value), nil
}

func parseType(raw string) (devv1.WorkItemType, error) {
	value, ok := devv1.WorkItemType_value["WORK_ITEM_TYPE_"+strings.ToUpper(strings.TrimSpace(raw))]
	if !ok {
		return devv1.WorkItemType_WORK_ITEM_TYPE_UNSPECIFIED,
			fmt.Errorf("devmaster: unknown work item type %q", raw)
	}
	return devv1.WorkItemType(value), nil
}

func parsePriority(raw string) (devv1.Priority, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return devv1.Priority_PRIORITY_P2, nil
	}
	if len(raw) == 1 && raw[0] >= '0' && raw[0] <= '3' {
		raw = "P" + raw
	}
	value, ok := devv1.Priority_value["PRIORITY_"+strings.ToUpper(raw)]
	if !ok {
		return devv1.Priority_PRIORITY_UNSPECIFIED,
			fmt.Errorf("devmaster: unknown priority %q", raw)
	}
	return devv1.Priority(value), nil
}

// WorkItemTypeProto 把领域类型映射成 proto 枚举；未知值返回 UNSPECIFIED。
func WorkItemTypeProto(itemType workitemdomain.Type) devv1.WorkItemType {
	switch itemType {
	case workitemdomain.TypeEpic:
		return devv1.WorkItemType_WORK_ITEM_TYPE_EPIC
	case workitemdomain.TypeStory:
		return devv1.WorkItemType_WORK_ITEM_TYPE_STORY
	case workitemdomain.TypeTask:
		return devv1.WorkItemType_WORK_ITEM_TYPE_TASK
	case workitemdomain.TypeBug:
		return devv1.WorkItemType_WORK_ITEM_TYPE_BUG
	case workitemdomain.TypeSubtask:
		return devv1.WorkItemType_WORK_ITEM_TYPE_SUBTASK
	}
	return devv1.WorkItemType_WORK_ITEM_TYPE_UNSPECIFIED
}

// PriorityProto 把 0..3 映射成 P0..P3；越界返回 UNSPECIFIED。
func PriorityProto(priority int) devv1.Priority {
	if priority < 0 || priority > 3 {
		return devv1.Priority_PRIORITY_UNSPECIFIED
	}
	return devv1.Priority(devv1.Priority_PRIORITY_P0 + devv1.Priority(priority))
}

// SeverityProto 把领域严重度映射成 proto 枚举；未知值返回 UNSPECIFIED。
func SeverityProto(severity workitemdomain.Severity) devv1.Severity {
	switch severity {
	case workitemdomain.SeverityBlocker:
		return devv1.Severity_SEVERITY_BLOCKER
	case workitemdomain.SeverityCritical:
		return devv1.Severity_SEVERITY_CRITICAL
	case workitemdomain.SeverityMajor:
		return devv1.Severity_SEVERITY_MAJOR
	case workitemdomain.SeverityMinor:
		return devv1.Severity_SEVERITY_MINOR
	case workitemdomain.SeverityTrivial:
		return devv1.Severity_SEVERITY_TRIVIAL
	}
	return devv1.Severity_SEVERITY_UNSPECIFIED
}
