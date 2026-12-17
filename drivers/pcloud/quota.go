package pcloud

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *PCloud) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}

	var resp struct {
		Total json.Number `json:"quota"`
		Used  json.Number `json:"usedquota"`
	}
	_, err := d.requestWithRetry("/userinfo", http.MethodPost, func(r *resty.Request) { r.SetContext(ctx) }, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.Parse(resp.Total, resp.Used)
}

var _ driver.Quota = (*PCloud)(nil)
