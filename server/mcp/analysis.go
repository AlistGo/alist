package mcp

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/mark3labs/mcp-go/mcp"
	sdk "github.com/mark3labs/mcp-go/server"
)

const (
	analysisMaxDirs          = 100
	analysisMaxEntries       = 5000
	analysisMaxDepth         = 16
	maxExactBytes      int64 = 1<<53 - 1
)

var analysisSlots = make(chan struct{}, 2)

func registerAnalysisTools(s *sdk.MCPServer) {
	add := func(name, description string, options ...mcp.ToolOption) {
		base := []mcp.ToolOption{
			mcp.WithReadOnlyHintAnnotation(true),
			mcp.WithDescription(description + " Read-only. Results cover visible paths only and may reflect cached listings. Check coverage and reasons before drawing conclusions. Narrow the requested paths if partial."),
			mcp.WithString("path", mcp.Description("Account-relative folder, default / for all authorized roots. Use either path or paths.")),
			mcp.WithArray("paths", mcp.WithStringItems(), mcp.MinItems(1), mcp.MaxItems(20), mcp.Description("Compare up to 20 authorized folders in one scan, possibly across mounts.")),
			mcp.WithNumber("max_depth", mcp.Description("Subfolder depth, 0 for direct files only, default 4, maximum 16.")),
			mcp.WithNumber("limit", mcp.Description("Maximum results, default 10, range 1 to 30.")),
		}
		s.AddTool(mcp.NewTool(name, append(base, options...)...), toolHandlerWithAuth(analyzeFiles))
	}
	minimum := func() mcp.ToolOption {
		return mcp.WithNumber("min_bytes", mcp.Description("Inclusive file size threshold in bytes, default 0."))
	}
	add("fs_directory_usage", "Sum logical file sizes by selected root, immediate subfolder and category. Directory entries themselves do not count. This is not volume quota or physical disk usage.")
	add("fs_largest_files", "Rank the largest files by logical size across the requested directories.", minimum())
	add("fs_find_duplicates", "Find possible duplicates among nonempty files using equal size and comparable file hashes. Name and size alone are candidates only. Evidence groups may overlap. Never infer that deletion is safe. No remote files are downloaded.", minimum(),
		mcp.WithBoolean("cross_storage_only", mcp.Description("Only groups spanning multiple AList mounts (default false).")),
		mcp.WithBoolean("include_candidates", mcp.Description("Include same-name and same-size candidates with missing or incomparable hashes (default true).")),
		mcp.WithBoolean("verify_local", mcp.Description("Also hash same-size Local files on the server. Requires hash_local authorization. Up to 64 MiB total and 64 files. Default false.")))
}

type analysisOptions struct {
	paths                         []string
	depth, limit                  int
	minimum                       int64
	crossOnly, candidates, verify bool
}

func analysisArgs(req mcp.CallToolRequest) (analysisOptions, bool) {
	o := analysisOptions{paths: []string{"/"}, candidates: true}
	args := req.GetArguments()
	if _, ok := args["paths"]; ok {
		if _, also := args["path"]; also {
			return o, false
		}
		paths, err := req.RequireStringSlice("paths")
		if err != nil || len(paths) < 1 || len(paths) > 20 {
			return o, false
		}
		o.paths = paths
	} else if _, ok := args["path"]; ok {
		o.paths[0] = req.GetString("path", "")
	}
	for _, p := range o.paths {
		if !canonical(p) || len(p) > 1024 {
			return o, false
		}
	}
	var ok bool
	o.depth, ok = number(req, "max_depth", 4, analysisMaxDepth)
	if !ok {
		return o, false
	}
	o.limit, ok = number(req, "limit", 10, 30)
	if !ok || o.limit == 0 {
		return o, false
	}
	if _, present := args["min_bytes"]; present {
		v := req.GetFloat("min_bytes", -1)
		if req.Params.Name == "fs_directory_usage" || v < 0 || v > float64(maxExactBytes) || math.Trunc(v) != v {
			return o, false
		}
		o.minimum = int64(v)
	}
	for k, flag := range map[string]*bool{"cross_storage_only": &o.crossOnly, "include_candidates": &o.candidates, "verify_local": &o.verify} {
		if raw, present := args[k]; present {
			b, ok := raw.(bool)
			if !ok || req.Params.Name != "fs_find_duplicates" {
				return o, false
			}
			*flag = b
		}
	}
	return o, true
}

func analyzeFiles(ctx context.Context, u *model.User, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	o, ok := analysisArgs(req)
	if !ok {
		return toolError("INVALID_ANALYSIS_OPTIONS")
	}
	key, p := identity(ctx), policy(ctx)
	if key == nil || p == nil || !p.Analyze || o.verify && !p.HashLocal {
		return toolError("FORBIDDEN")
	}
	select {
	case analysisSlots <- struct{}{}:
		defer func() { <-analysisSlots }()
	default:
		return toolError("BUSY")
	}
	scanCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	roots := analysisRoots(scanCtx, u, o.paths)
	if len(roots) == 0 {
		return toolError("NOT_FOUND")
	}
	scan := newFileScan(roots)
	scan.walk(scanCtx, u, o.depth, req.Params.Name == "fs_find_duplicates")
	if ctx.Err() != nil {
		return toolError("TIMEOUT")
	}
	if scan.visited == 0 {
		if scanCtx.Err() != nil {
			return toolError("TIMEOUT")
		}
		return toolError("DIRECTORY_UNAVAILABLE")
	}
	result := map[string]any{"totals": scan.totals, "roots": scan.roots, "visited_directories": scan.visited, "max_depth": o.depth}
	switch req.Params.Name {
	case "fs_directory_usage":
		scan.usage(result, o.limit)
	case "fs_largest_files":
		scan.largest(result, o)
	case "fs_find_duplicates":
		scan.duplicates(scanCtx, u, result, o)
	default:
		return toolError("FORBIDDEN")
	}
	if ctx.Err() != nil {
		return toolError("TIMEOUT")
	}
	if !analysisStillAllowed(ctx, u, key) {
		return toolError("ACCESS_EXPIRED")
	}
	result["coverage"] = "complete"
	if len(scan.reasons) > 0 {
		slices.Sort(scan.reasons)
		result["coverage"] = "partial"
		result["reasons"] = scan.reasons
	}
	return mcp.NewToolResultStructuredOnly(result), nil
}

// A multi-directory walk can outlive a role change, key edit or remount.
// Discard the entire result rather than expose an obsolete account view.
func analysisStillAllowed(ctx context.Context, u *model.User, key *model.MCPKey) bool {
	active := refreshedPolicy(ctx, u, key)
	return active != nil && active.Analyze && (!policy(ctx).HashLocal || active.HashLocal)
}

// Select only the intersection of the requested folders and effective roots.
// Remove overlaps within a mount while preserving explicit nested mounts.
func analysisRoots(ctx context.Context, u *model.User, paths []string) []model.MCPRoot {
	var roots []model.MCPRoot
	for _, rel := range paths {
		abs, err := u.JoinPath(rel)
		if err != nil {
			return nil
		}
		found := false
		for _, root := range policy(ctx).Roots {
			switch {
			case utils.IsSubPath(abs, root.Path):
			case utils.IsSubPath(root.Path, abs) && storageID(abs) == root.StorageID && canReadScoped(ctx, u, abs):
				root.Path = abs
			default:
				continue
			}
			found = true
			covered := slices.ContainsFunc(roots, func(r model.MCPRoot) bool { return r.StorageID == root.StorageID && utils.IsSubPath(r.Path, root.Path) })
			if covered {
				continue
			}
			roots = slices.DeleteFunc(roots, func(r model.MCPRoot) bool { return r.StorageID == root.StorageID && utils.IsSubPath(root.Path, r.Path) })
			roots = append(roots, root)
		}
		if !found {
			return nil
		}
	}
	return roots
}
