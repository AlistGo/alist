package mopan

import (
	"context"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *MoPan) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d.client == nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	info, err := d.client.UsedSpace(func(r *resty.Request) { r.SetContext(ctx) })
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.New(int64(info.Capacity), int64(info.Used))
}

var _ driver.Quota = (*MoPan)(nil)
