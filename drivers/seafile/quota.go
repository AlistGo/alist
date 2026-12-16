package seafile

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *Seafile) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}

	var resp struct {
		Total json.Number `json:"total"`
		Used  json.Number `json:"usage"`
	}
	body, err := d.request(http.MethodGet, "/api2/account/info/", func(r *resty.Request) { r.SetContext(ctx) })
	if err != nil {
		return model.StorageQuota{}, err
	}
	if err = json.Unmarshal(body, &resp); err != nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	return quota.Parse(resp.Total, resp.Used)
}

var _ driver.Quota = (*Seafile)(nil)
