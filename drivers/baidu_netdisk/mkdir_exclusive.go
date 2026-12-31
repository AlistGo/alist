package baidu_netdisk

import (
	"context"
	"errors"
	"os"
	"path"
	"strings"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
)

var _ driver.ExclusiveDirectoryCreator = (*BaiduNetdisk)(nil)

func (d *BaiduNetdisk) DirectoryIdentity(dir model.Obj) (string, error) {
	root := path.Clean(d.GetRootPath())
	p := path.Clean(dir.GetPath())
	if !d.CanRelocateExclusive() || !dir.IsDir() || !path.IsAbs(p) {
		return "", os.ErrInvalid
	}
	if p == root && dir.GetID() == "" {
		return "root:" + root, nil
	}
	if !strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/") || dir.GetID() == "" || dir.GetID() == "0" {
		return "", os.ErrInvalid
	}
	return dir.GetID() + ":" + p, nil
}

func (d *BaiduNetdisk) MkdirExclusive(ctx context.Context, parent model.Obj, name, expected string) (string, error) {
	id, err := d.DirectoryIdentity(parent)
	if err != nil || id != expected || utils.ValidateNameComponent(name) != nil {
		return "", os.ErrInvalid
	}
	target := path.Join(parent.GetPath(), name)
	var f File
	err = d.exclusiveForm(ctx, "create", map[string]string{"isdir": "1", "path": target, "size": "0"}, &f)
	if errors.Is(err, os.ErrExist) {
		return "", os.ErrExist
	}
	if err != nil || f.Isdir != 1 || f.FsId <= 0 || f.Path != target || (f.ServerFilename != "" && f.ServerFilename != name) {
		return "", driver.ErrDirectoryUnconfirmed
	}
	return d.DirectoryIdentity(fileToObj(f))
}
