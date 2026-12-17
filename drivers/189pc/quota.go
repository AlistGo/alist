package _189pc

import (
	"context"

	"github.com/alist-org/alist/v3/drivers/internal/cloud189"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/go-resty/resty/v2"
)

func (d *Cloud189PC) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}

	var resp cloud189.CapacityResponse
	_, err := d.get(API_URL+"/portal/getUserSizeInfo.action", func(r *resty.Request) { r.SetContext(ctx) }, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	return resp.Quota(d.isFamily())
}

var _ driver.Quota = (*Cloud189PC)(nil)
