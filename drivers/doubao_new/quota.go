package doubao_new

import (
	"context"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *DoubaoNew) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	info, err := d.getUserStorage(ctx)
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.Parse(info.TotalSizeLimitBytes, info.UsedSizeBytes)
}

var _ driver.Quota = (*DoubaoNew)(nil)
