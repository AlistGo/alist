package google_drive

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/errs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/quota"
	"github.com/go-resty/resty/v2"
)

func (d *GoogleDrive) GetQuota(ctx context.Context) (model.StorageQuota, error) {
	if err := ctx.Err(); err != nil {
		return model.StorageQuota{}, err
	}
	// Drive about reports the signed-in user's quota, never a shared drive's.
	if d.RootFolderID != "" && d.RootFolderID != "root" {
		var root struct {
			DriveID string `json:"driveId"`
			ID      string `json:"id"`
			Owned   *bool  `json:"ownedByMe"`
		}
		_, err := d.request("https://www.googleapis.com/drive/v3/files/"+url.PathEscape(d.RootFolderID), http.MethodGet, func(r *resty.Request) {
			r.QueryParam.Del("includeItemsFromAllDrives")
			r.SetContext(ctx).SetQueryParams(map[string]string{"fields": "id,driveId,ownedByMe", "supportsAllDrives": "true"})
		}, &root)
		if err != nil {
			return model.StorageQuota{}, err
		}
		if root.ID == "" || root.DriveID != "" || root.Owned == nil || !*root.Owned {
			return model.StorageQuota{}, errs.NotSupport
		}
	}
	var resp struct {
		Data struct {
			Total json.Number `json:"limit"`
			Used  json.Number `json:"usage"`
		} `json:"storageQuota"`
	}
	_, err := d.request("https://www.googleapis.com/drive/v3/about", http.MethodGet, func(r *resty.Request) {
		r.QueryParam.Del("includeItemsFromAllDrives")
		r.QueryParam.Del("supportsAllDrives")
		r.SetContext(ctx).SetQueryParam("fields", "storageQuota")
	}, &resp)
	if err != nil {
		return model.StorageQuota{}, err
	}
	return quota.Parse(resp.Data.Total, resp.Data.Used)
}

var _ driver.Quota = (*GoogleDrive)(nil)
