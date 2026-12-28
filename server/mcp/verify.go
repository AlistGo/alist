package mcp

import (
	"context"
	"path"
	"strings"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
)

// RelocationCheck is a transient observation. It must never enter the sealed
// execution snapshot or change the recorded outcome of an approval.
type RelocationCheck struct {
	TaskID    string    `json:"task_id"`
	ItemIndex int       `json:"item_index"`
	CheckedAt time.Time `json:"checked_at"`
	Result    string    `json:"result"`
}

// An edited key keeps its numeric ID. Do not hand a new scope paths from an
// earlier revision, even for a status request that does not access storage.
func (p Plan) statusVisible(ctx context.Context) bool {
	ctx, u, ok := p.authorize(ctx)
	if !ok {
		return false
	}
	for _, item := range p.Items {
		if p.Operation == "mkdir" {
			if dst, valid := directoryLocation(ctx, u, item); !valid || !dst.sameMount(item.to) {
				return false
			}
			continue
		}
		for _, rel := range []string{item.Source, item.Target} {
			if rel == "" {
				continue
			}
			abs, err := u.JoinPath(rel)
			if err != nil || !readable(ctx, u, abs, false) || !canReadScoped(ctx, u, path.Dir(abs)) {
				return false
			}
			d := op.GetSingleStorage(abs)
			if d == nil || d != op.GetSingleStorage(path.Dir(abs)) || !contains(policy(ctx), abs, d.GetStorage().ID) {
				return false
			}
		}
	}
	return true
}

// VerifyPlan only accepts a saved task owned by the logged-in key owner.
// Clients cannot select arbitrary paths, file IDs or a batch item.
func VerifyPlan(ctx context.Context, owner, key uint, id string) (RelocationCheck, bool) {
	p, ok := getPlan(owner, key, id)
	if !ok {
		return RelocationCheck{}, false
	}
	return p.verifyRelocation(ctx)
}

func (p Plan) uncertainItem() int {
	if !isOrganization(p.Operation) || (p.State != "unconfirmed" && p.State != "interrupted") {
		return -1
	}
	// Execution is serial and stops on the first uncertain item.
	index := -1
	for i, item := range p.Items {
		if item.State == "relocation_unconfirmed" || item.State == "interrupted" {
			if index != -1 {
				return -1
			}
			index = i
		}
	}
	return index
}

func (p Plan) verifyRelocation(ctx context.Context) (RelocationCheck, bool) {
	index := p.uncertainItem()
	if index < 0 {
		return RelocationCheck{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	item := p.Items[index]
	ctx, u, ok := p.authorize(ctx)
	if !ok {
		return RelocationCheck{}, false
	}
	src, dst, ok := p.relocationPaths(ctx, u, item)
	if !ok || src.storage != dst.storage || !src.sameMount(item.from) || !dst.sameMount(item.to) {
		return RelocationCheck{}, false
	}
	result := observeRelocation(ctx, u, item, src, dst)
	// Remote listings can take several seconds. Recheck access after I/O.
	ctx, u, ok = p.authorize(ctx)
	if !ok || ctx.Err() != nil {
		return RelocationCheck{}, false
	}
	a, b, ok := p.relocationPaths(ctx, u, item)
	if !ok || a.storage != src.storage || b.storage != dst.storage || !a.sameMount(item.from) || !b.sameMount(item.to) {
		return RelocationCheck{}, false
	}
	return RelocationCheck{TaskID: p.ID, ItemIndex: index, CheckedAt: time.Now().UTC(), Result: result}, true
}

func (l location) sameMount(v planVersion) bool {
	s := l.storage.GetStorage()
	return s.ID == v.ID && s.Modified.UnixNano() == v.MountTime
}

// Ambiguous names, including case variants and mapped names, are never
// treated as evidence of absence or as a match.
func observedFile(files []model.Obj, name string) (model.Obj, bool) {
	var found model.Obj
	for _, obj := range files {
		if !strings.EqualFold(obj.GetName(), name) {
			continue
		}
		raw := model.UnwrapObj(obj)
		if found != nil || raw.IsDir() || obj.GetName() != name || raw.GetName() != name {
			return nil, false
		}
		found = raw
	}
	return found, true
}

func observeRelocation(ctx context.Context, u *model.User, item PlanItem, src, dst location) string {
	from, files, err := src.relocationListing(ctx)
	if err != nil || from.GetID() != item.from.ParentID {
		return "inconclusive"
	}
	original, ok := observedFile(files, path.Base(item.Source))
	if !ok {
		return "inconclusive"
	}
	to := from
	if src.dir != dst.dir {
		to, files, err = dst.relocationListing(ctx)
		if err != nil {
			return "inconclusive"
		}
	}
	if to.GetID() != item.to.ObjectID {
		return "inconclusive"
	}
	target, ok := observedFile(files, path.Base(item.Target))
	if !ok {
		return "inconclusive"
	}
	// Recheck any visible leaf too, in particular Local symlinks. A missing
	// leaf is expected after a successful rename and has no storage identity.
	for rel, file := range map[string]model.Obj{item.Source: original, item.Target: target} {
		if file != nil {
			abs, err := u.JoinPath(rel)
			if err != nil || !canReadScoped(ctx, u, abs) {
				return "inconclusive"
			}
		}
	}
	if original != nil && target != nil {
		return "both_present"
	}
	if original == nil && target == nil {
		return "neither_visible"
	}

	file, where := original, "source"
	if original == nil {
		file, where = target, "target"
	}
	if file.GetSize() != item.Size || file.GetHash().String() != item.from.Hash ||
		(original != nil && file.ModTime().UnixNano() != item.from.Modified) {
		return "mismatch"
	}
	// In particular, Local objects carry no stable provider ID. Names, times
	// and lengths alone cannot prove that an observed file is the original.
	if item.from.ObjectID == "" || file.GetID() == "" {
		return where + "_only"
	}
	if file.GetID() != item.from.ObjectID {
		return "mismatch"
	}
	return "at_" + where
}
