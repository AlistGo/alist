package mcp

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/alist-org/alist/v3/server/common"
	"github.com/mark3labs/mcp-go/mcp"
	sdk "github.com/mark3labs/mcp-go/server"
)

const directoryLimit = 24

func registerDirectoryTool(s *sdk.MCPServer) {
	s.AddTool(mcp.NewTool("fs_plan_mkdir",
		mcp.WithDescription("Propose missing folders below an existing base_dir. Supply either paths or months. Up to 24 folders including parents. Exact existing folders are reused. No files move. Local, AliyundriveOpen and BaiduNetdisk require owner approval. 360 and 115 are preview only. Wait for success before proposing a separate sort."),
		mcp.WithString("base_dir", mcp.Required(), mcp.Description("Existing account-relative folder beginning with /")),
		mcp.WithArray("paths", mcp.MinItems(1), mcp.MaxItems(12), mcp.WithStringItems(), mcp.Description("Relative subfolder paths, each up to five levels. Example: Reports/Final")),
		mcp.WithArray("months", mcp.MinItems(1), mcp.MaxItems(12), mcp.WithStringItems(), mcp.Description("YYYY-MM values to create YYYY/MM subfolders.")),
		mcp.WithSchemaAdditionalProperties(false)), toolHandlerWithAuth(planWrite))
}

func validDirectoryName(name string) bool {
	return utils.ValidateNameComponent(name) == nil && len(name) <= 255 && !strings.HasPrefix(name, ".") &&
		strings.TrimSpace(name) == name && !strings.HasSuffix(name, ".") && !strings.ContainsAny(name, `:*?"<>|`) && utils.MappingName(name) == name
}

// Expand in parent-first order. Reject case aliases even if a particular
// storage permits them. Never normalize a user-supplied traversal component.
func directoryTargets(req mcp.CallToolRequest) ([]string, string) {
	base, err := req.RequireString("base_dir")
	if err != nil || !safePlanPath(base) || !strings.HasPrefix(base, "/") || len(req.GetArguments()) != 2 {
		return nil, "INVALID_DIRECTORIES"
	}
	field := "paths"
	if _, ok := req.GetArguments()["months"]; ok {
		field = "months"
	}
	rows, err := req.RequireStringSlice(field)
	if err != nil || len(rows) < 1 || len(rows) > 12 {
		return nil, "INVALID_DIRECTORIES"
	}
	var targets []string
	for _, rel := range rows {
		if field == "months" {
			month, err := time.Parse("2006-01", rel)
			if err != nil || month.Year() < 1 {
				return nil, "INVALID_MONTH"
			}
			rel = month.Format("2006/01")
		}
		if len(rel) > 1024 || strings.Count(rel, "/") >= 5 {
			return nil, "INVALID_DIRECTORIES"
		}
		parent := base
		for _, name := range strings.Split(rel, "/") {
			if !validDirectoryName(name) {
				return nil, "INVALID_DIRECTORIES"
			}
			target := path.Join(parent, name)
			if !safePlanPath(target) {
				return nil, "INVALID_PATH"
			}
			duplicate := false
			for _, prior := range targets {
				if strings.EqualFold(prior, target) {
					if prior != target {
						return nil, "DIRECTORY_CONFLICT"
					}
					duplicate = true
					break
				}
			}
			if !duplicate {
				targets = append(targets, target)
			}
			if len(targets) > directoryLimit {
				return nil, "DIRECTORY_LIMIT"
			}
			parent = target
		}
	}
	return targets, ""
}

func directoryLocation(ctx context.Context, u *model.User, item PlanItem) (location, bool) {
	return checkedLocation(ctx, u, item.Target, common.PermWrite, item.ParentPlanned)
}

// For an uncreated parent, the parent's own earlier item provides the
// dependency. The worker must resolve its actual persisted identity later.
func inspectDirectory(ctx context.Context, u *model.User, item PlanItem) (PlanItem, location) {
	item.State = "unavailable"
	dst, ok := directoryLocation(ctx, u, item)
	if !ok || !validDirectoryName(path.Base(item.Target)) || (dst.storage.Config().OnlyLocal && !filepath.IsLocal(path.Base(item.Target))) {
		return item, dst
	}
	item.TargetDriver = dst.storage.Config().Name
	creator, supported := dst.storage.(driver.ExclusiveDirectoryCreator)
	preview := dst.storage.Config().RelocationPreviewOnly
	if !supported && !preview {
		item.State = "unsupported_mkdir"
		return item, dst
	}
	s := dst.storage.GetStorage()
	item.to = planVersion{ID: s.ID, MountTime: s.Modified.UnixNano()}
	if !item.ParentPlanned {
		dir, files, err := dst.relocationListing(ctx)
		if err != nil {
			return item, dst
		}
		dst.obj = dir
		name := path.Base(item.Target)
		found := false
		for _, f := range files {
			if !strings.EqualFold(f.GetName(), name) {
				continue
			}
			if found || !f.IsDir() || f.GetName() != name || model.UnwrapObj(f).GetName() != name {
				item.State = "conflict"
				return item, dst
			}
			found = true
		}
		if found {
			abs, err := u.JoinPath(item.Target)
			if err == nil && canReadScoped(ctx, u, abs) {
				item.State = "existing"
			}
			return item, dst
		}
		if !preview {
			id, err := creator.DirectoryIdentity(dir)
			if err != nil || id == "" {
				item.State = "unsupported_mkdir"
				return item, dst
			}
			item.to.ObjectID = id
		}
	}
	item.State = "ready"
	if preview {
		item.State = "preview_only"
	}
	return item, dst
}

func (p *Plan) planDirectories(ctx context.Context, u *model.User, req mcp.CallToolRequest) string {
	paths, failure := directoryTargets(req)
	if failure != "" {
		return failure
	}
	planned := make(map[string]PlanItem)
	p.Items = make([]PlanItem, 0, len(paths))
	for _, target := range paths {
		if ctx.Err() != nil {
			return "TIMEOUT"
		}
		parent, dependent := planned[path.Dir(target)]
		item := PlanItem{Target: target, ParentPlanned: dependent}
		if dependent && parent.State != "ready" && parent.State != "preview_only" {
			item.State = "cancelled"
		} else {
			item, _ = inspectDirectory(ctx, u, item)
			if dependent && item.to.ID != parent.to.ID {
				item.State = "unavailable"
			}
		}
		if item.State == "existing" {
			continue
		}
		if item.State != "ready" {
			p.State = "blocked"
		}
		planned[target] = item
		p.Items = append(p.Items, item)
	}
	if len(p.Items) == 0 {
		p.State = "existing"
	}
	return ""
}

func executeDirectory(ctx context.Context, p Plan, index int) string {
	ctx, u, ok := p.authorize(ctx)
	if !ok {
		return "access_changed"
	}
	item := p.Items[index]
	item.State = "ready"
	if item.ParentPlanned {
		for _, prev := range p.Items[:index] {
			if prev.Target == path.Dir(item.Target) && prev.State == "succeeded" && prev.to.ID == item.to.ID {
				item.to.ObjectID = prev.from.ObjectID
				break
			}
		}
		item.ParentPlanned = false
	}
	if item.to.ObjectID == "" {
		return "changed"
	}
	check, dst := inspectDirectory(ctx, u, item)
	if check.State == "existing" {
		return "conflict"
	}
	if check.State != "ready" {
		return check.State
	}
	if check != item {
		return "changed"
	}
	ctx, u, ok = p.authorize(ctx)
	if !ok {
		return "access_changed"
	}
	live, ok := directoryLocation(ctx, u, item)
	if !ok || live.storage != dst.storage || live.dir != dst.dir || !live.sameMount(item.to) {
		return "access_changed"
	}
	creator, ok := dst.storage.(driver.ExclusiveDirectoryCreator)
	if !ok || dst.storage.Config().RelocationPreviewOnly {
		return "unsupported_mkdir"
	}
	if ctx.Err() != nil {
		return "timeout"
	}
	name := path.Base(item.Target)
	id, err := creator.MkdirExclusive(ctx, dst.obj, name, item.to.ObjectID)
	op.InvalidateFile(dst.storage, dst.dir, dst.obj, name)
	op.ClearCache(dst.storage, path.Join(dst.dir, name))
	switch {
	case errors.Is(err, os.ErrExist):
		return "conflict"
	case errors.Is(err, os.ErrInvalid), errors.Is(err, os.ErrNotExist):
		return "changed"
	case errors.Is(err, driver.ErrDirectoryUnconfirmed):
		return "mkdir_unconfirmed"
	case err != nil:
		return "mkdir_failed"
	case id == "":
		return "mkdir_unconfirmed"
	}
	if !dst.storage.Config().OnlyLocal && !confirmDirectory(ctx, dst, creator, name, item.to.ObjectID, id) {
		return "mkdir_unconfirmed"
	}
	p.Items[index].from.ObjectID = id
	return "succeeded"
}

// Do not proceed to child creation on a receipt alone. Require the exact
// new directory in a fresh listing of the same remote parent.
func confirmDirectory(ctx context.Context, dst location, creator driver.ExclusiveDirectoryCreator, name, parentID, childID string) bool {
	dir, files, err := dst.relocationListing(ctx)
	if err != nil {
		return false
	}
	id, err := creator.DirectoryIdentity(dir)
	if err != nil || id != parentID {
		return false
	}
	found := false
	for _, obj := range files {
		if !strings.EqualFold(obj.GetName(), name) {
			continue
		}
		raw := model.UnwrapObj(obj)
		if found || !raw.IsDir() || obj.GetName() != name || raw.GetName() != name {
			return false
		}
		id, err = creator.DirectoryIdentity(raw)
		if err != nil || id != childID {
			return false
		}
		found = true
	}
	return found
}
