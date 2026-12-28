package handles

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func MCPAccessRules(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if c.Request.Method == http.MethodGet {
		kind, name := c.Query("kind"), c.Query("name")
		before, err := strconv.ParseUint(c.DefaultQuery("before", "0"), 10, strconv.IntSize)
		if err != nil || len(name) > 1024 || (kind != "site" && kind != "user" && kind != "role") {
			common.ErrorStrResp(c, "Invalid policy filter", 400)
			return
		}
		rows, next, err := db.ListMCPAccess(kind, name, uint(before))
		if err != nil {
			common.ErrorStrResp(c, "Unable to load MCP policies", 500)
			return
		}
		common.SuccessResp(c, gin.H{"entries": rows, "next": next})
		return
	}
	var input struct {
		Kind       string   `json:"kind"`
		SubjectID  *uint    `json:"subject_id"`
		Revision   *uint    `json:"revision"`
		Mode       string   `json:"mode"`
		Operations []string `json:"operations"`
		Quota      *struct {
			PerMinute *uint `json:"per_minute"`
			PerDay    *uint `json:"per_day"`
		} `json:"quota"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF || input.SubjectID == nil || input.Revision == nil {
		common.ErrorStrResp(c, "Invalid MCP policy", 400)
		return
	}
	rule := model.MCPAccessRule{Kind: input.Kind, SubjectID: *input.SubjectID, Revision: *input.Revision, Mode: input.Mode, Operations: input.Operations}
	if q := input.Quota; q != nil {
		if q.PerMinute == nil || q.PerDay == nil {
			common.ErrorStrResp(c, "Invalid MCP quota", 400)
			return
		}
		rule.Quota = model.MCPQuota{PerMinute: *q.PerMinute, PerDay: *q.PerDay}
	}
	if err := db.SaveMCPAccess(rule, input.Quota != nil); err != nil {
		switch {
		case errors.Is(err, gorm.ErrInvalidData):
			common.ErrorStrResp(c, "Invalid MCP policy", 400)
		case errors.Is(err, db.ErrMCPAccessChanged), errors.Is(err, gorm.ErrRecordNotFound):
			common.ErrorStrResp(c, "Policy changed, refresh and try again", 409)
		default:
			common.ErrorStrResp(c, "Unable to save MCP policy", 500)
		}
		return
	}
	common.SuccessResp(c, nil)
}
