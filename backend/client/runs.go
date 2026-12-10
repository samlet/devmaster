package devmaster

import (
	"context"
	"strings"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
)

func (c *Client) StartAgentRun(ctx context.Context, workItemID, leaseToken, runKey, command string) (*devv1.AgentRun, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.workItems.StartAgentRun(callCtx, &devv1.StartAgentRunRequest{
		Options:    &devv1.WriteOptions{IdempotencyKey: strings.TrimSpace(runKey)},
		Id:         strings.TrimSpace(workItemID),
		LeaseToken: strings.TrimSpace(leaseToken),
		Command:    command,
	})
	if err != nil {
		return nil, wrapError(err)
	}
	return response.AgentRun, nil
}

func (c *Client) FinishAgentRun(ctx context.Context, runID, status string, exitCode int32, summary string) (*devv1.AgentRun, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.workItems.FinishAgentRun(callCtx, &devv1.FinishAgentRunRequest{
		Options:  &devv1.WriteOptions{IdempotencyKey: "agent-run:" + strings.TrimSpace(runID) + ":finish"},
		Id:       strings.TrimSpace(runID),
		Status:   strings.TrimSpace(status),
		ExitCode: exitCode,
		Summary:  summary,
	})
	if err != nil {
		return nil, wrapError(err)
	}
	return response.AgentRun, nil
}

func (c *Client) ListAgentRuns(ctx context.Context, workItemID string) ([]*devv1.AgentRun, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.workItems.ListAgentRuns(callCtx, &devv1.ListAgentRunsRequest{
		WorkItemId: strings.TrimSpace(workItemID),
	})
	if err != nil {
		return nil, wrapError(err)
	}
	return response.AgentRuns, nil
}
