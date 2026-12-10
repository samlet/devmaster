// devmaster-agent-runner 是 POC-2 的参考 agent 执行器。
//
// 它只做一条最小闭环：
//
//	List(only_mine, TODO/OPEN) -> Claim(lease) -> 执行命令 -> 评论/工时 -> IN_REVIEW
//
// 它不是生产 agent 运行时：命令在本地 shell 里执行，没有沙箱、没有工具权限系统。
// 生产应把“执行”替换成受控工具，并保留同样的 claim/心跳/审计边界。
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "agent-runner failed: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	address := flag.String("server", "127.0.0.1:50091", "devmaster gRPC address")
	command := flag.String("command", "", "shell command to execute for the claimed task")
	allowShell := flag.Bool("allow-shell", false, "allow sh -c; production should run a sandboxed tool instead")
	itemID := flag.String("item", "", "specific work item UUID (default: first assigned TODO/OPEN)")
	leaseSeconds := flag.Int("lease", 120, "claim lease seconds")
	renewEvery := flag.Duration("renew", 30*time.Second, "heartbeat interval")
	runKeyFlag := flag.String("run-key", "", "stable idempotency key; default hash(item, command)")
	newRun := flag.Bool("new-run", false, "force a new run even for the same item/command")
	timeout := flag.Duration("timeout", 5*time.Minute, "command timeout")
	noLogWork := flag.Bool("no-worklog", false, "do not record work log")
	flag.Parse()
	if strings.TrimSpace(*command) == "" {
		return errors.New("-command is required")
	}
	if !*allowShell {
		return errors.New("-allow-shell is required for the reference shell runner; production should run a sandboxed tool")
	}
	token := strings.TrimSpace(os.Getenv("DEVMASTER_AGENT_TOKEN"))
	if token == "" {
		return errors.New("DEVMASTER_AGENT_TOKEN is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout+2*time.Minute)
	defer cancel()
	conn, err := grpc.NewClient(*address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer conn.Close()
	authCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	workItems := devv1.NewWorkItemServiceClient(conn)
	workLogs := devv1.NewWorkLogServiceClient(conn)

	item, err := pickItem(authCtx, workItems, *itemID)
	if err != nil {
		return err
	}
	runKey := strings.TrimSpace(*runKeyFlag)
	if runKey == "" {
		sum := sha256.Sum256([]byte(item.Id + "\x00" + *command))
		runKey = "agent-run:" + hex.EncodeToString(sum[:8])
	}
	if *newRun {
		runKey += ":" + newRunID()
	}
	fmt.Printf("agent run key=%s: item=%s key=%s status=%s\n", runKey, item.Id, item.Key, item.Status)

	claim, err := workItems.ClaimWorkItem(authCtx, &devv1.ClaimWorkItemRequest{
		Id: item.Id, LeaseSeconds: int32(*leaseSeconds),
	})
	if err != nil {
		return fmt.Errorf("claim: %w", err)
	}
	current := claim.WorkItem
	fmt.Printf("claimed lease=%s expires=%s\n", claim.LeaseToken, claim.ExpiresAt.AsTime().Format(time.RFC3339))
	startedRun, err := workItems.StartAgentRun(authCtx, &devv1.StartAgentRunRequest{
		Options:    &devv1.WriteOptions{IdempotencyKey: runKey},
		Id:         current.Id,
		LeaseToken: claim.LeaseToken,
		Command:    *command,
	})
	if err != nil {
		return fmt.Errorf("start run: %w", err)
	}
	runID := startedRun.AgentRun.Id
	fmt.Printf("run ledger=%s\n", runID)

	finished := false
	released := false
	defer func() {
		if !finished {
			_, _ = workItems.FinishAgentRun(authCtx, &devv1.FinishAgentRunRequest{
				Options: &devv1.WriteOptions{IdempotencyKey: "agent-run:" + runID + ":finish-failed"},
				Id:      runID, Status: "FAILED", ExitCode: 1, Summary: "runner aborted",
			})
		}
		if !released {
			_, _ = workItems.ReleaseClaim(authCtx, &devv1.ReleaseClaimRequest{
				Id: current.Id, LeaseToken: claim.LeaseToken,
			})
		}
	}()

	heartbeatCtx, stopHeartbeat := context.WithCancel(authCtx)
	defer stopHeartbeat()
	go heartbeat(heartbeatCtx, workItems, current.Id, claim.LeaseToken, *renewEvery, *leaseSeconds)

	started := time.Now()
	output, runErr := runCommand(ctx, *command, *timeout)
	elapsed := time.Since(started)
	summary := strings.TrimSpace(string(output))
	if len(summary) > 6000 {
		summary = summary[:6000] + "\n…(truncated)"
	}
	comment := fmt.Sprintf("[agent-run:%s] command=%q duration=%s\n%s", runID, *command, elapsed.Round(time.Second), summary)
	if runErr != nil {
		comment += "\nfailed: " + runErr.Error()
	}

	if _, err := workItems.AddComment(authCtx, &devv1.AddCommentRequest{
		Options:    &devv1.WriteOptions{IdempotencyKey: "agent-run:" + runID + ":comment"},
		WorkItemId: current.Id,
		BodyMd:     comment,
		AgentRunId: runID,
	}); err != nil {
		return fmt.Errorf("comment: %w", err)
	}
	if !*noLogWork && elapsed >= time.Minute {
		minutes := int32(elapsed / time.Minute)
		if minutes > 1440 {
			minutes = 1440
		}
		_, err := workLogs.LogWork(authCtx, &devv1.LogWorkRequest{
			Options:    &devv1.WriteOptions{IdempotencyKey: "agent-run:" + runID + ":worklog"},
			WorkItemId: current.Id,
			AgentRunId: runID,
			Minutes:    minutes,
			WorkDate:   time.Now().UTC().Format("2006-01-02"),
			Note:       fmt.Sprintf("[agent-run:%s] %s", runID, firstLine(summary)),
		})
		if err != nil {
			return fmt.Errorf("worklog: %w", err)
		}
	}

	if runErr != nil {
		exitCode := 1
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		}
		_, _ = workItems.FinishAgentRun(authCtx, &devv1.FinishAgentRunRequest{
			Options: &devv1.WriteOptions{IdempotencyKey: "agent-run:" + runID + ":finish"},
			Id:      runID, Status: "FAILED", ExitCode: int32(exitCode), Summary: firstLine(summary),
		})
		finished = true
		_, _ = workItems.ReleaseClaim(authCtx, &devv1.ReleaseClaimRequest{
			Id: current.Id, LeaseToken: claim.LeaseToken,
		})
		released = true
		return fmt.Errorf("command failed: %w", runErr)
	}

	if current.Status != devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_PROGRESS &&
		current.Status != devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_REVIEW {
		current, err = transition(authCtx, workItems, current, devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_PROGRESS, runID)
		if err != nil {
			return err
		}
	}
	if current.Status != devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_REVIEW {
		current, err = transition(authCtx, workItems, current, devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_REVIEW, runID)
		if err != nil {
			return err
		}
	}
	if _, err := workItems.FinishAgentRun(authCtx, &devv1.FinishAgentRunRequest{
		Options: &devv1.WriteOptions{IdempotencyKey: "agent-run:" + runID + ":finish"},
		Id:      runID, Status: "SUCCEEDED", ExitCode: 0, Summary: firstLine(summary),
	}); err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	finished = true
	_, _ = workItems.ReleaseClaim(authCtx, &devv1.ReleaseClaimRequest{
		Id: current.Id, LeaseToken: claim.LeaseToken,
	})
	released = true
	fmt.Printf("done: item=%s status=%s run=%s\n", current.Key, current.Status, runID)
	return nil
}

func pickItem(ctx context.Context, client devv1.WorkItemServiceClient, id string) (*devv1.WorkItem, error) {
	if strings.TrimSpace(id) != "" {
		resp, err := client.GetWorkItem(ctx, &devv1.GetWorkItemRequest{Id: strings.TrimSpace(id)})
		if err != nil {
			return nil, err
		}
		return resp.WorkItem, nil
	}
	resp, err := client.ListWorkItems(ctx, &devv1.ListWorkItemsRequest{
		OnlyMine: true,
		Statuses: []devv1.WorkItemStatus{
			devv1.WorkItemStatus_WORK_ITEM_STATUS_TODO,
			devv1.WorkItemStatus_WORK_ITEM_STATUS_OPEN,
		},
		Page: &devv1.PageRequest{PageSize: 10},
	})
	if err != nil {
		return nil, err
	}
	if len(resp.WorkItems) == 0 {
		return nil, errors.New("no assigned TODO/OPEN work item")
	}
	return resp.WorkItems[0], nil
}

func heartbeat(ctx context.Context, client devv1.WorkItemServiceClient,
	itemID, token string, every time.Duration, leaseSeconds int) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			renewCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := client.RenewClaim(renewCtx, &devv1.RenewClaimRequest{
				Id: itemID, LeaseToken: token, LeaseSeconds: int32(leaseSeconds),
			})
			cancel()
			if err != nil {
				fmt.Fprintf(os.Stderr, "heartbeat failed: %v\n", err)
				return
			}
		}
	}
}

func transition(ctx context.Context, client devv1.WorkItemServiceClient,
	item *devv1.WorkItem, to devv1.WorkItemStatus, runID string) (*devv1.WorkItem, error) {
	resp, err := client.TransitionWorkItem(ctx, &devv1.TransitionWorkItemRequest{
		Options: &devv1.WriteOptions{
			IdempotencyKey:  fmt.Sprintf("agent-run:%s:%s", runID, strings.ToLower(to.String())),
			ExpectedVersion: int64(item.Version),
		},
		Id: item.Id,
		To: to,
	})
	if err != nil {
		return nil, fmt.Errorf("transition to %s: %w", to, err)
	}
	return resp.WorkItem, nil
}

func runCommand(ctx context.Context, command string, timeout time.Duration) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "sh", "-c", command)
	// 只透传最小环境，避免把 agent token 或生产凭据泄漏给子进程。
	cmd.Env = safeEnv()
	return cmd.CombinedOutput()
}

func safeEnv() []string {
	names := []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL", "SHELL"}
	env := make([]string, 0, len(names))
	for _, name := range names {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return env
}

func newRunID() string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(raw[:])
}

func firstLine(value string) string {
	if index := strings.IndexByte(value, '\n'); index >= 0 {
		return value[:index]
	}
	return value
}
