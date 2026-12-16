package smb

import (
	"context"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *SMB) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if err := d.checkConn(ctx); err != nil {
		return model.StorageQuota{}, err
	}
	info, err := d.fs.WithContext(ctx).Statfs(d.RootFolderPath)
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.Blocks(info.TotalBlockCount(), info.AvailableBlockCount(), info.BlockSize())
}

var _ driver.Quota = (*SMB)(nil)
