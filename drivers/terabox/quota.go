package terabox

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *Terabox) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}

	var resp struct {
		Errno int         `json:"errno"`
		Total json.Number `json:"total"`
		Used  json.Number `json:"used"`
	}
	_, err := d.request("/api/quota", http.MethodGet, func(r *resty.Request) {
		r.SetContext(ctx).SetQueryParams(map[string]string{"checkfree": "1", "checkexpire": "1"})
	}, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	if resp.Errno != 0 {
		return model.StorageQuota{}, quota.ErrMissing
	}
	return quota.Parse(resp.Total, resp.Used)
}

var _ driver.Quota = (*Terabox)(nil)
