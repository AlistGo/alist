package doubao

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

// Both versions use the same Doubao account. Older cookies may not have access.
func (d *Doubao) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	var resp struct {
		Data struct {
			Total json.Number `json:"total_size_limit_bytes"`
			Used  json.Number `json:"used_size_bytes"`
		} `json:"data"`
	}
	_, err := d.request("/alice/aispace/facade/get_user_storage", http.MethodPost, func(r *resty.Request) {
		r.SetContext(ctx).SetHeader("agw-js-conv", "str").SetHeader("Origin", BaseURL).SetHeader("Referer", BaseURL+"/").SetBody(struct{}{})
	}, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.Parse(resp.Data.Total, resp.Data.Used)
}

var _ driver.Quota = (*Doubao)(nil)
