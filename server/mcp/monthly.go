package mcp

import (
	"context"
	"path"
	"slices"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/server/common"
)

// Expand a single destination, category mapping or matched rule exactly once.
// The saved target is not recomputed at approval time.
func monthlyRule(base proposalRule) proposalRule {
	return func(item *PlanItem, file model.Obj, index int) bool {
		if base != nil && !base(item, file, index) {
			return false
		}
		modified := file.ModTime().UTC()
		if !knownModification(modified) {
			item.State = "unknown_modified"
			item.Target = ""
			return false
		}
		item.Month = modified.Format("2006-01")
		item.Target = path.Join(path.Dir(item.Target), modified.Format("2006/01"), file.GetName())
		return safePlanPath(item.Target)
	}
}

// A missing month produces a blocked preview, never a write or an approval
// for a file move to a directory whose identity is not yet known.
func inspectMonth(ctx context.Context, u *model.User, item *PlanItem, src location) bool {
	month := path.Dir(item.Target)
	missing := false
	for _, dir := range []string{path.Dir(month), month} {
		check, loc := inspectDirectory(ctx, u, PlanItem{Target: dir, ParentPlanned: missing})
		if loc.storage == nil {
			return false
		}
		if loc.storage != src.storage {
			item.State = "unsupported_relocation"
			return false
		}
		switch check.State {
		case "existing":
		case "ready":
			missing = true
		default:
			item.State = check.State
			return false
		}
	}
	if !missing {
		return true
	}
	dst, ok := checkedLocation(ctx, u, item.Target, common.PermWrite, true)
	if ok && dst.storage == src.storage {
		item.TargetDriver = dst.storage.Config().Name
		item.State = "folder_required"
	}
	return false
}

type folderRequest struct {
	Base   string   `json:"base_dir"`
	Months []string `json:"months"`
}

// Each returned object is directly usable as fs_plan_mkdir arguments. If
// there is a different blocker, resolve it before proposing any new folders.
func folderRequests(items []PlanItem) []folderRequest {
	var out []folderRequest
	for _, item := range items {
		if item.State == "ready" {
			continue
		}
		if item.State != "folder_required" || item.Month == "" {
			return nil
		}
		base := path.Dir(path.Dir(path.Dir(item.Target)))
		i := slices.IndexFunc(out, func(r folderRequest) bool { return r.Base == base })
		if i < 0 {
			out = append(out, folderRequest{Base: base, Months: []string{item.Month}})
		} else if !slices.Contains(out[i].Months, item.Month) {
			out[i].Months = append(out[i].Months, item.Month)
		}
	}
	return out
}
