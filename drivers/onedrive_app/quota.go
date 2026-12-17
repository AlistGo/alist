package onedrive_app

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *OnedriveAPP) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}

	var resp struct {
		Data struct {
			Total json.Number `json:"total"`
			Used  json.Number `json:"used"`
		} `json:"quota"`
	}
	url := strings.TrimSuffix(d.GetMetaUrl(false, "/"), "/root")
	_, err := d.Request(url, http.MethodGet, func(r *resty.Request) { r.SetContext(ctx) }, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.Parse(resp.Data.Total, resp.Data.Used)
}

var _ driver.Quota = (*OnedriveAPP)(nil)
