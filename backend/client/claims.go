package devmaster

import (
	"context"
	"strings"

	devv1 "github.com/xiaofeiwu/devmaster/backend/gen/go/dev/v1"
)

type Claim struct {
	WorkItem   *devv1.WorkItem
	LeaseToken string
	ExpiresAt  string
}

func (c *Client) ClaimWorkItem(ctx context.Context, id string, leaseSeconds int32) (*Claim, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.workItems.ClaimWorkItem(callCtx, &devv1.ClaimWorkItemRequest{
		Id: strings.TrimSpace(id), LeaseSeconds: leaseSeconds,
	})
	if err != nil {
		return nil, wrapError(err)
	}
	out := &Claim{WorkItem: response.WorkItem, LeaseToken: response.LeaseToken}
	if response.ExpiresAt != nil {
		out.ExpiresAt = response.ExpiresAt.AsTime().Format("2006-01-02T15:04:05Z07:00")
	}
	return out, nil
}

func (c *Client) RenewClaim(ctx context.Context, id, leaseToken string, leaseSeconds int32) (*Claim, error) {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	response, err := c.workItems.RenewClaim(callCtx, &devv1.RenewClaimRequest{
		Id: strings.TrimSpace(id), LeaseToken: strings.TrimSpace(leaseToken), LeaseSeconds: leaseSeconds,
	})
	if err != nil {
		return nil, wrapError(err)
	}
	out := &Claim{LeaseToken: response.LeaseToken}
	if response.ExpiresAt != nil {
		out.ExpiresAt = response.ExpiresAt.AsTime().Format("2006-01-02T15:04:05Z07:00")
	}
	return out, nil
}

func (c *Client) ReleaseClaim(ctx context.Context, id, leaseToken string) error {
	callCtx, cancel, err := c.prepare(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	if _, err := c.workItems.ReleaseClaim(callCtx, &devv1.ReleaseClaimRequest{
		Id: strings.TrimSpace(id), LeaseToken: strings.TrimSpace(leaseToken),
	}); err != nil {
		return wrapError(err)
	}
	return nil
}
