package mediafire

import (
	"context"
	"encoding/json"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *Mediafire) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}

	var resp struct {
		Response struct {
			Result string `json:"result"`
			User   struct {
				Total json.Number `json:"storage_limit"`
				Used  json.Number `json:"used_storage_size"`
			} `json:"user_info"`
		} `json:"response"`
	}
	_, err := d.postFormContext(ctx, "/user/get_info.php", map[string]string{"session_token": d.SessionToken, "response_format": "json"}, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	if resp.Response.Result != "Success" {
		return model.StorageQuota{}, quota.ErrMissing
	}
	return quota.Parse(resp.Response.User.Total, resp.Response.User.Used)
}

var _ driver.Quota = (*Mediafire)(nil)
