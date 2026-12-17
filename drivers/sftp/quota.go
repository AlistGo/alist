package sftp

import (
	"context"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *SFTP) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	if d.client == nil {
		return model.StorageQuota{}, quota.ErrMissing
	}
	if err := d.clientReconnectOnConnectionError(); err != nil {
		return model.StorageQuota{}, err
	}
	info, err := d.client.StatVFS(d.RootFolderPath)
	if err != nil {
		return model.StorageQuota{}, err
	}
	unit := info.Frsize
	if unit == 0 {
		unit = info.Bsize
	}
	return quota.Blocks(info.Blocks, info.Bavail, unit)
}

var _ driver.Quota = (*SFTP)(nil)
