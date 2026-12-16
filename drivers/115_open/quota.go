package _115_open

import (
	"context"
	"math"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *Open115) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d.client == nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	if err := d.WaitLimit(ctx); err != nil {
		return model.StorageQuota{}, err
	}
	info, err := d.client.UserInfo(ctx)
	if err != nil {
		return model.StorageQuota{}, err
	}
	size := func(n int64, f float64) int64 {
		if f == 0 {
			return n
		}
		if f < 0 || f > 1<<53 || math.Trunc(f) != f {
			return -1
		}
		return int64(f)
	}
	t, u := info.RtSpaceInfo.AllTotal.Size, info.RtSpaceInfo.AllUse.Size
	return quota.New(size(t.Int64, t.Float), size(u.Int64, u.Float))
}

var _ driver.Quota = (*Open115)(nil)
