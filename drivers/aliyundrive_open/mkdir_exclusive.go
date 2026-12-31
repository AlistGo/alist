package aliyundrive_open

import (
	"context"
	"errors"
	"os"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
)

var _ driver.ExclusiveDirectoryCreator = (*AliyundriveOpen)(nil)

func (d *AliyundriveOpen) DirectoryIdentity(dir model.Obj) (string, error) {
	if d.DriveId == "" || !dir.IsDir() || dir.GetID() == "" {
		return "", os.ErrInvalid
	}
	return d.DriveId + "/" + dir.GetID(), nil
}

func (d *AliyundriveOpen) MkdirExclusive(ctx context.Context, parent model.Obj, name, expected string) (string, error) {
	id, err := d.DirectoryIdentity(parent)
	if err != nil || id != expected || utils.ValidateNameComponent(name) != nil {
		return "", os.ErrInvalid
	}
	var f File
	err = d.exclusiveRequest(ctx, "create", base.Json{
		"drive_id": d.DriveId, "parent_file_id": parent.GetID(), "name": name, "type": "folder", "check_name_mode": "refuse",
	}, &f)
	if errors.Is(err, os.ErrExist) {
		return "", os.ErrExist
	}
	if err != nil || f.Type != "folder" || f.FileId == "" || f.FileId == parent.GetID() ||
		f.ParentFileId != parent.GetID() || (f.DriveId != "" && f.DriveId != d.DriveId) || fileToObj(f).GetName() != name {
		return "", driver.ErrDirectoryUnconfirmed
	}
	return d.DirectoryIdentity(fileToObj(f))
}
