package aliyundrive_open

import (
	"context"
	"encoding/json"
	"net/http"
	"os"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/drivers/internal/exclusive"
	"github.com/alist-org/alist/v3/internal/model"
)

func (d *AliyundriveOpen) CanCreateExclusive() bool { return d.DriveId != "" }
func (d *AliyundriveOpen) SupportsExclusiveFile(name string, size int64) bool {
	return exclusive.ValidFile(name, size)
}

// No rapid upload or resumable state from the normal "ignore" path. A
// conflicting create may be a successful HTTP response containing the OLD ID.
func (d *AliyundriveOpen) exclusiveRequest(ctx context.Context, method string, body base.Json, out any) error {
	if err := d.wait(ctx, limiterOther); err != nil {
		return err
	}
	token := d.getAccessToken()
	if token == "" {
		return exclusive.ErrInvalid
	}
	res, err := base.NoRedirectClient.R().SetContext(ctx).SetAuthToken(token).SetBody(body).
		Post(API_URL + "/adrive/v1.0/openFile/" + method)
	if err != nil {
		return exclusive.ErrInvalid
	}
	var status struct {
		Exist bool
		Code  string
	}
	if json.Unmarshal(res.Body(), &status) == nil && (status.Exist || status.Code == "AlreadyExists") {
		return os.ErrExist
	}
	if err = exclusive.CheckStatus(res.StatusCode()); err != nil {
		return err
	}
	if status.Code != "" || json.Unmarshal(res.Body(), out) != nil {
		return exclusive.ErrInvalid
	}
	return nil
}

func (d *AliyundriveOpen) CreateExclusive(ctx context.Context, dir model.Obj, name string, data []byte) error {
	if !d.CanCreateExclusive() || dir.GetID() == "" || !d.SupportsExclusiveFile(name, int64(len(data))) {
		return exclusive.ErrInvalid
	}
	var created CreateResp
	err := d.exclusiveRequest(ctx, "create", base.Json{
		"drive_id": d.DriveId, "parent_file_id": dir.GetID(), "name": name, "type": "file", "size": len(data),
		"check_name_mode": "refuse", "part_info_list": makePartInfos(1),
	}, &created)
	if err != nil {
		return err
	}
	if created.FileId == "" || created.UploadId == "" || created.RapidUpload || len(created.PartInfoList) != 1 || created.PartInfoList[0].PartNumber != 1 {
		return exclusive.ErrInvalid
	}
	part := created.PartInfoList[0]
	h := http.Header{}
	if part.ContentType != "" {
		h.Set("Content-Type", part.ContentType)
	}
	if _, err = exclusive.Put(ctx, part.UploadUrl, data, h); err != nil {
		return err
	}
	var file File
	err = d.exclusiveRequest(ctx, "complete", base.Json{"drive_id": d.DriveId, "file_id": created.FileId, "upload_id": created.UploadId}, &file)
	if err != nil {
		return err
	}
	if file.FileId != created.FileId || fileToObj(file).GetName() != name || file.Size != int64(len(data)) ||
		(file.ParentFileId != "" && file.ParentFileId != dir.GetID()) || (file.DriveId != "" && file.DriveId != d.DriveId) {
		return exclusive.ErrInvalid
	}
	return nil
}
