package devmaster

import (
	"context"
	"fmt"
	"strings"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
)

func (c *Client) ListProducts(ctx context.Context, status string, pageSize int32) ([]*devv1.Product, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	request := &devv1.ListProductsRequest{Page: &devv1.PageRequest{PageSize: pageSize}}
	if strings.TrimSpace(status) != "" {
		value, ok := devv1.ProductStatus_value["PRODUCT_STATUS_"+strings.ToUpper(strings.TrimSpace(status))]
		if !ok {
			return nil, fmt.Errorf("devmaster: unknown product status %q", status)
		}
		request.Status = devv1.ProductStatus(value)
	}
	response, err := c.products.ListProducts(callCtx, request)
	if err != nil {
		return nil, wrapError(err)
	}
	return response.Products, nil
}

func (c *Client) ListSprints(ctx context.Context, productID string) ([]*devv1.Sprint, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.sprints.ListSprints(callCtx, &devv1.ListSprintsRequest{
		ProductId: strings.TrimSpace(productID),
	})
	if err != nil {
		return nil, wrapError(err)
	}
	return response.Sprints, nil
}

func (c *Client) ListVersions(ctx context.Context, productID string) ([]*devv1.Version, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.versions.ListVersions(callCtx, &devv1.ListVersionsRequest{
		ProductId: strings.TrimSpace(productID),
	})
	if err != nil {
		return nil, wrapError(err)
	}
	return response.Versions, nil
}

func (c *Client) SearchWorkItems(ctx context.Context, productID, query string, pageSize int32) ([]*devv1.WorkItem, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.workItems.SearchWorkItems(callCtx, &devv1.SearchWorkItemsRequest{
		ProductId: strings.TrimSpace(productID),
		Query:     strings.TrimSpace(query),
		Page:      &devv1.PageRequest{PageSize: pageSize},
	})
	if err != nil {
		return nil, wrapError(err)
	}
	return response.WorkItems, nil
}
