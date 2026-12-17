package guangyapan

import (
	"context"
	"encoding/json"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *GuangYaPan) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if err := d.ensureAccessToken(ctx); err != nil {
		return model.StorageQuota{}, err
	}
	var resp struct {
		Msg  string `json:"msg"`
		Data struct {
			Total json.Number `json:"totalSpaceSize"`
			Used  json.Number `json:"usedSpaceSize"`
		} `json:"data"`
	}
	err := d.postAPI(ctx, "/nd.bizassets.s/v1/get_assets", nil, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	if !isSuccessMsg(resp.Msg) {
		return model.StorageQuota{}, quota.ErrMissing
	}
	return quota.Parse(resp.Data.Total, resp.Data.Used)
}

var _ driver.Quota = (*GuangYaPan)(nil)
