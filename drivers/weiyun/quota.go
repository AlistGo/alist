package weiyun

import (
	"context"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *WeiYun) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d.client == nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	info, err := d.client.DiskUserInfoGet(func(r *resty.Request) { r.SetContext(ctx) })
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.New(info.TotalSpace, info.UsedSpace)
}

var _ driver.Quota = (*WeiYun)(nil)
