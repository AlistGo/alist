package dropbox

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *Dropbox) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}

	var resp struct {
		Used       json.Number `json:"used"`
		Allocation struct {
			Tag       string      `json:".tag"`
			Allocated json.Number `json:"allocated"`
			Used      json.Number `json:"used"`
		} `json:"allocation"`
	}
	body, err := d.request("/2/users/get_space_usage", http.MethodPost, func(r *resty.Request) { r.SetContext(ctx) })
	if err != nil {
		return model.StorageQuota{}, err
	}
	if err = json.Unmarshal(body, &resp); err != nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	switch resp.Allocation.Tag {
	case "individual":
		return quota.Parse(resp.Allocation.Allocated, resp.Used)
	case "team":
		return quota.Parse(resp.Allocation.Allocated, resp.Allocation.Used)
	default:
		return model.StorageQuota{}, errs.NotSupport
	}
}

var _ driver.Quota = (*Dropbox)(nil)
