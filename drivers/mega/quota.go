package mega

import (
	"context"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *Mega) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d.c == nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	info, err := d.c.GetQuota()
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.New(int64(info.Mstrg), int64(info.Cstrg))
}

var _ driver.Quota = (*Mega)(nil)
