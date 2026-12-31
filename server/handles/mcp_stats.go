package handles

import (
	"strconv"
	"strings"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/gin-gonic/gin"
)

// Registered only in the AuthAdmin group.
func mcpStatsPeriod(c *gin.Context) string {
	c.Header("Cache-Control", "no-store")
	period := c.DefaultQuery("period", "24h")
	if period != "24h" && period != "7d" {
		common.ErrorStrResp(c, "Invalid reporting period", 400)
		return ""
	}
	return period
}

func MCPStats(c *gin.Context) {
	period := mcpStatsPeriod(c)
	if period == "" {
		return
	}
	stats, err := db.ReadMCPStats(c.Request.Context(), period)
	if err != nil {
		common.ErrorStrResp(c, "Unable to read MCP statistics", 500)
		return
	}
	common.SuccessResp(c, stats)
}

func MCPAudit(c *gin.Context) {
	period := mcpStatsPeriod(c)
	if period == "" {
		return
	}
	before, err := strconv.ParseUint(c.DefaultQuery("before", "0"), 10, strconv.IntSize)
	filter := db.MCPAuditFilter{Period: period, Before: uint(before), Username: c.Query("username"), Tool: c.Query("tool"), Outcome: c.Query("outcome")}
	if err != nil || len(filter.Username) > 1024 || len(filter.Tool) > 48 || (filter.Tool != "" && !strings.HasPrefix(filter.Tool, "fs_")) {
		common.ErrorStrResp(c, "Invalid audit filter", 400)
		return
	}
	switch filter.Outcome {
	case "", "succeeded", "failed", "denied", "throttled":
	default:
		common.ErrorStrResp(c, "Invalid audit outcome", 400)
		return
	}
	filter.Source = c.Query("source")
	switch filter.Source {
	case "", "key", "http", "stdio":
	default:
		common.ErrorStrResp(c, "Invalid audit source", 400)
		return
	}
	if len(c.QueryArray("source")) > 1 {
		common.ErrorStrResp(c, "Ambiguous audit source", 400)
		return
	}
	if values, present := c.GetQueryArray("key_id"); present {
		id, err := strconv.ParseUint(values[0], 10, strconv.IntSize-1)
		if len(values) != 1 || err != nil || id == 0 || (filter.Source != "" && filter.Source != "key") {
			common.ErrorStrResp(c, "Invalid audit key ID", 400)
			return
		}
		filter.Source, filter.KeyID = "key", uint(id)
	}
	rows, next, err := db.ReadMCPAudit(c.Request.Context(), filter)
	if err != nil {
		common.ErrorStrResp(c, "Unable to read MCP audit records", 500)
		return
	}
	common.SuccessResp(c, gin.H{"entries": rows, "next": next})
}
