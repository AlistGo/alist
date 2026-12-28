package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/mark3labs/mcp-go/mcp"
	log "github.com/sirupsen/logrus"
)

type Activity struct {
	model.MCPActivity
	Path string `json:"path,omitempty"`
}

func activityBinding(row model.MCPActivity) []byte {
	return []byte(fmt.Sprintf("%d/%d/%s/%s", row.UserID, row.KeyID, row.Action, row.Outcome))
}

// Record only server-selected identifiers. Never log request bodies, searches,
// tool responses, exception details or paths from failed requests.
func LogActivity(owner, key uint, action, outcome, location string) {
	row := model.MCPActivity{UserID: owner, KeyID: key, Action: action, Outcome: outcome, CreatedAt: time.Now().UTC()}
	if location != "" && len(location) <= 1024 && canonical(location) && !strings.Contains(location, model.MCPKeyPrefix) {
		if c, err := storageCipher("alist/mcp/activity/v1"); err == nil {
			row.Location = c.Seal(nil, nil, []byte(location), activityBinding(row))
		}
	}
	if db.AppendMCPActivity(&row) != nil {
		log.Warn("MCP activity could not be saved")
	}
}

func ListActivity(owner, before uint) ([]Activity, uint, error) {
	rows, err := db.ListMCPActivity(owner, before)
	if err != nil {
		return nil, 0, err
	}
	next := uint(0)
	if len(rows) > 50 {
		rows = rows[:50]
		next = rows[49].ID
	}
	out := make([]Activity, 0, len(rows))
	c, err := storageCipher("alist/mcp/activity/v1")
	for _, row := range rows {
		item := Activity{MCPActivity: row}
		if err == nil && len(row.Location) > 0 {
			if path, e := c.Open(nil, nil, row.Location, activityBinding(row)); e == nil {
				item.Path = string(path)
			}
		}
		out = append(out, item)
	}
	return out, next, nil
}

func recordToolCall(ctx context.Context, owner uint, started time.Time, req mcp.CallToolRequest, result *mcp.CallToolResult, err error) {
	now := time.Now().UTC()
	name := req.Params.Name
	event := model.MCPCall{UserID: owner, Tool: name, Source: "http", CreatedAt: now, DurationMS: time.Since(started).Milliseconds()}
	state, location := "failed", ""
	if err == nil && result != nil && !result.IsError {
		state = "succeeded"
		switch name {
		case "fs_move", "fs_copy":
			location = req.GetString("src_dir", "")
		case "fs_remove":
			location = req.GetString("dir", "")
		case "fs_plan_copy", "fs_plan_text", "fs_plan_rename", "fs_plan_move", "fs_plan_organize", "fs_plan_mkdir":
			state = "blocked"
			if plan, ok := result.StructuredContent.(Plan); ok && plan.State == "pending" && len(plan.Items) > 0 {
				state, location = "pending", plan.Items[0].Target
			} else if preview, ok := result.StructuredContent.(map[string]any); ok && preview["state"] == "existing" {
				state = "existing"
			}
		case "fs_task_status":
		default:
			location = req.GetString("path", "")
		}
	} else if result != nil && len(result.Content) > 0 {
		if msg, ok := result.Content[0].(mcp.TextContent); ok {
			switch msg.Text {
			case "DAILY_QUOTA_EXCEEDED":
				state = "throttled"
				event.LimitKind = "day"
			case "RATE_LIMITED":
				state = "throttled"
				event.LimitKind = "minute"
			case "FORBIDDEN", "permission denied", "NOT_FOUND", "ACCESS_EXPIRED",
				"MCP access not permitted", "MCP manage not permitted", "permission denied for this operation":
				state = "denied"
			}
		}
	}
	// Personal activity can contain an encrypted path. The admin projection
	// never receives that field, and includes non-key HTTP and STDIO calls.
	if key := identity(ctx); key != nil {
		event.KeyID, event.Source = key.ID, "key"
		LogActivity(owner, key.ID, name, state, location)
	} else if ctx.Value(stdioKey) == true {
		event.Source = "stdio"
	}
	switch state {
	case "existing", "pending":
		event.Outcome = "succeeded"
	case "blocked":
		event.Outcome = "denied"
	default:
		event.Outcome = state
	}
	if db.RecordMCPEvent(&event) != nil {
		log.Warn("MCP call statistics could not be saved")
	}
}
