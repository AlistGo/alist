package mcp

import (
	"context"
	"errors"
	"os"
	"path"
	"strings"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/alist-org/alist/v3/server/common"
)

func (p Plan) relocationLocations(ctx context.Context, u *model.User, item PlanItem) (location, location, bool) {
	abs, err := u.JoinPath(item.Source)
	if err != nil || !canReadScoped(ctx, u, abs) {
		return location{}, location{}, false
	}
	return p.relocationPaths(ctx, u, item)
}

// Rechecking a completed move must allow the old file to be absent. Each
// path still needs its own permission check, including child overrides.
func (p Plan) relocationPaths(ctx context.Context, u *model.User, item PlanItem) (location, location, bool) {
	var empty location
	from, to := uint(common.PermMove), uint(common.PermWrite)
	if p.Operation == "rename" {
		if path.Dir(item.Source) != path.Dir(item.Target) {
			return empty, empty, false
		}
		from, to = common.PermRename, common.PermRename
	} else if (p.Operation != "move" && p.Operation != "organize") || path.Base(item.Source) != path.Base(item.Target) {
		return empty, empty, false
	}
	src, ok := authorizedLocation(ctx, u, item.Source, from)
	if !ok {
		return empty, empty, false
	}
	dst, ok := authorizedLocation(ctx, u, item.Target, to)
	if !ok {
		return empty, empty, false
	}
	return src, dst, true
}

// This is a storage capability hint, never a grant for either path.
func relocationSupport(d driver.Driver) (driver.ExclusiveRelocator, string) {
	if d != nil {
		if d.Config().RelocationPreviewOnly {
			return nil, "preview_only"
		}
		if mover, ok := d.(driver.ExclusiveRelocator); ok && mover.CanRelocateExclusive() {
			return mover, "review_required"
		}
	}
	return nil, "unsupported"
}

func relocation(src, dst location, name string) driver.Relocation {
	return driver.Relocation{Source: src.obj, SourceDir: src.parent, TargetDir: dst.obj, TargetName: name}
}

// A rule cannot choose its target until the authorized source is known.
// Use the same listing for matching and building the approval snapshot.
func (p Plan) inspectRuleItem(ctx context.Context, u *model.User, item PlanItem, resolve proposalRule, index int) PlanItem {
	item.State = "unavailable"
	var permission uint
	switch p.Operation {
	case "rename":
		permission = common.PermRename
	case "organize":
		permission = common.PermMove
	default:
		return item
	}
	abs, err := u.JoinPath(item.Source)
	if err != nil || !canReadScoped(ctx, u, abs) {
		return item
	}
	src, ok := authorizedLocation(ctx, u, item.Source, permission)
	if !ok {
		return item
	}
	item.SourceDriver = src.storage.Config().Name
	mover, mode := relocationSupport(src.storage)
	if mode == "unsupported" {
		item.State = "unsupported_relocation"
		return item
	}
	dir, files, err := src.relocationListing(ctx)
	if err != nil || !src.selectSource(dir, files, path.Base(item.Source)) {
		return item
	}
	item.Size = src.obj.GetSize()
	if item.Size < 0 || !resolve(&item, src.obj, index) {
		return item
	}
	if item.Month != "" && !inspectMonth(ctx, u, &item, src) {
		return item
	}
	live, dst, ok := p.relocationLocations(ctx, u, item)
	if !ok || live.storage != src.storage || live.dir != src.dir {
		return item
	}
	item.TargetDriver = dst.storage.Config().Name
	if src.storage != dst.storage {
		item.State = "unsupported_relocation"
		return item
	}
	check, _, _ := inspectRelocationTarget(ctx, item, src, dst, files, mover)
	return check
}

func (p Plan) inspect(ctx context.Context, u *model.User, item PlanItem) (PlanItem, location, location) {
	if p.Operation == "mkdir" {
		check, dst := inspectDirectory(ctx, u, item)
		if check.State == "existing" {
			check.State = "conflict"
		}
		return check, location{}, dst
	}
	if p.Operation == "" {
		return inspectItem(ctx, u, item)
	}
	item.State = "unavailable"
	src, dst, ok := p.relocationLocations(ctx, u, item)
	if !ok {
		return item, src, dst
	}
	item.SourceDriver = src.storage.Config().Name
	item.TargetDriver = dst.storage.Config().Name
	mover, mode := relocationSupport(src.storage)
	if src.storage != dst.storage || mode == "unsupported" {
		item.State = "unsupported_relocation"
		return item, src, dst
	}
	dir, files, err := src.relocationListing(ctx)
	if err != nil || !src.selectSource(dir, files, path.Base(item.Source)) {
		return item, src, dst
	}
	return inspectRelocationTarget(ctx, item, src, dst, files, mover)
}

func inspectRelocationTarget(ctx context.Context, item PlanItem, src, dst location, files []model.Obj, mover driver.ExclusiveRelocator) (PlanItem, location, location) {
	name := path.Base(item.Target)
	if utils.MappingName(name) != name {
		return item, src, dst
	}
	dir := src.parent
	if src.dir != dst.dir {
		var err error
		dir, files, err = dst.relocationListing(ctx)
		if err != nil {
			return item, src, dst
		}
	}
	dst.obj = dir
	item.Size = src.obj.GetSize()
	if item.Size < 0 {
		return item, src, dst
	}
	item.from = src.version(true)
	item.from.ParentID = src.parent.GetID()
	item.to = dst.version(false)
	for _, f := range files {
		if strings.EqualFold(f.GetName(), name) {
			item.State = "conflict"
			return item, src, dst
		}
	}
	if mover == nil {
		item.State = "preview_only"
		return item, src, dst
	}
	token, err := mover.RelocationVersion(ctx, relocation(src, dst, name))
	if errors.Is(err, os.ErrExist) {
		item.State = "conflict"
		return item, src, dst
	}
	if err != nil || token == "" {
		item.State = "unsupported_relocation"
		return item, src, dst
	}
	item.from.RelocationID = token
	item.State = "ready"
	return item, src, dst
}

func (p *Plan) preflightItems(ctx context.Context) bool {
	ctx, u, allowed := p.authorize(ctx)
	for i, item := range p.Items {
		failure := ""
		switch {
		case !allowed:
			failure = "access_changed"
		case ctx.Err() != nil:
			failure = "timeout"
		default:
			check, _, _ := p.inspect(ctx, u, item)
			if check.State != "ready" {
				failure = check.State
			} else if check != item {
				failure = "changed"
			}
		}
		if failure != "" {
			for j := range p.Items {
				p.Items[j].State = "cancelled"
			}
			p.Items[i].State = failure
			return false
		}
	}
	return true
}

func executeRelocation(ctx context.Context, p Plan, item PlanItem, src, dst location) string {
	ctx, u, ok := p.authorize(ctx)
	if !ok {
		return "access_changed"
	}
	liveFrom, liveTo, ok := p.relocationLocations(ctx, u, item)
	if !ok || liveFrom.storage != src.storage || liveTo.storage != dst.storage {
		return "access_changed"
	}
	if ctx.Err() != nil {
		return "timeout"
	}
	mover, _ := relocationSupport(src.storage)
	if mover == nil || src.storage != dst.storage {
		return "unsupported_relocation"
	}
	r := relocation(src, dst, path.Base(item.Target))
	err := mover.RelocateExclusive(ctx, r, item.from.RelocationID)
	op.InvalidateFile(src.storage, src.dir, r.SourceDir, r.Source.GetName())
	op.InvalidateFile(dst.storage, dst.dir, r.TargetDir, r.TargetName)
	switch {
	case errors.Is(err, driver.ErrRelocationUnconfirmed):
		return "relocation_unconfirmed"
	case errors.Is(err, os.ErrExist):
		return "conflict"
	case errors.Is(err, os.ErrInvalid), errors.Is(err, os.ErrNotExist):
		return "changed"
	case err != nil:
		return "relocation_failed"
	}
	return "succeeded"
}
