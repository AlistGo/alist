package handles

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/drivers/micloud"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
)

// Explicit allowlist used for both /get and /list.
type cloudOptions struct {
	RootFolderID      string `json:"root_folder_id"`
	UploadConcurrency int    `json:"upload_concurrency,omitempty"`
	UserID            string `json:"user_id,omitempty"`
}

func hideCloudCredentials(storage *model.Storage) {
	if storage.Driver != "MiCloud" {
		return
	}
	var opts cloudOptions
	if json.Unmarshal([]byte(storage.Addition), &opts) != nil {
		storage.Addition = "{}"
		return
	}
	raw, _ := json.Marshal(opts)
	storage.Addition = string(raw)
}

// The browser can provide a manual pass token, but never a service session or device state.
type cloudForm struct {
	cloudOptions
	PassToken string `json:"pass_token"`
}

func applyCloudLogin(c *gin.Context, req *storageSaveRequest, editing bool) bool {
	if req.Driver != "MiCloud" {
		if req.CloudLoginID != "" {
			common.ErrorStrResp(c, "this sign-in session cannot be used with this driver", http.StatusBadRequest)
			return false
		}
		return true
	}
	var form cloudForm
	if editing != (req.ID != 0) || (req.Addition != "" && json.Unmarshal([]byte(req.Addition), &form) != nil) {
		common.ErrorStrResp(c, "invalid storage settings", http.StatusBadRequest)
		return false
	}
	var old micloud.Addition
	if editing {
		storage, err := db.GetStorageById(req.ID)
		if err != nil || storage.Driver != req.Driver || json.Unmarshal([]byte(storage.Addition), &old) != nil {
			common.ErrorStrResp(c, "cannot read the saved Xiaomi Cloud settings", http.StatusBadRequest)
			return false
		}
	}
	// Partial edits must never silently widen a subfolder mount to the entire drive.
	form.RootFolderID = strings.TrimSpace(form.RootFolderID)
	if form.RootFolderID == "" {
		form.RootFolderID = old.RootFolderID
	}
	if form.UploadConcurrency == 0 {
		form.UploadConcurrency = old.UploadConcurrency
	}
	addition := micloud.Addition{UploadConcurrency: form.UploadConcurrency}
	addition.RootFolderID = form.RootFolderID
	if req.CloudLoginID != "" {
		cloudLogins.Lock()
		s := cloudLogins.sessions[req.CloudLoginID]
		if s != nil && s.owner == c.GetString("device_key") && s.status == "authorized" &&
			s.storageID == req.ID && time.Now().Before(s.expires) {
			s.status, addition.Credentials = "saving", s.grant
		}
		cloudLogins.Unlock()
		if addition.PassToken == "" {
			common.ErrorStrResp(c, "the sign-in is not finished or has expired, sign in again", http.StatusConflict)
			return false
		}
	} else {
		user, pass := strings.TrimSpace(form.UserID), strings.TrimSpace(form.PassToken)
		switch {
		case pass == "" && old.PassToken != "" && (user == "" || old.UserID == user):
			addition.Credentials = old.Credentials
		case user != "" && pass != "":
			addition.Credentials = micloud.Credentials{UserID: user, PassToken: pass}
		default:
			common.ErrorStrResp(c, "sign in with a Xiaomi account, or enter the User ID and Pass Token", http.StatusBadRequest)
			return false
		}
	}
	raw, _ := json.Marshal(addition)
	req.Addition = string(raw)
	return true
}

func finishCloudLogin(id string, saved bool) {
	if id == "" {
		return
	}
	cloudLogins.Lock()
	defer cloudLogins.Unlock()
	if s := cloudLogins.sessions[id]; s != nil && s.status == "saving" {
		if saved {
			s.removeLocked()
		} else {
			s.status = "authorized"
		}
	}
}
