package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
)

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

func parseFlagsAndArgs(fs *flag.FlagSet, args []string, valueFlags map[string]bool) ([]string, error) {
	var flags, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			positional = append(positional, arg)
			continue
		}
		flags = append(flags, arg)
		name := strings.TrimLeft(arg, "-")
		if !strings.Contains(name, "=") && valueFlags[name] {
			i++
			if i < len(args) {
				flags = append(flags, args[i])
			}
		}
	}
	return positional, fs.Parse(flags)
}

func runWork(ctx context.Context, cfg settings, args []string) int {
	if len(args) == 0 {
		return fail(usageError{"work requires list|get|create|assign|transition|comment|log"})
	}
	client, err := newClient(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	defer client.Close()

	switch args[0] {
	case "list":
		fs := newFlagSet("work list")
		mine := fs.Bool("mine", false, "only assigned to current principal")
		statuses := fs.String("status", "", "comma separated statuses")
		query := fs.String("query", "", "search query")
		limit := fs.Int("limit", 20, "page size")
		jsonOut := addJSONFlag(fs, cfg)
		if err := fs.Parse(args[1:]); err != nil {
			return fail(usageError{err.Error()})
		}
		applyJSON(*jsonOut, &cfg)
		opts := listOptions(*mine, *statuses, *query, int32(*limit))
		response, err := client.ListWorkItems(ctx, opts)
		if err != nil {
			return fail(err)
		}
		return outputWorkItems(cfg, response.WorkItems)
	case "get":
		fs := newFlagSet("work get")
		jsonOut := addJSONFlag(fs, cfg)
		positional, err := parseFlagsAndArgs(fs, args[1:], map[string]bool{})
		if err != nil {
			return fail(usageError{err.Error()})
		}
		if len(positional) == 0 {
			return fail(usageError{"work get <KEY|UUID>"})
		}
		applyJSON(*jsonOut, &cfg)
		item, err := client.GetWorkItem(ctx, positional[0])
		if err != nil {
			return fail(err)
		}
		return outputWorkItem(cfg, item)
	case "create":
		fs := newFlagSet("work create")
		product := fs.String("product", "", "product UUID")
		itemType := fs.String("type", "TASK", "work item type")
		title := fs.String("title", "", "title")
		description := fs.String("description", "", "description markdown")
		priority := fs.String("priority", "P2", "P0..P3")
		assignee := fs.String("assignee", "", "assignee subject")
		issuer := fs.String("issuer", "", "assignee issuer")
		key := fs.String("idempotency-key", "", "idempotency key")
		jsonOut := addJSONFlag(fs, cfg)
		if err := fs.Parse(args[1:]); err != nil {
			return fail(usageError{err.Error()})
		}
		applyJSON(*jsonOut, &cfg)
		if *product == "" || *title == "" {
			return fail(usageError{"--product and --title are required"})
		}
		if *key == "" {
			*key = newKey("cli-create")
		}
		item, err := client.CreateWorkItem(ctx, newCreateInput(*product, *itemType, *title,
			*description, *priority, *assignee, *issuer), *key)
		if err != nil {
			return fail(err)
		}
		return outputWorkItem(cfg, item)
	case "assign":
		fs := newFlagSet("work assign")
		member := fs.String("member", "", "assignee subject")
		issuer := fs.String("issuer", "", "assignee issuer")
		version := fs.Int64("version", 0, "expected version (0 = fetch current)")
		key := fs.String("idempotency-key", "", "idempotency key")
		jsonOut := addJSONFlag(fs, cfg)
		positional, err := parseFlagsAndArgs(fs, args[1:], map[string]bool{
			"member": true, "issuer": true, "version": true, "idempotency-key": true,
		})
		if err != nil {
			return fail(usageError{err.Error()})
		}
		applyJSON(*jsonOut, &cfg)
		if len(positional) == 0 {
			return fail(usageError{"work assign <KEY>"})
		}
		item, err := client.GetWorkItem(ctx, positional[0])
		if err != nil {
			return fail(err)
		}
		expected := *version
		if expected == 0 {
			expected = int64(item.Version)
		}
		if *key == "" {
			*key = newKey("cli-assign")
		}
		updated, err := client.AssignWorkItem(ctx, item.Id, *member, *issuer, expected, *key)
		if err != nil {
			return fail(err)
		}
		return outputWorkItem(cfg, updated)
	case "transition":
		fs := newFlagSet("work transition")
		to := fs.String("to", "", "target status")
		comment := fs.String("comment", "", "transition comment")
		version := fs.Int64("version", 0, "expected version (0 = fetch current)")
		key := fs.String("idempotency-key", "", "idempotency key")
		jsonOut := addJSONFlag(fs, cfg)
		positional, err := parseFlagsAndArgs(fs, args[1:], map[string]bool{
			"to": true, "comment": true, "version": true, "idempotency-key": true,
		})
		if err != nil {
			return fail(usageError{err.Error()})
		}
		applyJSON(*jsonOut, &cfg)
		if len(positional) == 0 || *to == "" {
			return fail(usageError{"work transition <KEY> --to STATUS"})
		}
		item, err := client.GetWorkItem(ctx, positional[0])
		if err != nil {
			return fail(err)
		}
		expected := *version
		if expected == 0 {
			expected = int64(item.Version)
		}
		if *key == "" {
			*key = newKey("cli-transition")
		}
		updated, err := client.TransitionWorkItem(ctx, item.Id, *to, *comment, expected, *key)
		if err != nil {
			return fail(err)
		}
		return outputWorkItem(cfg, updated)
	case "comment":
		fs := newFlagSet("work comment")
		body := fs.String("body", "", "comment body")
		key := fs.String("idempotency-key", "", "idempotency key")
		jsonOut := addJSONFlag(fs, cfg)
		positional, err := parseFlagsAndArgs(fs, args[1:], map[string]bool{
			"body": true, "idempotency-key": true,
		})
		if err != nil {
			return fail(usageError{err.Error()})
		}
		applyJSON(*jsonOut, &cfg)
		if len(positional) == 0 || *body == "" {
			return fail(usageError{"work comment <KEY> --body TEXT"})
		}
		item, err := client.GetWorkItem(ctx, positional[0])
		if err != nil {
			return fail(err)
		}
		if *key == "" {
			*key = newKey("cli-comment")
		}
		comment, err := client.AddComment(ctx, item.Id, *body, "", *key)
		if err != nil {
			return fail(err)
		}
		return outputJSONOr(cfg, comment, fmt.Sprintf("comment=%s", comment.Id))
	case "search":
		fs := newFlagSet("work search")
		product := fs.String("product", "", "product UUID")
		query := fs.String("query", "", "search query")
		limit := fs.Int("limit", 20, "page size")
		jsonOut := addJSONFlag(fs, cfg)
		if err := fs.Parse(args[1:]); err != nil {
			return fail(usageError{err.Error()})
		}
		applyJSON(*jsonOut, &cfg)
		if strings.TrimSpace(*query) == "" {
			return fail(usageError{"work search --query TEXT [--product UUID]"})
		}
		items, err := client.SearchWorkItems(ctx, *product, *query, int32(*limit))
		if err != nil {
			return fail(err)
		}
		return outputWorkItems(cfg, items)
	case "log":
		fs := newFlagSet("work log")
		minutes := fs.Int("minutes", 0, "minutes")
		date := fs.String("date", time.Now().Format("2006-01-02"), "work date")
		note := fs.String("note", "", "note")
		key := fs.String("idempotency-key", "", "idempotency key")
		jsonOut := addJSONFlag(fs, cfg)
		positional, err := parseFlagsAndArgs(fs, args[1:], map[string]bool{
			"minutes": true, "date": true, "note": true, "idempotency-key": true,
		})
		if err != nil {
			return fail(usageError{err.Error()})
		}
		applyJSON(*jsonOut, &cfg)
		if len(positional) == 0 || *minutes <= 0 {
			return fail(usageError{"work log <KEY> --minutes N"})
		}
		item, err := client.GetWorkItem(ctx, positional[0])
		if err != nil {
			return fail(err)
		}
		if *key == "" {
			*key = newKey("cli-log")
		}
		log, err := client.LogWork(ctx, item.Id, int32(*minutes), *date, *note, "", *key)
		if err != nil {
			return fail(err)
		}
		return outputJSONOr(cfg, log, fmt.Sprintf("work_log=%s minutes=%d", log.Id, log.Minutes))
	default:
		return fail(usageError{fmt.Sprintf("unknown work command %q", args[0])})
	}
}

func listOptions(mine bool, statuses, query string, limit int32) devmasterListOptions {
	opts := devmasterListOptions{OnlyMine: mine, Query: query, PageSize: limit}
	for _, raw := range strings.Split(statuses, ",") {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			opts.Statuses = append(opts.Statuses, trimmed)
		}
	}
	return opts
}

func newKey(prefix string) string {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return prefix + ":" + hex.EncodeToString(raw[:])
}

func outputWorkItems(cfg settings, items []*devv1.WorkItem) int {
	if cfg.Output == "json" {
		if items == nil {
			items = []*devv1.WorkItem{}
		}
		return outputJSON(items)
	}
	fmt.Printf("%-12s %-14s %-36s %s\n", "KEY", "STATUS", "ASSIGNEE", "TITLE")
	for _, item := range items {
		assignee := item.AssigneeId
		if assignee == "" {
			assignee = "—"
		}
		fmt.Printf("%-12s %-14s %-36s %s\n", item.Key, strings.TrimPrefix(item.Status.String(), "WORK_ITEM_STATUS_"),
			assignee, item.Title)
	}
	return 0
}

func outputWorkItem(cfg settings, item *devv1.WorkItem) int {
	if cfg.Output == "json" {
		return outputJSON(item)
	}
	fmt.Printf("key=%s status=%s title=%s\n", item.Key,
		strings.TrimPrefix(item.Status.String(), "WORK_ITEM_STATUS_"), item.Title)
	fmt.Printf("id=%s version=%d assignee=%s type=%s\n", item.Id, item.Version, item.AssigneeId, item.AssigneeType)
	return 0
}
