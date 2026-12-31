package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/alist-org/alist/v3/internal/db"
	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/fs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/pkg/utils"
)

const policyKey ctxKey = "policy"
const partialKey ctxKey = "partial"

func policy(ctx context.Context) *model.MCPPolicy {
	p, _ := ctx.Value(policyKey).(*model.MCPPolicy)
	return p
}

func relativePath(user *model.User, abs string) string {
	return utils.FixAndCleanPath(strings.TrimPrefix(abs, utils.FixAndCleanPath(user.BasePath)))
}

func canonical(p string) bool {
	return p != "" && p == utils.FixAndCleanPath(p) && !strings.ContainsRune(p, 0)
}

// Check every component to keep hidden or protected ancestors out of results.
func readable(ctx context.Context, u *model.User, abs string, browse bool) bool {
	base := utils.FixAndCleanPath(u.BasePath)
	if !utils.IsSubPath(base, abs) || checkRead(ctx, u, abs, browse) != nil {
		return false
	}
	for p := abs; p != base; {
		p = path.Dir(p)
		if checkRead(ctx, u, p, true) != nil {
			return false
		}
	}
	return true
}

// A key must never silently follow a mount replacement, alias or load balancer.
func storageID(abs string) uint {
	d := op.GetSingleStorage(abs)
	if d == nil || d.GetStorage().Disabled || d.Config().Name == "Virtual" {
		return 0
	}
	if _, virtual := d.(driver.QuotaSource); virtual {
		return 0
	}
	s := d.GetStorage()
	if s.Driver == "Local" {
		root, ok := d.GetAddition().(driver.IRootPath)
		if !ok {
			return 0
		}
		rel := strings.TrimPrefix(abs, utils.GetActualMountPath(s.MountPath))
		current := root.GetRootPath()
		for _, part := range strings.Split(rel, "/") {
			if part == "" {
				continue
			}
			if !filepath.IsLocal(part) || strings.Contains(part, ":") {
				return 0
			}
			current = filepath.Join(current, part)
			info, err := os.Lstat(current)
			if err != nil || info.Mode()&os.ModeSymlink != 0 || !(info.IsDir() || info.Mode().IsRegular()) {
				return 0
			}
		}
	}
	return s.ID
}

type Directory struct {
	Path       string `json:"path"`
	Selectable bool   `json:"selectable"`
}

func Directories(ctx context.Context, u *model.User, dir string) ([]Directory, error) {
	if !canonical(dir) || loadRoles(u) != nil {
		return nil, errors.New("invalid path")
	}
	ctx, abs, err := buildFsContext(ctx, u, dir)
	if err != nil || !readable(ctx, u, abs, true) {
		return nil, errors.New("not accessible")
	}
	if op.GetSingleStorage(abs) != nil && storageID(abs) == 0 {
		return nil, errors.New("unsupported directory")
	}
	objs, err := fs.List(ctx, abs, &fs.ListArgs{NoLog: true, NoUpdateIndex: true})
	if err != nil {
		return nil, err
	}
	out := make([]Directory, 0)
	for _, obj := range objs {
		child, err := utils.JoinUnderBase(abs, obj.GetName())
		if err != nil || !obj.IsDir() || !readable(ctx, u, child, true) {
			continue
		}
		out = append(out, Directory{Path: relativePath(u, child), Selectable: storageID(child) != 0 && checkAccess(ctx, u, child) == nil})
	}
	return out, nil
}

func NewPolicy(ctx context.Context, u *model.User, roots []string, p model.MCPPolicy) (string, error) {
	denied := errors.New("invalid or inaccessible folder")
	if len(roots) < 1 || len(roots) > 20 || loadRoles(u) != nil {
		return "", denied
	}
	if p.ReadLargeText && !p.ReadText || p.HashLocal && !p.Analyze {
		return "", denied
	}
	p.Base = utils.FixAndCleanPath(u.BasePath)
	p.Roots = nil
	slices.Sort(roots)
	for _, r := range roots {
		if !canonical(r) || r == "/" {
			return "", denied
		}
		req, abs, err := buildFsContext(ctx, u, r)
		if err != nil || !readable(ctx, u, abs, false) {
			return "", denied
		}
		id := storageID(abs)
		if id == 0 {
			return "", denied
		}
		obj, err := fs.Get(req, abs, &fs.GetArgs{NoLog: true})
		if err != nil || !obj.IsDir() {
			return "", denied
		}
		if !contains(&p, abs, id) {
			p.Roots = append(p.Roots, model.MCPRoot{Path: abs, StorageID: id})
		}
	}
	data, err := json.Marshal(p)
	return string(data), err
}

func contains(p *model.MCPPolicy, abs string, id uint) bool {
	for _, root := range p.Roots {
		if id != 0 && root.StorageID == id && utils.IsSubPath(root.Path, abs) {
			return true
		}
	}
	return false
}

// Rebuild the effective roots from live permissions on every request.
func effective(ctx context.Context, u *model.User, key *model.MCPKey) (*model.MCPPolicy, int) {
	a, err := db.MCPAccessFor(u)
	if err != nil || !a.Allows(key.PolicyVersion) {
		return nil, 0
	}
	p, n := effectiveRoots(ctx, u, key)
	if p != nil {
		a.Restrict(p)
	}
	return p, n
}

// Revalidate lengthy reads before returning content or analysis results.
func refreshedPolicy(ctx context.Context, u *model.User, key *model.MCPKey) *model.MCPPolicy {
	current, err := db.ActiveScopedKey(u.ID, key.ID)
	if err != nil || current.Revision != key.Revision || current.PolicyJSON != key.PolicyJSON {
		return nil
	}
	owner, err := db.GetUserById(u.ID)
	if err != nil || owner.Disabled || owner.IsGuest() || loadRoles(owner) != nil || owner.BasePath != u.BasePath || owner.Permission != u.Permission || !reflect.DeepEqual(owner.RolesDetail, u.RolesDetail) {
		return nil
	}
	active, _ := effective(ctx, owner, current)
	if active == nil || !slices.Equal(active.Roots, policy(ctx).Roots) {
		return nil
	}
	return active
}

func effectiveRoots(ctx context.Context, u *model.User, key *model.MCPKey) (*model.MCPPolicy, int) {
	var p model.MCPPolicy
	if key.PolicyVersion != 1 || json.Unmarshal([]byte(key.PolicyJSON), &p) != nil ||
		p.Base != utils.FixAndCleanPath(u.BasePath) || len(p.Roots) == 0 || len(p.Roots) > 20 {
		return nil, 0
	}
	n := len(p.Roots)
	p.Roots = slices.DeleteFunc(p.Roots, func(root model.MCPRoot) bool {
		return !canonical(root.Path) || root.Path == p.Base || root.StorageID == 0 || !readable(ctx, u, root.Path, false) || storageID(root.Path) != root.StorageID
	})
	return &p, n - len(p.Roots)
}

type KeyInfo struct {
	model.MCPKey
	Blocked     bool     `json:"policy_blocked,omitempty"`
	Reduced     bool     `json:"policy_reduced,omitempty"`
	Roots       []string `json:"roots"`
	Operations  []string `json:"operations"`
	Unavailable int      `json:"unavailable_root_count"`
}

func Describe(ctx context.Context, u *model.User, key model.MCPKey) KeyInfo {
	a, err := db.MCPAccessFor(u)
	if err != nil {
		return KeyInfo{MCPKey: key, Blocked: true}
	}
	return DescribeAccess(ctx, u, key, a)
}

func DescribeAccess(ctx context.Context, u *model.User, key model.MCPKey, a model.MCPAccess) KeyInfo {
	info := KeyInfo{MCPKey: key, Blocked: !a.Allows(key.PolicyVersion)}
	if info.Blocked {
		return info
	}
	if key.PolicyVersion != 1 {
		return info
	}
	p, n := effectiveRoots(ctx, u, &key)
	if p == nil {
		info.Unavailable = 1
		return info
	}
	info.Unavailable = n
	before := p.Operations()
	a.Restrict(p)
	info.Operations = p.Operations()
	info.Reduced = !slices.Equal(before, info.Operations)
	for _, r := range p.Roots {
		info.Roots = append(info.Roots, relativePath(u, r.Path))
	}
	return info
}

func canReadScoped(ctx context.Context, u *model.User, abs string) bool {
	p := policy(ctx)
	return p != nil && canonical(abs) && readable(ctx, u, abs, false) && contains(p, abs, storageID(abs))
}
