package _123

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *Pan123) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}

	var resp struct {
		Data struct {
			Permanent json.Number `json:"SpacePermanent"`
			Temp      json.Number `json:"SpaceTemp"`
			Used      json.Number `json:"SpaceUsed"`
		} `json:"data"`
	}
	_, err := d.Request(UserInfo, http.MethodGet, func(r *resty.Request) { r.SetContext(ctx) }, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	p, e1 := resp.Data.Permanent.Int64()
	t, e2 := resp.Data.Temp.Int64()
	u, e3 := resp.Data.Used.Int64()
	if e1 != nil || e2 != nil || e3 != nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	return quota.Sum(u, 1, p, t)
}

var _ driver.Quota = (*Pan123)(nil)
