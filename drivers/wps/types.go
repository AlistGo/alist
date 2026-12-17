package wps

import (
	"path"
	"strconv"
	"time"

	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
)

type loginState struct {
	AccountNum       int   `json:"account_num"`
	UserID           int64 `json:"userid"`
	CompanyID        int64 `json:"companyid"`
	CurrentCompanyID int64 `json:"current_companyid"`
	IsCompanyAccount *bool `json:"is_company_account"`
}

type groupInfo struct {
	ID      int64  `json:"id"`       // Personal
	GroupID int64  `json:"group_id"` // WPS 365
	Name    string `json:"name"`
}

type fileInfo struct {
	ID      int64  `json:"id"`
	GroupID int64  `json:"groupid"`
	Name    string `json:"fname"`
	Size    int64  `json:"fsize"`
	Type    string `json:"ftype"`
	Ctime   int64  `json:"ctime"`
	Mtime   int64  `json:"mtime"`
	Deleted bool   `json:"deleted"`
	Perms   struct {
		Download int `json:"download"`
	} `json:"file_perms_acl"`
}

// The virtual root has no group. A group is a directory with parent ID 0
// for WPS operations. Only real files and folders have a nonzero file ID.
type Obj struct {
	model.Object
	GroupID     int64
	FileID      int64
	CanDownload bool
}

func (f fileInfo) object(parent *Obj, personal bool) *Obj {
	if f.GroupID == 0 {
		f.GroupID = parent.GroupID
	}
	folder := f.Type == "folder"
	return &Obj{
		Object: model.Object{
			ID:       strconv.FormatInt(f.ID, 10),
			Path:     path.Join(parent.Path, f.Name),
			Name:     f.Name,
			Size:     f.Size,
			IsFolder: folder,
			Modified: time.Unix(f.Mtime, 0),
			Ctime:    time.Unix(f.Ctime, 0),
		},
		FileID: f.ID, GroupID: f.GroupID,
		CanDownload: !folder && (personal || f.Perms.Download != 0),
	}
}

func unwrap(obj model.Obj) (*Obj, error) {
	for {
		switch v := obj.(type) {
		case *Obj:
			if v == nil {
				return nil, errs.NotSupport
			}
			return v, nil
		case model.ObjUnwrap:
			obj = v.Unwrap()
		default:
			return nil, errs.NotSupport
		}
	}
}

func destination(obj model.Obj) (*Obj, error) {
	node, err := unwrap(obj)
	if err != nil || !node.IsDir() || node.GroupID == 0 {
		return nil, errs.NotSupport
	}
	return node, nil
}
