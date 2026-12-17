package aliyundrive_open

import (
	"context"
	"errors"
	"net/http"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *AliyundriveOpen) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	var resp struct {
		PersonalSpaceInfo struct {
			Total *int64 `json:"total_size"`
			Used  *int64 `json:"used_size"`
		} `json:"personal_space_info"`
	}
	_, err := d.request(ctx, limiterOther, "/adrive/v1.0/user/getSpaceInfo", http.MethodPost, func(req *resty.Request) {
		req.SetContext(ctx).SetBody(struct{}{}).SetResult(&resp)
	})
	if err != nil {
		return model.StorageQuota{}, err
	}
	if resp.PersonalSpaceInfo.Total == nil || resp.PersonalSpaceInfo.Used == nil {
		return model.StorageQuota{}, errors.New("storage quota is missing")
	}
	return quota.New(*resp.PersonalSpaceInfo.Total, *resp.PersonalSpaceInfo.Used)
}

var _ driver.Quota = (*AliyundriveOpen)(nil)
