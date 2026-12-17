package cstcloud_capsule

import (
	"context"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *CSTCloudCapsule) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d.client == nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	used, free, err := d.client.Quota(ctx, d.GetRootPath())
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.Sum(used, 1, used, free)
}

var _ driver.Quota = (*CSTCloudCapsule)(nil)
