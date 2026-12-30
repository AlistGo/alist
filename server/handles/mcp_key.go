package handles

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func mcpKeyOwner(c *gin.Context) *model.User {
	user := c.MustGet("user").(*model.User)
	if target := c.Param("uid"); target != "" {
		if !user.IsAdmin() {
			common.ErrorStrResp(c, "Administrator required", 403)
			return nil
		}
		id, err := strconv.ParseUint(target, 10, strconv.IntSize)
		if err != nil || id == 0 {
			common.ErrorStrResp(c, "Invalid user ID", 400)
			return nil
		}
		user, err = db.GetUserById(uint(id))
		if err != nil {
			common.ErrorStrResp(c, "User not found", 404)
			return nil
		}
	}
	if user.IsGuest() {
		common.ErrorStrResp(c, "Guest users cannot own MCP keys", 403)
		return nil
	}
	return user
}

func ListMCPKeys(c *gin.Context) {
	owner := mcpKeyOwner(c)
	if owner == nil {
		return
	}
	keys, err := db.ListMCPKeys(owner.ID)
	if err != nil {
		common.ErrorStrResp(c, "Failed to list MCP keys", 500)
		return
	}
	common.SuccessResp(c, keys)
}

func CreateMCPKey(c *gin.Context) {
	owner := mcpKeyOwner(c)
	if owner == nil {
		return
	}
	var req struct {
		Label     string     `json:"label" binding:"max=128"`
		ExpiresAt *time.Time `json:"expires_at"`
	}
	if c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil {
			common.ErrorStrResp(c, "Invalid label or expiry", 400)
			return
		}
	}
	if req.ExpiresAt != nil {
		if !req.ExpiresAt.After(time.Now()) {
			common.ErrorStrResp(c, "Expiry must be in the future", 400)
			return
		}
		utc := req.ExpiresAt.UTC()
		req.ExpiresAt = &utc
	}
	key := &model.MCPKey{UserID: owner.ID, Label: strings.TrimSpace(req.Label), ExpiresAt: req.ExpiresAt}
	token, err := db.CreateMCPKey(key)
	if err != nil {
		common.ErrorStrResp(c, "Failed to create MCP key", 500)
		return
	}
	c.Header("Cache-Control", "no-store")
	common.SuccessResp(c, gin.H{"key": token, "metadata": key})
}

func RevokeMCPKey(c *gin.Context) {
	owner := mcpKeyOwner(c)
	if owner == nil {
		return
	}
	id, err := strconv.ParseUint(c.Param("id"), 10, strconv.IntSize)
	if err != nil || id == 0 {
		common.ErrorStrResp(c, "Invalid key ID", 400)
		return
	}
	if err := db.RevokeMCPKey(owner.ID, uint(id)); err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			common.ErrorStrResp(c, "MCP key not found", 404)
		} else {
			common.ErrorStrResp(c, "Failed to revoke MCP key", 500)
		}
		return
	}
	common.SuccessResp(c)
}
