package onedrive_app

import (
	"context"
	"path"

	"github.com/alist-org/alist/v3/drivers/internal/exclusive"
	"github.com/alist-org/alist/v3/internal/model"
)

func (d *OnedriveAPP) CanCreateExclusive() bool { return onedriveHostMap[d.Region].Api != "" }
func (d *OnedriveAPP) SupportsExclusiveFile(name string, size int64) bool {
	return exclusive.ValidFile(name, size)
}
func (d *OnedriveAPP) CreateExclusive(ctx context.Context, dir model.Obj, name string, data []byte) error {
	if !d.CanCreateExclusive() || dir.GetPath() == "" {
		return exclusive.ErrInvalid
	}
	endpoint := d.GetMetaUrl(false, path.Join(dir.GetPath(), name))
	return exclusive.Graph(ctx, endpoint, d.AccessToken, name, data)
}
