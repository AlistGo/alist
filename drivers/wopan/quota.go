package template

import (
	"context"
	"encoding/json"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *Wopan) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d.FamilyID != "" {
		return model.StorageQuota{}, errs.NotSupport
	}
	if d.client == nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	info, err := d.client.QueryCloudUsageInfo(func(r *resty.Request) { r.SetContext(ctx) })
	if err != nil {
		return model.StorageQuota{}, err
	}
	total, err := json.Number(info.UsageInfo.ByteTotalSize).Int64()
	if err != nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	return quota.New(total, info.UsageInfo.ByteUsedSize)
}

var _ driver.Quota = (*Wopan)(nil)
