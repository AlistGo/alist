package gofile

import (
	"context"
	"encoding/json"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *Gofile) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if d.accountId == "" {
		return model.StorageQuota{}, quota.ErrMissing
	}
	var r struct {
		Status string `json:"status"`
		Data   struct {
			Limit   json.Number `json:"subscriptionLimitStorage"`
			Current struct {
				Storage json.Number `json:"storage"`
			} `json:"statsCurrent"`
		} `json:"data"`
	}
	if err := d.getJSON(ctx, "/accounts/"+d.accountId, &r); err != nil {
		return model.StorageQuota{}, err
	}
	if r.Status != "ok" {
		return model.StorageQuota{}, quota.ErrMissing
	}
	return quota.Parse(r.Data.Limit, r.Data.Current.Storage)
}

var _ driver.Quota = (*Gofile)(nil)
