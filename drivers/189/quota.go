package _189

import (
	"context"
	"net/http"

	"github.com/alist-org/alist/v3/drivers/internal/cloud189"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *Cloud189) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d.client == nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	var resp cloud189.CapacityResponse
	_, err := d.request("https://cloud.189.cn/api/portal/getUserSizeInfo.action", http.MethodGet, func(r *resty.Request) { r.SetContext(ctx) }, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	return resp.Quota(false)
}

var _ driver.Quota = (*Cloud189)(nil)
