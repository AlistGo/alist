package mcp

import (
	"path"
	"slices"
	"strings"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/mark3labs/mcp-go/mcp"
	sdk "github.com/mark3labs/mcp-go/server"
)

const organizeLimit = 10

func isOrganization(op string) bool {
	return op == "rename" || op == "move" || op == "organize"
}

func registerOrganizationTools(s *sdk.MCPServer) {
	const limits = " Proposals only. Review every path in AList Manage > MCP > Review tasks. 1-10 regular files. Each file stays on its mount (Local on one filesystem, AliyundriveOpen or BaiduNetdisk). Existing folders only. 360AIYunPan, 115 Cloud and 115 Open are preview_only: check paths and conflicts without creating an approval task. A blocked batch cannot execute. No overwrite or automatic retry."
	sources := func(options ...mcp.PropertyOption) mcp.ToolOption {
		return mcp.WithArray("sources", append(options, mcp.MinItems(1), mcp.MaxItems(organizeLimit), mcp.WithStringItems(), mcp.Description("Explicit account-relative file paths beginning with /"))...)
	}
	s.AddTool(mcp.NewTool("fs_plan_rename",
		mcp.WithDescription("Propose renaming files in place. Choose either items (explicit path and new basename pairs) or sources and a single rule. Rules keep extensions and use the exact sources order for numbering. A missing keyword, unchanged name, invalid result or conflict blocks the entire batch."+limits),
		mcp.WithArray("items", mcp.MinItems(1), mcp.MaxItems(organizeLimit), mcp.Items(map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"path", "name"},
			"properties": map[string]any{"path": map[string]string{"type": "string"}, "name": map[string]string{"type": "string"}},
		})), sources(), renameRuleOption(), mcp.WithSchemaAdditionalProperties(false)), toolHandlerWithAuth(planWrite))
	s.AddTool(mcp.NewTool("fs_plan_move",
		mcp.WithDescription("Propose moving files to dst_dir without changing their names."+limits),
		sources(mcp.Required()), mcp.WithString("dst_dir", mcp.Required())), toolHandlerWithAuth(planWrite))
	fields := map[string]any{}
	for _, kind := range organizeCategories {
		fields[kind] = map[string]string{"type": "string"}
	}
	s.AddTool(mcp.NewTool("fs_plan_organize",
		mcp.WithDescription("Propose sorting explicit files using metadata only. Choose folders (category mapping, other means unknown types), rules (combine category, extension, filename, size and UTC modification dates), or dst_dir for month-only sorting. No match, overlapping rules or unknown required dates block the whole batch. Rule numbers start at 1."+limits),
		sources(mcp.Required()), mcp.WithObject("folders", mcp.Properties(fields), mcp.MinProperties(1), mcp.AdditionalProperties(false)),
		mcp.WithBoolean("by_month", mcp.Description("Append YYYY/MM from each file's UTC modification date. Missing folders block the sort. Submit any mkdir_requests separately via fs_plan_mkdir, wait for owner approval and success, then propose the sort again.")),
		mcp.WithString("dst_dir", mcp.Description("Existing base folder. Only with by_month=true instead of folders or rules.")),
		organizeRulesOption(), mcp.WithSchemaAdditionalProperties(false)), toolHandlerWithAuth(planWrite))
}

func fileCategory(name string) string {
	switch utils.Ext(name) {
	case "pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "odt", "ods", "odp", "rtf", "epub", "txt", "md", "markdown", "csv", "json":
		return "document"
	case "zip", "7z", "rar", "gz", "bz2", "tar", "xz", "zst", "tgz":
		return "archive"
	}
	switch utils.GetFileType(name) {
	case conf.IMAGE:
		return "image"
	case conf.AUDIO:
		return "audio"
	case conf.VIDEO:
		return "video"
	case conf.TEXT:
		return "document"
	}
	return "other"
}

func organizationItems(req mcp.CallToolRequest, op string) ([]PlanItem, string) {
	var items []PlanItem
	if op == "rename" {
		rows, ok := req.GetArguments()["items"].([]any)
		if !ok || len(req.GetArguments()) != 1 || len(rows) == 0 || len(rows) > organizeLimit {
			return nil, "INVALID_RENAME"
		}
		for _, row := range rows {
			pair, ok := row.(map[string]any)
			source, _ := pair["path"].(string)
			name, _ := pair["name"].(string)
			if !ok || len(pair) != 2 || !safePlanPath(source) || utils.ValidateNameComponent(name) != nil {
				return nil, "INVALID_RENAME"
			}
			items = append(items, PlanItem{Source: source, Target: path.Join(path.Dir(source), name)})
		}
	} else {
		sources, err := req.RequireStringSlice("sources")
		if err != nil || len(sources) == 0 || len(sources) > organizeLimit {
			return nil, "INVALID_SOURCES"
		}
		dir := req.GetString("dst_dir", "")
		var folders map[string]any
		if op == "organize" {
			folders, _ = req.GetArguments()["folders"].(map[string]any)
			if len(folders) == 0 {
				return nil, "INVALID_FOLDERS"
			}
			for k, v := range folders {
				if !slices.Contains(organizeCategories, k) {
					return nil, "INVALID_FOLDERS"
				}
				if folder, ok := v.(string); !ok || !safePlanPath(folder) {
					return nil, "INVALID_FOLDERS"
				}
			}
		} else if op != "move" || !safePlanPath(dir) {
			return nil, "INVALID_MOVE"
		}
		for _, source := range sources {
			if !safePlanPath(source) {
				return nil, "INVALID_PATH"
			}
			category := ""
			if op == "organize" {
				category = fileCategory(path.Base(source))
				dir, _ = folders[category].(string)
				if dir == "" {
					return nil, "MISSING_FOLDER_" + strings.ToUpper(category)
				}
			}
			items = append(items, PlanItem{Source: source, Target: path.Join(dir, path.Base(source)), Category: category})
		}
	}
	for _, item := range items {
		if !safePlanPath(item.Target) || item.Source == "/" || !strings.HasPrefix(item.Source, "/") || !strings.HasPrefix(item.Target, "/") {
			return nil, "INVALID_PATH"
		}
	}
	return items, ""
}
