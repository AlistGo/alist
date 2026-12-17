package _123Open

import (
	"context"
	"errors"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
)

func (d *Open123) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if d.client == nil {
		return model.StorageQuota{}, errors.New("storage is not initialized")
	}
	if err := d.ensureToken(ctx); err != nil {
		return model.StorageQuota{}, err
	}
	info, err := d.client.User.Info(ctx)
	if err != nil {
		return model.StorageQuota{}, err
	}
	// The SDK reports separate permanent and temporary allocations in bytes.
	return quota.Sum(info.SpaceUsed, 1, info.SpacePermanent, info.SpaceTemp)
}

var _ driver.Quota = (*Open123)(nil)
