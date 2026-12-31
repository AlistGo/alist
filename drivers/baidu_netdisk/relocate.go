package baidu_netdisk

import (
	"context"
	"encoding/json"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/drivers/internal/exclusive"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/pkg/utils"
)

var _ driver.ExclusiveRelocator = (*BaiduNetdisk)(nil)

func (d *BaiduNetdisk) CanRelocateExclusive() bool {
	return !d.OnlyListVideoFile && d.AccessToken != "" && path.IsAbs(d.GetRootPath())
}

func (d *BaiduNetdisk) RelocationVersion(ctx context.Context, r driver.Relocation) (string, error) {
	from, to := r.SourceDir.GetPath(), r.TargetDir.GetPath()
	root := path.Clean(d.GetRootPath())
	inRoot := func(dir string) bool {
		if dir == d.GetRootPath() {
			return true
		}
		return path.IsAbs(dir) && path.Clean(dir) == dir && strings.HasPrefix(dir, strings.TrimSuffix(root, "/")+"/")
	}
	id, err := strconv.ParseInt(r.Source.GetID(), 10, 64)
	if !d.CanRelocateExclusive() || err != nil || id <= 0 || !inRoot(from) || !inRoot(to) ||
		r.Source.GetPath() != path.Join(from, r.Source.GetName()) || r.Source.ModTime().Unix() <= 0 {
		return "", os.ErrInvalid
	}
	return exclusive.RelocationVersion(r, root, from == to)
}

// filemanager addresses the source by path. Re-resolve the reviewed fs_id
// immediately before the single mutation and require it at the new path after.
func (d *BaiduNetdisk) verifyLocation(ctx context.Context, r driver.Relocation, after bool) error {
	res, err := base.NoRedirectClient.R().SetContext(ctx).SetQueryParams(map[string]string{
		"method": "filemetas", "access_token": d.AccessToken, "fsids": "[" + r.Source.GetID() + "]",
	}).Get("https://pan.baidu.com/rest/2.0/xpan/multimedia")
	var meta struct {
		Errno *int
		List  []File
	}
	if err != nil || res.StatusCode() != 200 || json.Unmarshal(res.Body(), &meta) != nil || meta.Errno == nil || *meta.Errno != 0 || len(meta.List) != 1 {
		return exclusive.ErrInvalid
	}
	f := meta.List[0]
	want := r.Source.GetPath()
	if after {
		want = path.Join(r.TargetDir.GetPath(), r.TargetName)
	}
	if f.Isdir != 0 || strconv.FormatInt(f.FsId, 10) != r.Source.GetID() || f.Path != want || f.Size != r.Source.GetSize() ||
		(!after && f.ServerMtime != r.Source.ModTime().Unix()) {
		return os.ErrInvalid
	}
	hash := r.Source.GetHash().GetHash(utils.MD5)
	if hash != "" && (len(f.Md5) != 32 || !strings.EqualFold(DecryptMd5(f.Md5), hash)) {
		return os.ErrInvalid
	}
	return nil
}

func (d *BaiduNetdisk) RelocateExclusive(ctx context.Context, r driver.Relocation, expected string) error {
	stamp, err := d.RelocationVersion(ctx, r)
	if err != nil || expected == "" || stamp != expected {
		return os.ErrInvalid
	}
	op := "rename"
	item := map[string]string{"path": r.Source.GetPath(), "newname": r.TargetName}
	if r.SourceDir.GetPath() != r.TargetDir.GetPath() {
		op = "move"
		item["dest"] = r.TargetDir.GetPath()
		item["ondup"] = "fail"
	}
	files, err := json.Marshal([]map[string]string{item})
	if err != nil {
		return err
	}
	if err = d.verifyLocation(ctx, r, false); err != nil {
		return err
	}
	res, err := base.NoRedirectClient.R().SetContext(ctx).SetQueryParams(map[string]string{
		"method": "filemanager", "opera": op, "access_token": d.AccessToken,
	}).SetFormData(map[string]string{"async": "0", "ondup": "fail", "filelist": string(files)}).Post("https://pan.baidu.com/rest/2.0/xpan/file")
	var receipt struct {
		Errno  *int
		TaskID int64
		Info   []struct{ Errno *int }
	}
	if err != nil || res.StatusCode() != 200 || json.Unmarshal(res.Body(), &receipt) != nil || receipt.Errno == nil || receipt.TaskID != 0 {
		return driver.ErrRelocationUnconfirmed
	}
	// A batch error can carry the useful conflict code on the individual file.
	if *receipt.Errno == -8 || (len(receipt.Info) == 1 && receipt.Info[0].Errno != nil && *receipt.Info[0].Errno == -8) {
		return os.ErrExist
	}
	if *receipt.Errno != 0 || len(receipt.Info) != 1 || receipt.Info[0].Errno == nil || *receipt.Info[0].Errno != 0 || d.verifyLocation(ctx, r, true) != nil {
		return driver.ErrRelocationUnconfirmed
	}
	return nil
}
