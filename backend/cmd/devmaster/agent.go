package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
)

func runAgent(ctx context.Context, cfg settings, args []string) int {
	if len(args) == 0 {
		return fail(usageError{"agent requires claim|renew|release|runs|run"})
	}
	client, err := newClient(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	defer client.Close()

	switch args[0] {
	case "claim":
		fs := newFlagSet("agent claim")
		lease := fs.Int("lease", 300, "lease seconds")
		jsonOut := addJSONFlag(fs, cfg)
		positional, err := parseFlagsAndArgs(fs, args[1:], map[string]bool{"lease": true})
		if err != nil {
			return fail(usageError{err.Error()})
		}
		applyJSON(*jsonOut, &cfg)
		if len(positional) == 0 {
			return fail(usageError{"agent claim <KEY|UUID>"})
		}
		item, err := client.GetWorkItem(ctx, positional[0])
		if err != nil {
			return fail(err)
		}
		claim, err := client.ClaimWorkItem(ctx, item.Id, int32(*lease))
		if err != nil {
			return fail(err)
		}
		if cfg.Output == "json" {
			return outputJSON(claim)
		}
		fmt.Printf("lease_token=%s expires_at=%s\n", claim.LeaseToken, claim.ExpiresAt)
		return 0
	case "renew":
		fs := newFlagSet("agent renew")
		token := fs.String("token", "", "lease token")
		lease := fs.Int("lease", 300, "lease seconds")
		jsonOut := addJSONFlag(fs, cfg)
		positional, err := parseFlagsAndArgs(fs, args[1:], map[string]bool{"token": true, "lease": true})
		if err != nil {
			return fail(usageError{err.Error()})
		}
		applyJSON(*jsonOut, &cfg)
		if len(positional) == 0 || *token == "" {
			return fail(usageError{"agent renew <KEY|UUID> --token LEASE"})
		}
		item, err := client.GetWorkItem(ctx, positional[0])
		if err != nil {
			return fail(err)
		}
		claim, err := client.RenewClaim(ctx, item.Id, *token, int32(*lease))
		if err != nil {
			return fail(err)
		}
		return outputJSONOr(cfg, claim, fmt.Sprintf("lease_token=%s expires_at=%s", claim.LeaseToken, claim.ExpiresAt))
	case "release":
		fs := newFlagSet("agent release")
		token := fs.String("token", "", "lease token")
		jsonOut := addJSONFlag(fs, cfg)
		positional, err := parseFlagsAndArgs(fs, args[1:], map[string]bool{"token": true})
		if err != nil {
			return fail(usageError{err.Error()})
		}
		applyJSON(*jsonOut, &cfg)
		if len(positional) == 0 || *token == "" {
			return fail(usageError{"agent release <KEY|UUID> --token LEASE"})
		}
		item, err := client.GetWorkItem(ctx, positional[0])
		if err != nil {
			return fail(err)
		}
		if err := client.ReleaseClaim(ctx, item.Id, *token); err != nil {
			return fail(err)
		}
		fmt.Println("claim released")
		return 0
	case "runs":
		fs := newFlagSet("agent runs")
		jsonOut := addJSONFlag(fs, cfg)
		positional, err := parseFlagsAndArgs(fs, args[1:], map[string]bool{})
		if err != nil {
			return fail(usageError{err.Error()})
		}
		if len(positional) == 0 {
			return fail(usageError{"agent runs <KEY|UUID>"})
		}
		applyJSON(*jsonOut, &cfg)
		item, err := client.GetWorkItem(ctx, positional[0])
		if err != nil {
			return fail(err)
		}
		runs, err := client.ListAgentRuns(ctx, item.Id)
		if err != nil {
			return fail(err)
		}
		if cfg.Output == "json" {
			return outputJSON(runs)
		}
		fmt.Printf("%-38s %-10s %-6s %s\n", "RUN", "STATUS", "EXIT", "COMMAND")
		for _, run := range runs {
			exit := "—"
			if run.Status == "SUCCEEDED" || run.Status == "FAILED" {
				exit = fmt.Sprintf("%d", run.ExitCode)
			}
			fmt.Printf("%-38s %-10s %-6s %s\n", run.Id, run.Status, exit, run.Command)
		}
		return 0
	case "run":
		return runAgentCommand(ctx, cfg, client, args[1:])
	default:
		return fail(usageError{fmt.Sprintf("unknown agent command %q", args[0])})
	}
}

func runAgentCommand(ctx context.Context, cfg settings, client devmasterClient, args []string) int {
	fs := newFlagSet("agent run")
	command := fs.String("command", "", "command to execute")
	itemArg := fs.String("item", "", "work item KEY/UUID (default first assigned TODO/OPEN)")
	lease := fs.Int("lease", 300, "lease seconds")
	renew := fs.Duration("renew", 30*time.Second, "heartbeat interval")
	timeout := fs.Duration("timeout", 10*time.Minute, "command timeout")
	allowShell := fs.Bool("allow-shell", false, "allow sh -c; production should use a sandboxed tool")
	runKeyFlag := fs.String("run-key", "", "stable idempotency key")
	newRun := fs.Bool("new-run", false, "force a new run")
	noWorklog := fs.Bool("no-worklog", false, "do not record work log")
	if err := fs.Parse(args); err != nil {
		return fail(usageError{err.Error()})
	}
	if strings.TrimSpace(*command) == "" {
		return fail(usageError{"agent run --command ..."})
	}
	if !*allowShell {
		return fail(usageError{"agent run requires --allow-shell for the reference shell executor"})
	}

	var item *devv1.WorkItem
	var err error
	if strings.TrimSpace(*itemArg) != "" {
		item, err = client.GetWorkItem(ctx, *itemArg)
	} else {
		response, listErr := client.ListWorkItems(ctx, devmasterListOptions{
			OnlyMine: true,
			Statuses: []string{"TODO", "OPEN"},
			PageSize: 10,
		})
		if listErr != nil {
			return fail(listErr)
		}
		if len(response.WorkItems) == 0 {
			return fail(errors.New("no assigned TODO/OPEN work item"))
		}
		item = response.WorkItems[0]
	}
	if err != nil {
		return fail(err)
	}

	runKey := strings.TrimSpace(*runKeyFlag)
	if runKey == "" {
		sum := sha256.Sum256([]byte(item.Id + "\x00" + *command))
		runKey = "agent-run:" + hex.EncodeToString(sum[:8])
	}
	if *newRun {
		runKey += ":" + randomSuffix()
	}

	claim, err := client.ClaimWorkItem(ctx, item.Id, int32(*lease))
	if err != nil {
		return fail(err)
	}
	fmt.Printf("claimed item=%s lease=%s expires=%s\n", item.Key, claim.LeaseToken, claim.ExpiresAt)
	stopHeartbeat := make(chan struct{})
	defer close(stopHeartbeat)
	go func() {
		ticker := time.NewTicker(*renew)
		defer ticker.Stop()
		for {
			select {
			case <-stopHeartbeat:
				return
			case <-ticker.C:
				if _, renewErr := client.RenewClaim(ctx, item.Id, claim.LeaseToken, int32(*lease)); renewErr != nil {
					fmt.Fprintf(os.Stderr, "heartbeat failed: %v\n", renewErr)
					return
				}
			}
		}
	}()
	run, err := client.StartAgentRun(ctx, item.Id, claim.LeaseToken, runKey, *command)
	if err != nil {
		_ = client.ReleaseClaim(ctx, item.Id, claim.LeaseToken)
		return fail(err)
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

	started := time.Now()
	output, runErr := runShell(ctx, *command, *timeout)
	elapsed := time.Since(started)
	summary := strings.TrimSpace(string(output))
	if len(summary) > 6000 {
		summary = summary[:6000] + "\n…(truncated)"
	}
	comment := fmt.Sprintf("[agent-run:%s] command=%q duration=%s\n%s", run.Id, *command, elapsed.Round(time.Second), summary)
	if runErr != nil {
		comment += "\nfailed: " + runErr.Error()
	}
	if _, err := client.AddComment(ctx, item.Id, comment, run.Id, runKey+":comment"); err != nil {
		return fail(err)
	}
	if !*noWorklog && elapsed >= time.Minute {
		minutes := int32(elapsed / time.Minute)
		if minutes > 1440 {
			minutes = 1440
		}
		if _, err := client.LogWork(ctx, item.Id, minutes, time.Now().Format("2006-01-02"),
			fmt.Sprintf("[agent-run:%s] %s", run.Id, firstLine(summary)), run.Id, runKey+":worklog"); err != nil {
			return fail(err)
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
		return fail(fmt.Errorf("command failed: %w", runErr))
	}

	current := claim.WorkItem
	if current.Status != devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_PROGRESS &&
		current.Status != devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_REVIEW {
		current, err = client.TransitionWorkItem(ctx, current.Id, "IN_PROGRESS", "", int64(current.Version), runKey+":in-progress")
		if err != nil {
			return fail(err)
		}
	}
	if current.Status != devv1.WorkItemStatus_WORK_ITEM_STATUS_IN_REVIEW {
		current, err = client.TransitionWorkItem(ctx, current.Id, "IN_REVIEW", "", int64(current.Version), runKey+":in-review")
		if err != nil {
			return fail(err)
		}
	}
	if _, err := client.FinishAgentRun(ctx, run.Id, "SUCCEEDED", 0, firstLine(summary)); err != nil {
		return fail(err)
	}
	finished = true
	_ = client.ReleaseClaim(ctx, item.Id, claim.LeaseToken)
	released = true
	fmt.Printf("done: item=%s status=%s run=%s\n", current.Key, current.Status, run.Id)
	return 0
}

type devmasterClient interface {
	GetWorkItem(context.Context, string) (*devv1.WorkItem, error)
	ListWorkItems(context.Context, devmasterListOptions) (*devv1.ListWorkItemsResponse, error)
	ClaimWorkItem(context.Context, string, int32) (*devmasterClaim, error)
	RenewClaim(context.Context, string, string, int32) (*devmasterClaim, error)
	ReleaseClaim(context.Context, string, string) error
	StartAgentRun(context.Context, string, string, string, string) (*devv1.AgentRun, error)
	FinishAgentRun(context.Context, string, string, int32, string) (*devv1.AgentRun, error)
	ListAgentRuns(context.Context, string) ([]*devv1.AgentRun, error)
	AddComment(context.Context, string, string, string, string) (*devv1.Comment, error)
	LogWork(context.Context, string, int32, string, string, string, string) (*devv1.WorkLog, error)
	TransitionWorkItem(context.Context, string, string, string, int64, string) (*devv1.WorkItem, error)
}

func runShell(ctx context.Context, command string, timeout time.Duration) ([]byte, error) {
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
