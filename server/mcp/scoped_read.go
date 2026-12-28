package mcp

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/conf"
	"github.com/alist-org/alist/v3/internal/fs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/search"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/mark3labs/mcp-go/mcp"
)

func sourceURL(rel string) string {
	site, err := url.Parse(conf.Conf.SiteURL)
	if err != nil || site.User != nil || site.RawQuery != "" || site.Fragment != "" {
		return ""
	}
	if site.Host != "" && site.Scheme != "https" && site.Scheme != "http" {
		return ""
	}
	site.Path = path.Join("/", site.Path, rel)
	site.RawPath = ""
	return site.String()
}

func number(req mcp.CallToolRequest, k string, def, max int) (int, bool) {
	if _, found := req.GetArguments()[k]; !found {
		return def, true
	}
	v := req.GetFloat(k, -1)
	return int(v), v >= 0 && v <= float64(max) && math.Trunc(v) == v
}

func handleScoped(ctx context.Context, u *model.User, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rel, err := req.RequireString("path")
	if err != nil || !canonical(rel) {
		return toolError("INVALID_PATH")
	}
	ctx, abs, err := buildFsContext(ctx, u, rel)
	if err != nil {
		return toolError("NOT_FOUND")
	}
	if req.Params.Name == "fs_get" {
		if !canReadScoped(ctx, u, abs) {
			return toolError("NOT_FOUND")
		}
		obj, err := fs.Get(ctx, abs, &fs.GetArgs{NoLog: true})
		if err != nil {
			return toolError("NOT_FOUND")
		}
		p := policy(ctx)
		tool, unit := "", ""
		if p.ReadText && textCandidate(obj) && (obj.GetSize() <= maxTextSize || p.ReadLargeText && hasRangeVersion(obj)) {
			tool = "fs_read_text"
		} else if p.ReadDocument && documentCandidate(obj) {
			tool = "fs_read_document"
			unit = documentUnit(utils.Ext(obj.GetName()))
		}
		mode := ""
		if p.RequestOrganize {
			_, mode = relocationSupport(op.GetSingleStorage(abs))
		}
		return mcp.NewToolResultStructuredOnly(struct {
			objJSON
			Path           string `json:"path"`
			Source         string `json:"source_url"`
			Readable       bool   `json:"readable"`
			ReadTool       string `json:"read_tool,omitempty"`
			SelectionUnit  string `json:"selection_unit,omitempty"`
			RelocationMode string `json:"relocation_mode,omitempty"`
		}{objToJSON(obj), rel, sourceURL(rel), tool != "", tool, unit, mode}), nil
	}
	page, ok := number(req, "page", 1, 1000000)
	size, valid := number(req, "per_page", 20, 100)
	if !ok || !valid || page < 1 || size < 1 {
		return toolError("INVALID_PAGE")
	}
	if req.GetBool("refresh", false) {
		return toolError("FORBIDDEN")
	}
	if req.Params.Name == "fs_search" {
		return scopedSearch(ctx, u, req, abs, page, size)
	}
	if req.Params.Name != "fs_list" {
		return toolError("FORBIDDEN")
	}
	pos, ok := readPosition(ctx, req, page, size)
	if !ok || pos.Window != 1 {
		return toolError("INVALID_CURSOR")
	}
	start, total := (pos.Page-1)*size, 0
	items := make([]objJSON, 0, size)
	include := func(obj model.Obj) {
		if total >= start && len(items) < size {
			items = append(items, objToJSON(obj))
		}
		total++
	}
	if canReadScoped(ctx, u, abs) {
		objs, err := fs.List(ctx, abs, &fs.ListArgs{NoLog: true, NoUpdateIndex: true})
		if err != nil {
			return toolError("DIRECTORY_UNAVAILABLE")
		}
		for _, obj := range objs {
			if ctx.Err() != nil {
				return toolError("TIMEOUT")
			}
			child, err := utils.JoinUnderBase(abs, obj.GetName())
			if err == nil && canReadScoped(ctx, u, child) {
				include(obj)
			}
		}
	} else {
		// Expose only the next path segment on the way to an authorized root.
		seen := map[string]bool{}
		for _, r := range policy(ctx).Roots {
			if !utils.IsSubPath(abs, r.Path) || r.Path == abs {
				continue
			}
			name, _, _ := strings.Cut(strings.TrimPrefix(r.Path, utils.PathAddSeparatorSuffix(abs)), "/")
			if !seen[name] {
				include(&model.Object{Name: name, IsFolder: true})
				seen[name] = true
			}
		}
		if total == 0 {
			return toolError("NOT_FOUND")
		}
	}
	res := map[string]any{"content": items, "total": total, "page": pos.Page, "per_page": size, "has_more": start+len(items) < total}
	if start+len(items) < total {
		pos.Page++
		res["next_cursor"] = pos.encode()
	}
	return mcp.NewToolResultStructuredOnly(res), nil
}

type searchHit struct {
	model.SearchNode
	Path   string `json:"path"`
	Source string `json:"source_url"`
}

func scopedSearch(ctx context.Context, u *model.User, req mcp.CallToolRequest, abs string, page, size int) (*mcp.CallToolResult, error) {
	keywords, err := req.RequireString("keywords")
	scope, ok := number(req, "scope", 0, 2)
	if err != nil || strings.TrimSpace(keywords) == "" || len(keywords) > 1024 || !ok {
		return toolError("INVALID_SEARCH")
	}
	if !search.HasIndex() {
		return toolError("SEARCH_UNAVAILABLE")
	}
	pos, ok := readPosition(ctx, req, page, size)
	if !ok {
		return toolError("INVALID_CURSOR")
	}
	page = pos.Page
	roots := analysisRoots(ctx, u, []string{req.GetString("path", "")})
	if len(roots) == 0 {
		return toolError("NOT_FOUND")
	}
	// A bounded slice of each index prevents one large mount starving the others.
	budget := 1000 / len(roots)
	seen := map[string]bool{}
	hits := make([]searchHit, 0)
	coverage := "unknown"
	if search.Running() || ctx.Value(partialKey) == true {
		coverage = "partial"
	}
	success := false
	more := false
	for _, root := range roots {
		parent := root.Path
		if ctx.Err() != nil {
			return toolError("TIMEOUT")
		}
		nodes, total, err := search.Search(ctx, model.SearchReq{Parent: parent, Keywords: keywords, Scope: scope, PageReq: model.PageReq{Page: pos.Window, PerPage: budget}})
		if err != nil {
			coverage = "partial"
			continue
		}
		success = true
		if total > int64(pos.Window*budget) {
			more = true
			coverage = "partial"
		}
		for _, n := range nodes {
			if ctx.Err() != nil {
				return toolError("TIMEOUT")
			}
			full, err := utils.JoinUnderBase(n.Parent, n.Name)
			if err != nil || !canonical(n.Parent) || !utils.IsSubPath(parent, n.Parent) || seen[full] || storageID(full) != root.StorageID || !canReadScoped(ctx, u, full) {
				continue
			}
			seen[full] = true
			n.Parent = relativePath(u, n.Parent)
			rel := relativePath(u, full)
			hits = append(hits, searchHit{n, rel, sourceURL(rel)})
		}
	}
	if !success {
		return toolError("SEARCH_UNAVAILABLE")
	}
	start := min((page-1)*size, len(hits))
	end := min(start+size, len(hits))
	if pos.Window > 1 {
		coverage = "partial"
	}
	res := map[string]any{"content": hits[start:end], "coverage": coverage, "has_more": end < len(hits) || more, "page": page, "window": pos.Window}
	if end < len(hits) || more {
		if end < len(hits) {
			pos.Page++
		} else {
			pos.Window++
			pos.Page = 1
		}
		res["next_cursor"] = pos.encode()
	}
	if coverage == "partial" {
		res["hint"] = fmt.Sprintf("Partial index results. Narrow the search within %s.", relativePath(u, abs))
	}
	return mcp.NewToolResultStructuredOnly(res), nil
}
