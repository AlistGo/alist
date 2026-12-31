package handles

import (
	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/alist-org/alist/v3/server/mcp"
	"github.com/gin-gonic/gin"
)

func MCPConsent(c *gin.Context) {
	u := mcpPersonalLogin(c)
	if u == nil {
		return
	}
	var input struct {
		Request  string `json:"request"`
		Decision string `json:"decision"`
		KeyID    uint   `json:"key_id"`
		Revision uint   `json:"revision"`
	}
	if c.ShouldBindJSON(&input) != nil {
		common.ErrorStrResp(c, "Invalid request", 400)
		return
	}
	response, ok := mcp.Consent(c.Request.Context(), u, input.Request, input.Decision, input.KeyID, input.Revision)
	if !ok {
		common.ErrorStrResp(c, "Authorization request unavailable", 400)
		return
	}
	common.SuccessResp(c, response)
}

func mcpPersonalLogin(c *gin.Context) *model.User {
	c.Header("Cache-Control", "no-store")
	owner := mcpKeyOwner(c)
	if owner == nil {
		return nil
	}
	claims, err := common.ParseToken(c.GetHeader("Authorization"))
	if err != nil || claims.Username != owner.Username || c.Param("uid") != "" {
		common.ErrorStrResp(c, "Owner login required", 403)
		return nil
	}
	return owner
}

func RotateMCPKey(c *gin.Context) {
	u := mcpPersonalLogin(c)
	if u == nil {
		return
	}
	id, rev, ok := updateID(c)
	if !ok {
		return
	}
	var body struct {
		Grace *bool `json:"grace"`
	}
	if c.ShouldBindJSON(&body) != nil || body.Grace == nil {
		common.ErrorStrResp(c, "Select a rotation mode", 400)
		return
	}
	keys, err := db.ListMCPKeys(u.ID)
	if err != nil {
		common.ErrorStrResp(c, "Key lookup failed", 500)
		return
	}
	for _, k := range keys {
		if k.ID != id {
			continue
		}
		if !allowMCPKey(c, u, k.PolicyVersion, nil) {
			return
		}
		token, err := db.RotateMCPKey(u.ID, id, rev, *body.Grace)
		if err != nil {
			alertResponse(c, err)
			return
		}
		logKeyChange(c, u.ID, id, "rotate")
		common.SuccessResp(c, gin.H{"key": token})
		return
	}
	common.ErrorStrResp(c, "Key unavailable", 404)
}

// Never return task drafts, file paths, account profiles or secret material.
func MCPNotifications(c *gin.Context) {
	u := mcpPersonalLogin(c)
	if u == nil {
		return
	}
	ctx := c.Request.Context()
	rules, err := db.ReadMCPAlertRules(ctx)
	if err != nil {
		common.ErrorStrResp(c, "Rules unavailable", 500)
		return
	}
	name := u.Username
	if u.IsAdmin() {
		name = ""
	} else if name == "" {
		common.ErrorStrResp(c, "Account unavailable", 403)
		return
	}
	keys, next, err := db.ListAdminMCPKeys(ctx, rules, name, "active", "pending", 0)
	if err != nil {
		common.ErrorStrResp(c, "Alerts unavailable", 500)
		return
	}
	notices := []gin.H{}
	for _, k := range keys {
		if k.Review == nil || (!u.IsAdmin() && k.UserID != u.ID) {
			continue
		}
		notices = append(notices, gin.H{"id": k.ID, "label": k.Label, "username": k.Username, "alerts": k.Alerts, "handled": k.Review.Handled, "version": k.Review.Version})
	}
	tasks, err := mcp.ListTasks(u.ID)
	if err != nil {
		common.ErrorStrResp(c, "Tasks unavailable", 500)
		return
	}
	common.SuccessResp(c, gin.H{"alerts": notices, "more": next != 0, "tasks": tasks})
}
