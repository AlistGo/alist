package quark

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *QuarkOrUC) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}

	var resp struct {
		Resp
		Data struct {
			Total json.Number `json:"total_capacity"`
			Used  json.Number `json:"use_capacity"`
		} `json:"data"`
	}
	_, err := d.request("/member", http.MethodGet, func(r *resty.Request) {
		r.SetContext(ctx).SetQueryParams(map[string]string{"fetch_subscribe": "false", "_ch": "home", "fetch_identity": "false"})
	}, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	if resp.Code != 0 || resp.Status >= 400 {
		return model.StorageQuota{}, quota.ErrMissing
	}
	return quota.Parse(resp.Data.Total, resp.Data.Used)
}

var _ driver.Quota = (*QuarkOrUC)(nil)
