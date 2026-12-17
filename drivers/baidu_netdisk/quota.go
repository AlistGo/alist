package baidu_netdisk

import (
	"context"
	"errors"
	"net/http"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *BaiduNetdisk) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	var resp struct {
		Total *int64 `json:"total"`
		Used  *int64 `json:"used"`
	}
	_, err := d.request("https://pan.baidu.com/api/quota", http.MethodGet, func(req *resty.Request) {
		req.SetContext(ctx).SetQueryParams(map[string]string{"checkfree": "1", "checkexpire": "1"})
	}, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	if resp.Total == nil || resp.Used == nil {
		return model.StorageQuota{}, errors.New("storage quota is missing")
	}
	return quota.New(*resp.Total, *resp.Used)
}

var _ driver.Quota = (*BaiduNetdisk)(nil)
