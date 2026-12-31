package baidu_netdisk

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/drivers/internal/exclusive"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
)

func (d *BaiduNetdisk) CanCreateExclusive() bool { return !d.OnlyListVideoFile }
func (d *BaiduNetdisk) SupportsExclusiveFile(name string, size int64) bool {
	return exclusive.ValidFile(name, size)
}

// Both stages must use the same fail-on-duplicate policy. Do not reuse the
// normal upload progress cache or retry an ambiguous final create.
func (d *BaiduNetdisk) exclusiveForm(ctx context.Context, method string, form map[string]string, result any) error {
	form["rtype"] = "0"
	res, err := base.NoRedirectClient.R().SetContext(ctx).SetQueryParams(map[string]string{"method": method, "access_token": d.AccessToken}).
		SetFormData(form).Post("https://pan.baidu.com/rest/2.0/xpan/file")
	if err != nil {
		return exclusive.ErrInvalid
	}
	if err = exclusive.CheckStatus(res.StatusCode()); err != nil {
		return err
	}
	var status struct{ Errno *int }
	if json.Unmarshal(res.Body(), &status) != nil || status.Errno == nil {
		return exclusive.ErrInvalid
	}
	if *status.Errno == -8 {
		return os.ErrExist
	}
	if *status.Errno != 0 || json.Unmarshal(res.Body(), result) != nil {
		return exclusive.ErrInvalid
	}
	return nil
}

func (d *BaiduNetdisk) CreateExclusive(ctx context.Context, dir model.Obj, name string, data []byte) error {
	if !d.CanCreateExclusive() || !d.SupportsExclusiveFile(name, int64(len(data))) || dir.GetPath() == "" || d.AccessToken == "" {
		return exclusive.ErrInvalid
	}
	target := path.Join(dir.GetPath(), name)
	const chunk = int(DefaultSliceSize)
	blocks := []string{}
	for offset := 0; offset < len(data); offset += chunk {
		blocks = append(blocks, utils.HashData(utils.MD5, data[offset:min(len(data), offset+chunk)]))
	}
	list, _ := json.Marshal(blocks)
	size := strconv.Itoa(len(data))
	var pre PrecreateResp
	err := d.exclusiveForm(ctx, "precreate", map[string]string{
		"path": target, "size": size, "isdir": "0", "autoinit": "1", "block_list": string(list),
	}, &pre)
	if err != nil {
		return err
	}
	verify := func(file File) error {
		if file.FsId <= 0 || file.Path != target || file.Size != int64(len(data)) {
			return exclusive.ErrInvalid
		}
		return nil
	}
	if pre.ReturnType == 2 {
		return verify(pre.File)
	}
	if pre.ReturnType != 1 || pre.Uploadid == "" || (pre.Path != "" && pre.Path != target) || len(pre.BlockList) > len(blocks) {
		return exclusive.ErrInvalid
	}
	endpoint := d.getUploadUrl(target, pre.Uploadid)
	if !strings.HasPrefix(endpoint, "https://") {
		return exclusive.ErrInvalid
	}
	reader := bytes.NewReader(data)
	seen := map[int]bool{}
	for _, i := range pre.BlockList {
		if i < 0 || i >= len(blocks) || seen[i] {
			return exclusive.ErrInvalid
		}
		seen[i] = true
		offset := i * chunk
		body, err := d.doUploadSlice(ctx, endpoint, map[string]string{
			"method": "upload", "access_token": d.AccessToken, "type": "tmpfile", "path": target,
			"uploadid": pre.Uploadid, "partseq": strconv.Itoa(i),
		}, name, reader, int64(offset), int64(min(chunk, len(data)-offset)))
		var part struct {
			MD5   string
			Errno int
			Code  int `json:"error_code"`
		}
		if err != nil || json.Unmarshal(body, &part) != nil || part.Code != 0 || part.Errno != 0 || !strings.EqualFold(part.MD5, blocks[i]) {
			return exclusive.ErrInvalid
		}
	}
	var file File
	if err = d.exclusiveForm(ctx, "create", map[string]string{
		"path": target, "size": size, "isdir": "0", "uploadid": pre.Uploadid, "block_list": string(list),
	}, &file); err != nil {
		return err
	}
	return verify(file)
}
