package protondrive

import (
	"context"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *ProtonDrive) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d.protonDrive == nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	info, err := d.protonDrive.About(ctx)
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.New(info.MaxSpace, info.UsedSpace)
}

var _ driver.Quota = (*ProtonDrive)(nil)
