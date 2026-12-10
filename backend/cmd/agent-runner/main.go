// devmaster-agent-runner 是 POC-2 的参考 agent 执行器，使用 Go SDK。
//
// 它只做一条最小闭环：
//
//	List(only_mine, TODO/OPEN) -> Claim(lease) -> StartRun -> 执行命令
//	-> 评论/工时 -> IN_PROGRESS -> IN_REVIEW -> FinishRun -> Release
//
// 它不是生产 agent 运行时：命令在本地 shell 里执行，没有沙箱、没有工具权限系统。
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

	devmaster "github.com/xiaofeiwu/devmaster/backend/client"
	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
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
	itemArg := flag.String("item", "", "specific work item UUID/KEY (default: first assigned TODO/OPEN)")
	leaseSeconds := flag.Int("lease", 120, "claim lease seconds")
	renewEvery := flag.Duration("renew", 30*time.Second, "heartbeat interval")
	timeout := flag.Duration("timeout", 5*time.Minute, "command timeout")
	runKeyFlag := flag.String("run-key", "", "stable idempotency key")
	newRun := flag.Bool("new-run", false, "force a new run even for the same item/command")
	noLogWork := flag.Bool("no-worklog", false, "do not record work log")
	allowShell := flag.Bool("allow-shell", false, "allow sh -c; production should use a sandboxed tool")
	flag.Parse()
	if strings.TrimSpace(*command) == "" {
		return errors.New("-command is required")
	}
	if !*allowShell {
		return errors.New("-allow-shell is required for the reference shell runner")
	}
	token := strings.TrimSpace(os.Getenv("DEVMASTER_AGENT_TOKEN"))
	if token == "" {
		return errors.New("DEVMASTER_AGENT_TOKEN is required")
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout+2*time.Minute)
	defer cancel()
	client, err := devmaster.New(devmaster.Config{
		Address: *address, TokenSource: devmaster.StaticToken(token),
	})
	if err != nil {
		return err
	}
	defer client.Close()

	item, err := pickItem(ctx, client, *itemArg)
	if err != nil {
		return err
	}
	runKey := strings.TrimSpace(*runKeyFlag)
	if runKey == "" {
		sum := sha256.Sum256([]byte(item.Id + "\x00" + *command))
		runKey = "agent-run:" + hex.EncodeToString(sum[:8])
	}
	if *newRun {
		runKey += ":" + randomSuffix()
	}

	claim, err := client.ClaimWorkItem(ctx, item.Id, int32(*leaseSeconds))
	if err != nil {
		return fmt.Errorf("claim: %w", err)
	}
	fmt.Printf("claimed item=%s lease=%s expires=%s\n", item.Key, claim.LeaseToken, claim.ExpiresAt)
	run, err := client.StartAgentRun(ctx, item.Id, claim.LeaseToken, runKey, *command)
	if err != nil {
		_ = client.ReleaseClaim(ctx, item.Id, claim.LeaseToken)
		return fmt.Errorf("start run: %w", err)
	}
	fmt.Printf("run=%s key=%s\n", run.Id, runKey)

	released := false
	finished := false
	defer func() {
		if !finished {
			_, _ = client.FinishAgentRun(ctx, run.Id, "FAILED", 1, "runner aborted")
		}
		if !released {
			_ = client.ReleaseClaim(ctx, item.Id, claim.LeaseToken)
		}
	}()

	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	defer stopHeartbeat()
	go heartbeat(heartbeatCtx, client, item.Id, claim.LeaseToken, *renewEvery, *leaseSeconds)

	started := time.Now()
	output, runErr := runCommand(ctx, *command, *timeout)
	elapsed := time.Since(started)
	summary := strings.TrimSpace(string(output))
	if len(summary) > 6000 {
		summary = summary[:6000] + "\n…(truncated)"
	}
	comment := fmt.Sprintf("[agent-run:%s] command=%q duration=%s\n%s", run.Id,
		*command, elapsed.Round(time.Second), summary)
	if runErr != nil {
		comment += "\nfailed: " + runErr.Error()
	}
	if _, err := client.AddComment(ctx, item.Id, comment, run.Id, runKey+":comment"); err != nil {
		return fmt.Errorf("comment: %w", err)
	}
	if !*noLogWork && elapsed >= time.Minute {
		minutes := int32(elapsed / time.Minute)
		if minutes > 1440 {
			minutes = 1440
		}
		if _, err := client.LogWork(ctx, item.Id, minutes, time.Now().UTC().Format("2006-01-02"),
			fmt.Sprintf("[agent-run:%s] %s", run.Id, firstLine(summary)), run.Id, runKey+":worklog"); err != nil {
			return fmt.Errorf("worklog: %w", err)
		}
	}

	if runErr != nil {
		exitCode := int32(1)
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = int32(exitErr.ExitCode())
		}
		_, _ = client.FinishAgentRun(ctx, run.Id, "FAILED", exitCode, firstLine(summary))
		finished = true
		_ = client.ReleaseClaim(ctx, item.Id, claim.LeaseToken)
		released = true
		return fmt.Errorf("command failed: %w", runErr)
	}

	current := claim.WorkItem
	if current.Status != devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_PROGRESS && current.Status != devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_REVIEW {
		current, err = client.TransitionWorkItem(ctx, current.Id, "IN_PROGRESS", "", int64(current.Version), runKey+":in-progress")
		if err != nil {
			return err
		}
	}
	if current.Status != devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_REVIEW {
		current, err = client.TransitionWorkItem(ctx, current.Id, "IN_REVIEW", "", int64(current.Version), runKey+":in-review")
		if err != nil {
			return err
		}
	}
	if _, err := client.FinishAgentRun(ctx, run.Id, "SUCCEEDED", 0, firstLine(summary)); err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	finished = true
	_ = client.ReleaseClaim(ctx, item.Id, claim.LeaseToken)
	released = true
	fmt.Printf("done: item=%s status=%s run=%s\n", current.Key, current.Status, run.Id)
	return nil
}

func pickItem(ctx context.Context, client *devmaster.Client, idOrKey string) (*WorkItem, error) {
	if strings.TrimSpace(idOrKey) != "" {
		item, err := client.GetWorkItem(ctx, idOrKey)
		if err != nil {
			return nil, err
		}
		return &WorkItem{Id: item.Id, Key: item.Key}, nil
	}
	response, err := client.ListWorkItems(ctx, devmaster.ListOptions{
		OnlyMine: true, Statuses: []string{"TODO", "OPEN"}, PageSize: 10,
	})
	if err != nil {
		return nil, err
	}
	if len(response.WorkItems) == 0 {
		return nil, errors.New("no assigned TODO/OPEN work item")
	}
	item := response.WorkItems[0]
	return &WorkItem{Id: item.Id, Key: item.Key}, nil
}

type WorkItem struct{ Id, Key string }

func heartbeat(ctx context.Context, client *devmaster.Client, itemID, token string,
	every time.Duration, leaseSeconds int) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			renewCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			_, err := client.RenewClaim(renewCtx, itemID, token, int32(leaseSeconds))
			cancel()
			if err != nil {
				fmt.Fprintf(os.Stderr, "heartbeat failed: %v\n", err)
				return
			}
		}
	}
}

func runCommand(ctx context.Context, command string, timeout time.Duration) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "sh", "-c", command)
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

func firstLine(value string) string {
	if index := strings.IndexByte(value, '\n'); index >= 0 {
		return value[:index]
	}
	return value
}

func randomSuffix() string {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(raw[:])
}
