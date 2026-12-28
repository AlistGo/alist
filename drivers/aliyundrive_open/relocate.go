package aliyundrive_open

import (
	"context"
	"errors"
	"os"

	"github.com/alist-org/alist/v3/drivers/base"
	"github.com/alist-org/alist/v3/drivers/internal/exclusive"
	"github.com/alist-org/alist/v3/internal/driver"
)

var _ driver.ExclusiveRelocator = (*AliyundriveOpen)(nil)

func (d *AliyundriveOpen) CanRelocateExclusive() bool { return d.DriveId != "" }

func (d *AliyundriveOpen) RelocationVersion(ctx context.Context, r driver.Relocation) (string, error) {
	if !d.CanRelocateExclusive() || r.SourceDir.GetID() == "" || r.TargetDir.GetID() == "" {
		return "", os.ErrInvalid
	}
	return exclusive.RelocationVersion(r, d.DriveId, r.SourceDir.GetID() == r.TargetDir.GetID())
}

// Check by ID, including the actual parent. A file ID alone can remain valid
// after another client moves the file outside the reviewed subtree.
func (d *AliyundriveOpen) verifyLocation(ctx context.Context, r driver.Relocation, after bool) error {
	var f File
	err := d.exclusiveRequest(ctx, "get", base.Json{"drive_id": d.DriveId, "file_id": r.Source.GetID()}, &f)
	if err != nil {
		return exclusive.ErrInvalid
	}
	name, parent := r.Source.GetName(), r.SourceDir.GetID()
	if after {
		name, parent = r.TargetName, r.TargetDir.GetID()
	}
	obj := fileToObj(f)
	if f.Type != "file" || f.DriveId != d.DriveId || f.FileId != r.Source.GetID() || f.ParentFileId != parent ||
		obj.GetName() != name || f.Size != r.Source.GetSize() || obj.GetHash().String() != r.Source.GetHash().String() ||
		(!after && !obj.ModTime().Equal(r.Source.ModTime())) {
		return os.ErrInvalid
	}
	return nil
}

// Never call the ordinary Move/Rename paths: they may remove duplicate files.
// Submit once, reject duplicate receipts and verify the same ID at its target.
func (d *AliyundriveOpen) RelocateExclusive(ctx context.Context, r driver.Relocation, expected string) error {
	stamp, err := d.RelocationVersion(ctx, r)
	if err != nil || expected == "" || stamp != expected {
		return os.ErrInvalid
	}
	if err = d.verifyLocation(ctx, r, false); err != nil {
		return err
	}
	body := base.Json{"drive_id": d.DriveId, "file_id": r.Source.GetID(), "check_name_mode": "refuse"}
	method := "move"
	if r.SourceDir.GetID() == r.TargetDir.GetID() {
		method = "update"
		body["name"] = r.TargetName
	} else {
		body["to_parent_file_id"] = r.TargetDir.GetID()
	}
	var receipt struct {
		MoveOrCopyResp
		AsyncTaskID string `json:"async_task_id"`
	}
	err = d.exclusiveRequest(ctx, method, body, &receipt)
	if errors.Is(err, os.ErrExist) {
		return os.ErrExist
	}
	if err != nil || receipt.AsyncTaskID != "" || receipt.FileID != r.Source.GetID() ||
		(receipt.DriveID != "" && receipt.DriveID != d.DriveId) || d.verifyLocation(ctx, r, true) != nil {
		return driver.ErrRelocationUnconfirmed
	}
	return nil
}
