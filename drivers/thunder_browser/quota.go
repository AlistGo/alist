package thunder_browser

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *XunLeiBrowserCommon) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d == nil || d.Common == nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	var resp struct {
		Data struct {
			Total json.Number `json:"limit"`
			Used  json.Number `json:"usage"`
		} `json:"quota"`
	}
	_, err := d.Request(API_URL+"/about", http.MethodGet, func(r *resty.Request) { r.SetContext(ctx) }, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.Parse(resp.Data.Total, resp.Data.Used)
}

var _ driver.Quota = (*XunLeiBrowserCommon)(nil)
