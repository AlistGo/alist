package _139

import (
	"context"
	"encoding/json"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *Yun139) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d.Type != "personal" && d.Type != "personal_new" && d.Type != "" {
		return model.StorageQuota{}, errs.NotSupport
	}
	id := d.UserDomainID
	if d.ref != nil {
		id = d.ref.UserDomainID
	}
	if id == "" {
		return model.StorageQuota{}, errs.NotSupport
	}
	var resp struct {
		Data struct {
			Total json.Number `json:"diskSize"`
			Free  json.Number `json:"freeDiskSize"`
		} `json:"data"`
	}
	_, err := d.userRequest(ctx, "/user/disk/quota/detail", map[string]string{"userDomainId": id}, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	total, e1 := resp.Data.Total.Int64()
	free, e2 := resp.Data.Free.Int64()
	if e1 != nil || e2 != nil || total < 0 || free < 0 {
		return model.StorageQuota{}, quota.ErrMissing
	}
	return quota.Blocks(uint64(total), uint64(free), 1<<20)
}

var _ driver.Quota = (*Yun139)(nil)
