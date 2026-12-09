// ReleaseWorkflow 是发布审批链：起流程 → 轮询审批 → 打 tag → 存证 → 发布。
//
// 为什么轮询而不是回调：approver 没有通用出站回调；轮询间隔与上限都是
// 输入参数，测试可以缩短到秒级，生产保持 10s/24h 量级。
//
// 为什么存证在发布之前：evidence_ref 是发布记录的一部分，先有证据再有
// PUBLISHED 才说得通；存证失败就停在这里，不产出「发布了但没证据」的记录。
package workflow

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/xiaofeiwu/devmaster/backend/internal/platform/approver"
	"github.com/xiaofeiwu/devmaster/backend/internal/platform/notify"
	versionapp "github.com/xiaofeiwu/devmaster/backend/internal/version/application"
	versiondomain "github.com/xiaofeiwu/devmaster/backend/internal/version/domain"
)

type ReleaseInput struct {
	OrganizationID uuid.UUID     `json:"organization_id"`
	ReleaseID      uuid.UUID     `json:"release_id"`
	VersionID      uuid.UUID     `json:"version_id"`
	SubmittedBy    string        `json:"submitted_by"`
	PollInterval   time.Duration `json:"poll_interval"`
	PollTimeout    time.Duration `json:"poll_timeout"`
	// ReminderAfter 是催办阈值：审批等待超过它就发一次待审批提醒。
	// 0 表示默认 1h；不小于 PollTimeout 时压到 PollTimeout/2。
	ReminderAfter time.Duration `json:"reminder_after"`
}

type ReleaseInfo struct {
	VersionName string `json:"version_name"`
	ProductCode string `json:"product_code"`
	CommitFrom  string `json:"commit_from"`
	CommitTo    string `json:"commit_to"`
	NotesRef    string `json:"notes_ref"`
	ItemCount   int    `json:"item_count"`
}

type ApprovalResult struct {
	Status     string `json:"status"`
	EndResult  string `json:"end_result"`
	ApproverID string `json:"approver_id"`
}

func ReleaseWorkflow(ctx workflow.Context, input ReleaseInput) error {
	options := workflow.ActivityOptions{
		StartToCloseTimeout: 30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    time.Second,
			MaximumAttempts:    3,
			MaximumInterval:    10 * time.Second,
			BackoffCoefficient: 2,
		},
	}
	ctx = workflow.WithActivityOptions(ctx, options)

	var info ReleaseInfo
	if err := workflow.ExecuteActivity(ctx, "CheckReleaseSubmittable", input).Get(ctx, &info); err != nil {
		return err
	}

	var instanceID string
	if err := workflow.ExecuteActivity(ctx, "StartReleaseApproval", input, info).Get(ctx, &instanceID); err != nil {
		return err
	}

	pollInterval := input.PollInterval
	if pollInterval <= 0 {
		pollInterval = 10 * time.Second
	}
	pollTimeout := input.PollTimeout
	if pollTimeout <= 0 {
		pollTimeout = 24 * time.Hour
	}
	// 催办阈值必须小于整体超时，否则提醒永远不会发出来（到点先超时了）。
	reminderAfter := input.ReminderAfter
	if reminderAfter <= 0 {
		reminderAfter = time.Hour
	}
	if reminderAfter >= pollTimeout {
		reminderAfter = pollTimeout / 2
	}
	startedAt := workflow.Now(ctx)
	deadline := startedAt.Add(pollTimeout)
	reminded := false

	var result ApprovalResult
	approved := false
	for !approved {
		if err := workflow.ExecuteActivity(ctx, "PollReleaseApproval", instanceID, input.OrganizationID).Get(ctx, &result); err != nil {
			return err
		}
		switch result.Status {
		case "COMPLETED":
			if result.EndResult != "APPROVED" {
				return failRelease(ctx, input, fmt.Sprintf("approval rejected: %s", result.EndResult))
			}
			if result.ApproverID == "" {
				return failRelease(ctx, input, "approver identity is missing")
			}
			if result.ApproverID == input.SubmittedBy {
				return failRelease(ctx, input, "four-eyes: approver is the submitter")
			}
			approved = true
		case "REJECTED", "FAILED", "CANCELLED":
			return failRelease(ctx, input, "approval "+result.Status)
		default:
			now := workflow.Now(ctx)
			waited := now.Sub(startedAt).Round(time.Minute)
			if now.After(deadline) {
				return failRelease(ctx, input, fmt.Sprintf("approval timed out after %s", waited))
			}
			// 只催一次：反复催办会让审批人对整个通知通道脱敏，比不催更糟。
			if !reminded && now.Sub(startedAt) >= reminderAfter {
				reminded = true
				if err := workflow.ExecuteActivity(ctx, "NotifyApprovalPending",
					input, info, instanceID, waited.String(), reminderAfter.String()).Get(ctx, nil); err != nil {
					// 催办失败不改变审批事实，记一笔继续轮询。
					workflow.GetLogger(ctx).Warn("approval reminder failed", "error", err.Error())
				}
			}
			workflow.Sleep(ctx, pollInterval)
		}
	}

	if err := workflow.ExecuteActivity(ctx, "ApproveRelease", input, result.ApproverID).Get(ctx, nil); err != nil {
		return err
	}
	var tag string
	if err := workflow.ExecuteActivity(ctx, "CreateReleaseTag", info).Get(ctx, &tag); err != nil {
		return err
	}
	if err := workflow.ExecuteActivity(ctx, "MarkReleaseTagged", input, tag).Get(ctx, nil); err != nil {
		return err
	}
	var evidence EvidenceResult
	if err := workflow.ExecuteActivity(ctx, "SealEvidence", input, info, result, tag).Get(ctx, &evidence); err != nil {
		return err
	}
	return workflow.ExecuteActivity(ctx, "PublishRelease", input, evidence.Ref).Get(ctx, nil)
}

func failRelease(ctx workflow.Context, input ReleaseInput, reason string) error {
	// 失败落库是"记录事实"，即使 Activity 失败也要把原因带回调用方。
	_ = workflow.ExecuteActivity(ctx, "FailRelease", input, reason).Get(ctx, nil)
	return fmt.Errorf("release failed: %s", reason)
}

func (a *Activities) workflowActor(input ReleaseInput) versionapp.Actor {
	return versionapp.Actor{Subject: "release-workflow", OrganizationID: input.OrganizationID}
}

func (a *Activities) CheckReleaseSubmittable(ctx context.Context, input ReleaseInput) (ReleaseInfo, error) {
	actor := a.workflowActor(input)
	release, err := a.Versions.GetRelease(ctx, actor, input.ReleaseID)
	if err != nil {
		return ReleaseInfo{}, err
	}
	if release.Status != versiondomain.ReleasePendingApproval {
		return ReleaseInfo{}, fmt.Errorf("release %s is %s, not pending approval", release.ID, release.Status)
	}
	version, err := a.Versions.Get(ctx, actor, input.VersionID)
	if err != nil {
		return ReleaseInfo{}, err
	}
	productCode, err := a.Versions.ProductCode(ctx, actor, version.ProductID)
	if err != nil {
		return ReleaseInfo{}, err
	}
	itemCount, err := a.Versions.ItemCount(ctx, actor, input.VersionID)
	if err != nil {
		return ReleaseInfo{}, err
	}
	return ReleaseInfo{
		VersionName: version.Name,
		ProductCode: productCode,
		CommitFrom:  deref(release.CommitFrom),
		CommitTo:    deref(release.CommitTo),
		NotesRef:    deref(version.NotesRef),
		ItemCount:   itemCount,
	}, nil
}

func (a *Activities) StartReleaseApproval(ctx context.Context, input ReleaseInput, info ReleaseInfo) (string, error) {
	variables := map[string]any{
		"product_code":      info.ProductCode,
		"version":           info.VersionName,
		"tag":               "v" + info.VersionName,
		"commit_from":       info.CommitFrom,
		"commit_to":         info.CommitTo,
		"item_count":        info.ItemCount,
		"release_notes_ref": info.NotesRef,
		"submitted_by":      input.SubmittedBy,
	}
	instanceID, err := a.Approver.StartProcess(ctx, input.OrganizationID,
		input.VersionID.String(), input.ReleaseID.String(), variables)
	if err != nil {
		return "", err
	}
	if _, err := a.Versions.StartApproval(ctx, a.workflowActor(input), input.ReleaseID, instanceID); err != nil {
		return "", err
	}
	return instanceID, nil
}

func (a *Activities) PollReleaseApproval(ctx context.Context, instanceID string, organizationID uuid.UUID) (ApprovalResult, error) {
	instance, err := a.Approver.GetInstance(ctx, organizationID, instanceID)
	if err != nil {
		return ApprovalResult{}, err
	}
	result := ApprovalResult{Status: instance.Status, EndResult: instance.EndResult}
	switch instance.Status {
	case "COMPLETED", "REJECTED", "FAILED", "CANCELLED":
		events, err := a.Approver.Events(ctx, organizationID, instanceID)
		if err != nil {
			return ApprovalResult{}, err
		}
		result.ApproverID = approver.ApproverFromEvents(events)
	}
	return result, nil
}

// NotifyApprovalPending 发一次待审批催办。通知是旁路：未启用时直接返回。
//
// 收件人按「能定向就定向、定向不了就发角色」决定：多个待办人各发一条，
// 由 notify 的 dedupe_key（含收件人）保证重试不重复轰炸。
func (a *Activities) NotifyApprovalPending(ctx context.Context, input ReleaseInput, info ReleaseInfo, instanceID, waited, threshold string) error {
	if a.Notifier == nil {
		return nil
	}
	var firstErr error
	for _, recipientID := range a.approvalRecipients(ctx, instanceID, input.OrganizationID) {
		reminder := notify.ApprovalReminder{
			TenantRef:   input.OrganizationID.String(),
			VersionID:   input.VersionID.String(),
			Version:     info.VersionName,
			Waited:      waited,
			Threshold:   threshold,
			SubmittedBy: input.SubmittedBy,
			RecipientID: recipientID,
		}
		if err := a.Notifier.ReleaseApprovalPending(ctx, reminder); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// approvalRecipients 决定催办发给谁。
//
// 顺序：向 approver 查该实例的待办人 → 逐个解析成主体锚点 →
// 全部解析不出来（或没有待办人、或查询失败）时降级到审批角色。
//
// 为什么降级而不是猜：猜错收件人就是信息泄露；发给角色只是多几个人看到。
func (a *Activities) approvalRecipients(ctx context.Context, instanceID string, organizationID uuid.UUID) []string {
	fallback := []string{approvalRoleRecipient}
	if a.Approver == nil || strings.TrimSpace(instanceID) == "" {
		return fallback
	}
	assignees, err := a.Approver.PendingAssignees(ctx, organizationID, instanceID)
	if err != nil {
		if a.Logger != nil {
			a.Logger.Warn("query pending assignees failed; using approval role",
				slog.String("instance_id", instanceID), slog.String("error", err.Error()))
		}
		return fallback
	}
	if len(assignees) == 0 {
		return fallback
	}
	recipients := make([]string, 0, len(assignees))
	for _, assignee := range assignees {
		if recipient := a.recipientForApprover(ctx, assignee); recipient != "" {
			recipients = append(recipients, recipient)
		}
	}
	if len(recipients) == 0 {
		return fallback
	}
	return recipients
}

// recipientForApprover 把一个待办人解析成收件人。
//
// 先按 approver 用户 id 查，再按 Keycloak sub 查——两种登记方式都支持：
// 有的部署把 approver 的用户绑进目录，有的直接用 OIDC 主体。
// 两条都未命中返回空，调用方据此降级，不猜。
func (a *Activities) recipientForApprover(ctx context.Context, assignee string) string {
	trimmed := strings.TrimSpace(assignee)
	if a.Subjects == nil || trimmed == "" {
		return ""
	}
	for _, sourceSystem := range []string{subjectSourceApprover, subjectSourceKeycloak} {
		// issuer 只对 keycloak 来源有意义:approver 的 id 不在任何 IdP 命名空间里。
		// a.SubjectIssuer 是 devmaster 自己验签用的 issuer——必须与登记时一致,
		// 否则解析不到(不同 realm 的同名 sub 是不同的人)。
		anchorID, found, err := a.Subjects.ResolveSubject(ctx, sourceSystem, a.subjectIssuerFor(sourceSystem), trimmed)
		if err != nil {
			if a.Logger != nil {
				a.Logger.Warn("resolve approver failed",
					slog.String("assignee", trimmed), slog.String("source", sourceSystem),
					slog.String("error", err.Error()))
			}
			return ""
		}
		if found {
			return userRecipientPrefix + anchorID
		}
	}
	return ""
}

// recipientFor 把 devmaster 的用户标识解析成 notify 收件人。
//
// 返回空串表示「解析不出来」——由 notify 客户端落到配置的团队收件箱。
// 这里刻意不返回 role 兜底：发布成功/失败是给提交人看的结果通知，
// 发给全体审批角色反而制造噪音；催办才需要发给角色。
func (a *Activities) recipientFor(ctx context.Context, subject string) string {
	trimmed := strings.TrimSpace(subject)
	if a.Subjects == nil || trimmed == "" {
		return ""
	}
	anchorID, found, err := a.Subjects.ResolveSubject(ctx, subjectSourceKeycloak,
		a.subjectIssuerFor(subjectSourceKeycloak), trimmed)
	if err != nil {
		// 主体目录故障不影响通知本身：降级到团队收件箱并留痕。
		if a.Logger != nil {
			a.Logger.Warn("subject resolve failed; using team inbox",
				slog.String("subject", trimmed), slog.String("error", err.Error()))
		}
		return ""
	}
	if !found {
		return ""
	}
	return userRecipientPrefix + anchorID
}

func (a *Activities) ApproveRelease(ctx context.Context, input ReleaseInput, approverID string) error {
	_, err := a.Versions.Approve(ctx, a.workflowActor(input), input.ReleaseID, approverID)
	return err
}

func (a *Activities) CreateReleaseTag(ctx context.Context, info ReleaseInfo) (string, error) {
	tag := "v" + info.VersionName
	target := info.CommitTo
	if target == "" {
		return "", fmt.Errorf("commit_to is empty; cannot create tag")
	}
	if err := a.Gitea.EnsureTag(ctx, tag, target, "devmaster release "+info.VersionName); err != nil {
		return "", err
	}
	return tag, nil
}

func (a *Activities) MarkReleaseTagged(ctx context.Context, input ReleaseInput, tag string) error {
	_, err := a.Versions.MarkTagged(ctx, a.workflowActor(input), input.ReleaseID, tag)
	return err
}

// PublishRelease 落 PUBLISHED 并写 evidence_ref（artifact 固定版本引用）。
// 存证未接入时 evidenceRef 是发布说明引用——这是显式降级，不是默认路径。
func (a *Activities) PublishRelease(ctx context.Context, input ReleaseInput, evidenceRef string) error {
	_, err := a.Versions.Publish(ctx, a.workflowActor(input), input.ReleaseID, evidenceRef)
	if err == nil && a.Notifier != nil {
		version, getErr := a.Versions.Get(ctx, a.workflowActor(input), input.VersionID)
		release, releaseErr := a.Versions.GetRelease(ctx, a.workflowActor(input), input.ReleaseID)
		if getErr == nil && releaseErr == nil {
			tag := ""
			if release.Tag != nil {
				tag = *release.Tag
			}
			target := notify.Target{
				TenantRef:   input.OrganizationID.String(),
				VersionID:   input.VersionID.String(),
				Version:     version.Name,
				RecipientID: a.recipientFor(ctx, input.SubmittedBy),
			}
			if notifyErr := a.Notifier.ReleasePublished(ctx, target, tag); notifyErr != nil && a.Logger != nil {
				a.Logger.Warn("release published notification failed", "error", notifyErr)
			}
		}
	}
	return err
}

func (a *Activities) FailRelease(ctx context.Context, input ReleaseInput, reason string) error {
	_, err := a.Versions.Fail(ctx, a.workflowActor(input), input.ReleaseID, reason)
	if err == nil && a.Notifier != nil {
		// 通知是旁路：失败只记日志，不改发布结果。
		if version, getErr := a.Versions.Get(ctx, a.workflowActor(input), input.VersionID); getErr == nil {
			target := notify.Target{
				TenantRef:   input.OrganizationID.String(),
				VersionID:   input.VersionID.String(),
				Version:     version.Name,
				RecipientID: a.recipientFor(ctx, input.SubmittedBy),
			}
			if notifyErr := a.Notifier.ReleaseFailed(ctx, target, reason); notifyErr != nil && a.Logger != nil {
				a.Logger.Warn("release failure notification failed", "error", notifyErr)
			}
		}
	}
	return err
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
