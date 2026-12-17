package template

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *ILanZou) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}

	var resp struct {
		Account struct {
			Base   json.Number `json:"totalSize"`
			VIP    json.Number `json:"vipSize"`
			Reward json.Number `json:"rewardSize"`
			Used   json.Number `json:"usedSize"`
		} `json:"map"`
	}
	body, err := d.proved("/user/account/map", http.MethodGet, func(r *resty.Request) { r.SetContext(ctx) })
	if err != nil {
		return model.StorageQuota{}, err
	}
	if err = json.Unmarshal(body, &resp); err != nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	a, e1 := resp.Account.Base.Int64()
	b, e2 := resp.Account.VIP.Int64()
	c, e3 := resp.Account.Reward.Int64()
	used, e4 := resp.Account.Used.Int64()
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	return quota.Sum(used, 1024, a, b, c)
}

var _ driver.Quota = (*ILanZou)(nil)
