package mcp

import (
	"context"
	"index/suffixarray"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/mark3labs/mcp-go/mcp"
)

func searchContent(ctx context.Context, u *model.User, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	const maxFile = 256 << 10
	key, p := identity(ctx), policy(ctx)
	if key == nil || p == nil || !p.Analyze || !p.ReadText {
		return toolError("FORBIDDEN")
	}
	folder := req.GetString("path", "")
	query := req.GetString("keywords", "")
	depth, ok := number(req, "max_depth", 1, 4)
	if !ok || !canonical(folder) || len(query) > 256 || strings.TrimSpace(query) == "" || !utf8.ValidString(query) {
		return toolError("INVALID_SEARCH")
	}
	select {
	case analysisSlots <- struct{}{}:
		defer func() { <-analysisSlots }()
	default:
		return toolError("BUSY")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	roots := analysisRoots(ctx, u, []string{folder})
	if len(roots) == 0 {
		return toolError("NOT_FOUND")
	}
	scan := newFileScan(roots)
	scan.walk(ctx, u, depth, false)
	matches := []map[string]any{}
	read, attempted := 0, 0
	for _, f := range scan.files {
		if ctx.Err() != nil {
			return toolError("TIMEOUT")
		}
		if !textCandidate(&model.Object{Name: f.Path, Size: 0}) {
			continue
		}
		if f.Size < 0 || f.Size > maxFile {
			scan.partial("size_limit")
			continue
		}
		if attempted >= 20 {
			scan.partial("file_limit")
			break
		}
		attempted++
		fileCtx, abs, err := buildFsContext(ctx, u, f.Path)
		if err != nil || !canReadScoped(fileCtx, u, abs) || storageID(abs) != f.mount {
			scan.partial("unavailable")
			continue
		}
		page, fail := boundedContentPage(fileCtx, abs, utils.Ext(f.Path), "", maxFile, false, documentSelection{}, maxFile)
		if fail != "" {
			scan.partial("unreadable")
			continue
		}
		read++
		// Request-local indexes cannot serve stale matches after access changes.
		offsets := suffixarray.New(page.data).Lookup([]byte(query), 1)
		if len(offsets) == 0 {
			continue
		}
		offset := offsets[0]
		start, end := max(0, offset-80), min(len(page.data), offset+len(query)+80)
		for !utf8.RuneStart(page.data[start]) {
			start++
		}
		for end < len(page.data) && !utf8.RuneStart(page.data[end]) {
			end--
		}
		matches = append(matches, map[string]any{"path": f.Path, "source_url": sourceURL(f.Path), "offset": offset, "excerpt": string(page.data[start:end])})
	}
	if ctx.Err() != nil {
		return toolError("TIMEOUT")
	}
	current := refreshedPolicy(ctx, u, key)
	if current == nil || !current.ReadText || !current.Analyze {
		return toolError("ACCESS_EXPIRED")
	}
	coverage := "complete"
	if len(scan.reasons) > 0 {
		coverage = "partial"
	}
	return mcp.NewToolResultStructuredOnly(map[string]any{"matches": matches, "files_read": read, "coverage": coverage, "reasons": scan.reasons}), nil
}
