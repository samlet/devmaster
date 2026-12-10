package domain

import (
	"time"

	"github.com/google/uuid"
)

type AgentRunStatus string

const (
	AgentRunRunning   AgentRunStatus = "RUNNING"
	AgentRunSucceeded AgentRunStatus = "SUCCEEDED"
	AgentRunFailed    AgentRunStatus = "FAILED"
	AgentRunAbandoned AgentRunStatus = "ABANDONED"
)

// AgentRun 是一次 agent 执行。评论/工时的 [agent-run:<id>] 指向它。
type AgentRun struct {
	ID             uuid.UUID
	OrganizationID uuid.UUID
	WorkItemID     uuid.UUID
	AgentIssuer    string
	AgentSubject   string
	Status         AgentRunStatus
	RunKey         string
	Command        string
	ExitCode       *int
	Summary        *string
	StartedAt      time.Time
	FinishedAt     *time.Time
}
