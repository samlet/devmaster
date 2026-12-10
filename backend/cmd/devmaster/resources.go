package main

import (
	"context"
	"fmt"
	"strings"
)

func resourceArgs(args []string) []string {
	if len(args) > 0 && args[0] == "list" {
		return args[1:]
	}
	return args
}

func runProduct(ctx context.Context, cfg settings, args []string) int {
	args = resourceArgs(args)
	fs := newFlagSet("product list")
	status := fs.String("status", "", "product status")
	limit := fs.Int("limit", 50, "page size")
	jsonOut := addJSONFlag(fs, cfg)
	if err := fs.Parse(args); err != nil {
		return fail(usageError{err.Error()})
	}
	applyJSON(*jsonOut, &cfg)
	client, err := newClient(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	defer client.Close()
	products, err := client.ListProducts(ctx, *status, int32(*limit))
	if err != nil {
		return fail(err)
	}
	if cfg.Output == "json" {
		return outputJSON(products)
	}
	fmt.Printf("%-10s %-12s %s\n", "KEY", "STATUS", "NAME")
	for _, product := range products {
		fmt.Printf("%-10s %-12s %s\n", product.Key,
			strings.TrimPrefix(product.Status.String(), "PRODUCT_STATUS_"), product.Name)
	}
	return 0
}

func runSprint(ctx context.Context, cfg settings, args []string) int {
	args = resourceArgs(args)
	fs := newFlagSet("sprint list")
	product := fs.String("product", "", "product UUID")
	jsonOut := addJSONFlag(fs, cfg)
	if err := fs.Parse(args); err != nil {
		return fail(usageError{err.Error()})
	}
	applyJSON(*jsonOut, &cfg)
	if strings.TrimSpace(*product) == "" {
		return fail(usageError{"sprint list --product <UUID>"})
	}
	client, err := newClient(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	defer client.Close()
	sprints, err := client.ListSprints(ctx, *product)
	if err != nil {
		return fail(err)
	}
	if cfg.Output == "json" {
		return outputJSON(sprints)
	}
	fmt.Printf("%-38s %-12s %s\n", "ID", "STATE", "NAME")
	for _, sprint := range sprints {
		fmt.Printf("%-38s %-12s %s\n", sprint.Id,
			strings.TrimPrefix(sprint.State.String(), "SPRINT_STATE_"), sprint.Name)
	}
	return 0
}

func runVersion(ctx context.Context, cfg settings, args []string) int {
	args = resourceArgs(args)
	fs := newFlagSet("versions list")
	product := fs.String("product", "", "product UUID")
	jsonOut := addJSONFlag(fs, cfg)
	if err := fs.Parse(args); err != nil {
		return fail(usageError{err.Error()})
	}
	applyJSON(*jsonOut, &cfg)
	if strings.TrimSpace(*product) == "" {
		return fail(usageError{"versions list --product <UUID>"})
	}
	client, err := newClient(ctx, cfg)
	if err != nil {
		return fail(err)
	}
	defer client.Close()
	versions, err := client.ListVersions(ctx, *product)
	if err != nil {
		return fail(err)
	}
	if cfg.Output == "json" {
		return outputJSON(versions)
	}
	fmt.Printf("%-38s %-12s %-10s %s\n", "ID", "STATUS", "PLANNED", "NAME")
	for _, version := range versions {
		fmt.Printf("%-38s %-12s %-10s %s\n", version.Id,
			strings.TrimPrefix(version.Status.String(), "VERSION_STATUS_"),
			version.PlannedDate, version.Name)
	}
	return 0
}
