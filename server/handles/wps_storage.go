package handles

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/alist-org/alist/v3/drivers/wps"
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
)

// The WPS cookie never goes to the browser; a blank cookie keeps the saved one.

func hideWPSCookie(storage *model.Storage) {
	if storage.Driver != "WPS" {
		return
	}
	var addition wps.Addition
	if json.Unmarshal([]byte(storage.Addition), &addition) != nil {
		storage.Addition = "{}"
		return
	}
	addition.Cookie = ""
	data, _ := json.Marshal(addition)
	storage.Addition = string(data)
}

func applyWPSLogin(c *gin.Context, req *storageSaveRequest, editing bool) bool {
	if req.Driver != "WPS" {
		return true
	}
	var saved wps.Addition
	if editing && req.ID != 0 {
		old, err := db.GetStorageById(req.ID)
		if err != nil || old.Driver != "WPS" || json.Unmarshal([]byte(old.Addition), &saved) != nil {
			common.ErrorStrResp(c, "cannot read the saved WPS storage", http.StatusBadRequest)
			return false
		}
	}
	addition := saved
	if req.Addition != "" && json.Unmarshal([]byte(req.Addition), &addition) != nil {
		common.ErrorStrResp(c, "invalid WPS storage settings", http.StatusBadRequest)
		return false
	}
	// A partial edit or a fresh scan must not widen a subfolder mount.
	// An explicit "/" still selects the entire drive.
	if strings.TrimSpace(addition.RootFolderPath) == "" {
		addition.RootFolderPath = saved.RootFolderPath
	}
	// A finished sign-in (login_id) already put its cookie in req.Addition.
	if strings.TrimSpace(addition.Cookie) == "" {
		addition.Cookie = saved.Cookie
	}
	if strings.TrimSpace(addition.Cookie) == "" {
		common.ErrorStrResp(c, "sign in with the WPS QR code or enter a Cookie", http.StatusBadRequest)
		return false
	}
	raw, _ := json.Marshal(addition)
	req.Addition = string(raw)
	return true
}
