package handles

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/alist-org/alist/v3/server/mcp"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func decodeAlert(c *gin.Context, data any) bool {
	c.Header("Cache-Control", "no-store")
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(data) != nil || dec.Decode(new(any)) != io.EOF {
		common.ErrorStrResp(c, "Invalid MCP alert request", 400)
		return false
	}
	return true
}

func alertResponse(c *gin.Context, err error) {
	switch {
	case err == nil:
		common.SuccessResp(c, nil)
	case errors.Is(err, gorm.ErrInvalidData):
		common.ErrorStrResp(c, "Invalid MCP alert request", 400)
	case errors.Is(err, db.ErrAlertChanged), errors.Is(err, gorm.ErrRecordNotFound):
		common.ErrorStrResp(c, "Alerts changed, refresh and try again", 409)
	default:
		common.ErrorStrResp(c, "Unable to save MCP alerts", 500)
	}
}

func SaveMCPAlertRules(c *gin.Context) {
	var body struct {
		db.MCPKeyAlertRules
		Revision *uint `json:"revision"`
	}
	if !decodeAlert(c, &body) {
		return
	}
	if body.Revision == nil {
		alertResponse(c, gorm.ErrInvalidData)
		return
	}
	rules := body.MCPKeyAlertRules
	rules.Revision = *body.Revision
	alertResponse(c, db.SaveMCPAlertRules(c.Request.Context(), rules))
}

func ReviewMCPAlerts(c *gin.Context) {
	var body db.MCPAlertDecision
	if !decodeAlert(c, &body) {
		return
	}
	err := db.ReviewMCPAlerts(c.Request.Context(), body)
	if err == nil {
		action := "admin_handle_alert"
		if len(body.Handled) == 0 {
			action = "admin_reopen_alert"
		}
		mcp.LogActivity(body.UserID, body.KeyID, action, "succeeded", "")
	}
	alertResponse(c, err)
}
