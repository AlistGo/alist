package handles

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/alist-org/alist/v3/server/mcp"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Both endpoints are registered exclusively under AuthAdmin.
func ListAdminMCPKeys(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	before, err := strconv.ParseUint(c.DefaultQuery("before", "0"), 10, strconv.IntSize)
	username, state := c.Query("username"), c.Query("state")
	if err != nil || len(username) > 1024 {
		common.ErrorStrResp(c, "Invalid key filter", 400)
		return
	}
	switch state {
	case "", "active", "paused", "expired", "disabled":
	default:
		common.ErrorStrResp(c, "Invalid key status", 400)
		return
	}
	alert := c.Query("alert")
	if len(c.QueryArray("alert")) > 1 {
		common.ErrorStrResp(c, "Ambiguous key alert filter", 400)
		return
	}
	switch alert {
	case "", "any", "pending", "handled", "failures", "throttles", "idle", "expiring":
	default:
		common.ErrorStrResp(c, "Invalid key alert", 400)
		return
	}
	rules, err := db.ReadMCPAlertRules(c.Request.Context())
	if err != nil {
		common.ErrorStrResp(c, "Unable to load MCP alert rules", 500)
		return
	}
	keys, next, err := db.ListAdminMCPKeys(c.Request.Context(), rules, username, state, alert, uint(before))
	if err != nil {
		common.ErrorStrResp(c, "Unable to list MCP keys", 500)
		return
	}
	common.SuccessResp(c, gin.H{"entries": keys, "next": next, "alert_rules": rules})
}

func RevokeSelectedMCPKeys(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	var req struct {
		Keys []db.MCPKeySelection `json:"keys"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || len(req.Keys) == 0 || len(req.Keys) > db.AdminKeyPageSize {
		common.ErrorStrResp(c, "Invalid key selection", 400)
		return
	}
	seen := make(map[uint]bool, len(req.Keys))
	for _, key := range req.Keys {
		if key.ID == 0 || key.UserID == 0 || seen[key.ID] || key.Revision == nil {
			common.ErrorStrResp(c, "Invalid key selection", 400)
			return
		}
		seen[key.ID] = true
	}
	if err := db.RevokeSelectedMCPKeys(req.Keys); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			common.ErrorStrResp(c, "Selection changed. Refresh and select the keys again.", 409)
		} else {
			common.ErrorStrResp(c, "Unable to revoke MCP keys", 500)
		}
		return
	}
	for _, key := range req.Keys {
		mcp.LogActivity(key.UserID, key.ID, "admin_revoke", "succeeded", "")
	}
	common.SuccessResp(c, nil)
}
