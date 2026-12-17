package alist_v3

import (
	"context"
	"strings"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/alist-org/alist/v3/pkg/gowebdav"
)

// Remote AList servers may expose RFC 4331 even when the listing API has no quota.
func (d *AListV3) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if d.Address == "" || (d.Username == "" && d.Token == "") {
		return model.StorageQuota{}, errs.NotSupport
	}
	c := gowebdav.NewClient(strings.TrimRight(d.Address, "/")+"/dav", d.Username, d.Password)
	c.SetTransport(base.RestyClient.GetClient().Transport)
	if d.Username == "" {
		c.SetHeader("Authorization", "Bearer "+d.Token)
	}
	used, free, err := c.Quota(ctx, d.GetRootPath())
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.Sum(used, 1, used, free)
}

var _ driver.Quota = (*AListV3)(nil)
