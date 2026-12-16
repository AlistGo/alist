package local

import (
	"context"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/shirou/gopsutil/v3/disk"
)

func (d *Local) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	info, err := disk.UsageWithContext(ctx, d.GetRootPath())
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.Blocks(info.Total, info.Free, 1)
}

var _ driver.Quota = (*Local)(nil)
