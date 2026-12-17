package _189_tv

import (
	"context"
	"net/http"

	"github.com/alist-org/alist/v3/drivers/internal/cloud189"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
)

func (d *Cloud189TV) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	// The account endpoint returns both pools using the personal session.
	var resp cloud189.CapacityResponse
	_, err := d.request(ctx, apiURL+"/portal/getUserSizeInfo.action", http.MethodGet, nil, &resp, false)
	if err != nil {
		return model.StorageQuota{}, err
	}
	return resp.Quota(d.isFamily())
}

var _ driver.Quota = (*Cloud189TV)(nil)
