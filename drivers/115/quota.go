package _115

import (
	"context"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *Pan115) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d.client == nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	if err := d.WaitLimit(ctx); err != nil {
		return model.StorageQuota{}, err
	}
	info, err := d.client.GetInfo()
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.New(info.SpaceInfo.AllTotal.Size, info.SpaceInfo.AllUse.Size)
}

var _ driver.Quota = (*Pan115)(nil)
