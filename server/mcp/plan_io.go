package mcp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/internal/stream"
	"github.com/alist-org/alist/v3/pkg/http_range"
	"github.com/alist-org/alist/v3/pkg/utils"
	"github.com/alist-org/alist/v3/server/common"
)

const maxPlanFile = 16 << 20
const maxPlanBytes = 64 << 20
const maxPlanText = 16 << 10

type planVersion struct {
	ID             uint
	MountTime      int64
	ObjectID, Hash string
	ParentID       string `json:",omitempty"`
	RelocationID   string `json:",omitempty"`
	Modified       int64
}

type PlanItem struct {
	ParentPlanned bool         `json:"parent_planned,omitempty"`
	Month         string       `json:"month,omitempty"`
	RenameRule    *renameMatch `json:"rename_rule,omitempty"`
	Rule          *ruleMatch   `json:"rule,omitempty"`
	Category      string       `json:"category,omitempty"`
	SourceDriver  string       `json:"source_driver,omitempty"`
	TargetDriver  string       `json:"target_driver,omitempty"`
	Source        string       `json:"source,omitempty"`
	Target        string       `json:"target"`
	Size          int64        `json:"size"`
	State         string       `json:"state"`
	from, to      planVersion
}

type location struct {
	storage driver.Driver
	dir     string
	obj     model.Obj
	parent  model.Obj
}

func safePlanPath(s string) bool {
	return len(s) <= 1024 && canonical(s) && utf8.ValidString(s) && !strings.ContainsAny(s, "\\:") &&
		!strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Cf) })
}

func permitPlanPath(ctx context.Context, u *model.User, abs string, bit uint) bool {
	perm := common.MergeRolePermissions(u, abs)
	return readable(ctx, u, abs, false) && common.HasPermission(perm, common.PermMCPManage) && common.HasPermission(perm, bit)
}

// A proposed filename may not exist. Bind it to the validated parent and check
// child-specific permissions and nested mounts separately.
func authorizedLocation(ctx context.Context, u *model.User, rel string, bit uint) (location, bool) {
	return checkedLocation(ctx, u, rel, bit, false)
}

// During a folder tree preview only, an earlier approved path can be the
// future parent. Its permissions and mount must already be in scope.
func checkedLocation(ctx context.Context, u *model.User, rel string, bit uint, plannedParent bool) (location, bool) {
	if !safePlanPath(rel) || rel == "/" || strings.HasPrefix(path.Base(rel), ".") || strings.TrimRight(path.Base(rel), " .") != path.Base(rel) {
		return location{}, false
	}
	abs, err := u.JoinPath(rel)
	if err != nil {
		return location{}, false
	}
	parent := path.Dir(abs)
	if (!plannedParent && !canReadScoped(ctx, u, parent)) || !permitPlanPath(ctx, u, parent, bit) || !permitPlanPath(ctx, u, abs, bit) {
		return location{}, false
	}
	d, dir, err := op.GetStorageAndActualPath(parent)
	if err != nil || d != op.GetSingleStorage(abs) || !contains(policy(ctx), abs, d.GetStorage().ID) ||
		(plannedParent && (bit != common.PermWrite || d != op.GetSingleStorage(parent) || !contains(policy(ctx), parent, d.GetStorage().ID))) {
		return location{}, false
	}
	if bit == common.PermCopy && !canReadScoped(ctx, u, abs) {
		return location{}, false
	}
	return location{storage: d, dir: dir}, true
}

func (l location) version(source bool) planVersion {
	s := l.storage.GetStorage()
	v := planVersion{ID: s.ID, MountTime: s.Modified.UnixNano(), ObjectID: l.obj.GetID()}
	if source {
		v.Hash = l.obj.GetHash().String()
		v.Modified = l.obj.ModTime().UnixNano()
	}
	return v
}

// A cached folder ID can still resolve after the folder was moved out of
// scope. Resolve ID-based paths from the configured root with live listings.
func (l location) liveListing(ctx context.Context) (model.Obj, []model.Obj, error) {
	return l.listing(ctx, false)
}

// Only serial, read-only passes share listings. Each execution and each
// post-write confirmation runs outside this context.
type listingPassKey struct{}
type listingKey struct {
	storage driver.Driver
	dir     string
}
type listedDirectory struct {
	parent model.Obj
	files  []model.Obj
}
type listingPass struct {
	entries map[listingKey]listedDirectory
	count   int
}

func withListingPass(ctx context.Context) context.Context {
	return context.WithValue(ctx, listingPassKey{}, &listingPass{entries: make(map[listingKey]listedDirectory)})
}

// Bind remote path-based mutations to fresh folder IDs as well. The mount
// root itself may be a synthetic object with only a configured path.
func (l location) relocationListing(ctx context.Context) (model.Obj, []model.Obj, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	pass, _ := ctx.Value(listingPassKey{}).(*listingPass)
	key := listingKey{storage: l.storage, dir: l.dir}
	if pass != nil {
		if prior, ok := pass.entries[key]; ok {
			return prior.parent, prior.files, nil
		}
	}
	_, mover := l.storage.(driver.ExclusiveRelocator)
	_, mkdir := l.storage.(driver.ExclusiveDirectoryCreator)
	parent, files, err := l.listing(ctx, (mover || mkdir) && !l.storage.Config().OnlyLocal)
	if err == nil && pass != nil && pass.count+len(files) <= 8192 {
		pass.entries[key] = listedDirectory{parent: parent, files: files}
		pass.count += len(files)
	}
	return parent, files, err
}

func (l location) listing(ctx context.Context, refreshParents bool) (model.Obj, []model.Obj, error) {
	args := model.ListArgs{Refresh: true, NoUpdateIndex: true}
	if l.storage.Config().CheckStatus && l.storage.GetStorage().Status != op.WORK {
		return nil, nil, os.ErrNotExist
	}
	_, byID := l.storage.GetAddition().(driver.IRootId)
	if !byID && !refreshParents {
		dir, err := op.GetUnwrap(ctx, l.storage, l.dir)
		if err != nil || !dir.IsDir() {
			return nil, nil, os.ErrNotExist
		}
		files, err := op.List(ctx, l.storage, l.dir, args)
		return dir, files, err
	}
	dir, err := op.GetUnwrap(ctx, l.storage, "/")
	if err != nil || !dir.IsDir() || (byID && dir.GetID() == "") || (!byID && !path.IsAbs(dir.GetPath())) {
		return nil, nil, os.ErrNotExist
	}
	list := func(parent model.Obj) ([]model.Obj, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		files, err := l.storage.List(ctx, parent, args)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if s, ok := f.(model.SetPath); ok && f.GetPath() == "" && parent.GetPath() != "" {
				s.SetPath(path.Join(parent.GetPath(), f.GetName()))
			}
		}
		return files, nil
	}
	for _, part := range strings.Split(strings.Trim(l.dir, "/"), "/") {
		if part == "" {
			continue
		}
		files, err := list(dir)
		if err != nil {
			return nil, nil, err
		}
		var child model.Obj
		for _, f := range files {
			if model.WrapObjName(f).GetName() != part {
				continue
			}
			if child != nil || !f.IsDir() || f.GetID() == "" || f.GetName() != part {
				return nil, nil, os.ErrInvalid
			}
			if !byID && f.GetPath() != path.Join(dir.GetPath(), part) {
				return nil, nil, os.ErrInvalid
			}
			child = f
		}
		if child == nil {
			return nil, nil, os.ErrNotExist
		}
		dir = child
	}
	files, err := list(dir)
	if err != nil {
		return nil, nil, err
	}
	model.WrapObjsName(files)
	return dir, files, nil
}

func (l *location) findSource(ctx context.Context, name string) bool {
	parent, files, err := l.liveListing(ctx)
	if err != nil {
		return false
	}
	return l.selectSource(parent, files, name)
}

func (l *location) selectSource(parent model.Obj, files []model.Obj, name string) bool {
	l.parent = parent
	for _, f := range files {
		if f.GetName() != name {
			continue
		}
		if l.obj != nil || f.IsDir() || model.UnwrapObj(f).GetName() != name {
			return false
		}
		l.obj = model.UnwrapObj(f)
	}
	return l.obj != nil
}

// Refresh the listing so the review cannot rely on cached source metadata.
// Use the driver object from this listing for the actual read.
func inspectItem(ctx context.Context, u *model.User, item PlanItem) (PlanItem, location, location) {
	var src, dst location
	var ok bool
	item.State = "unavailable"
	if item.Source != "" {
		src, ok = authorizedLocation(ctx, u, item.Source, common.PermCopy)
		if !ok {
			return item, src, dst
		}
		item.SourceDriver = src.storage.Config().Name
		if !src.findSource(ctx, path.Base(item.Source)) {
			return item, src, dst
		}
		item.Size = src.obj.GetSize()
		item.from = src.version(true)
		if item.Size < 0 || item.Size > maxPlanFile {
			item.State = "size_limit"
			return item, src, dst
		}
		if src.obj.ModTime().IsZero() && len(src.obj.GetHash().Export()) == 0 {
			item.State = "unknown_version"
			return item, src, dst
		}
	}
	dst, ok = authorizedLocation(ctx, u, item.Target, common.PermWrite)
	if !ok {
		return item, src, dst
	}
	item.TargetDriver = dst.storage.Config().Name
	creator, ok := dst.storage.(driver.ExclusiveCreator)
	if !ok || !creator.CanCreateExclusive() {
		item.State = "unsupported_target"
		return item, src, dst
	}
	if validator, ok := dst.storage.(driver.ExclusiveFileValidator); ok && !validator.SupportsExclusiveFile(path.Base(item.Target), item.Size) {
		item.State = "unsupported_file"
		return item, src, dst
	}
	dir, files, err := dst.liveListing(ctx)
	if err != nil {
		return item, src, dst
	}
	dst.obj = dir
	item.to = dst.version(false)
	for _, f := range files {
		if strings.EqualFold(f.GetName(), path.Base(item.Target)) {
			item.State = "conflict"
			return item, src, dst
		}
	}
	item.State = "ready"
	return item, src, dst
}

func readPlanSource(ctx context.Context, src location) ([]byte, error) {
	size := src.obj.GetSize()
	if size == 0 {
		return []byte{}, nil
	}
	link, err := src.storage.Link(ctx, src.obj, model.LinkArgs{Header: http.Header{}})
	if err != nil {
		return nil, err
	}
	ss, err := stream.NewSeekableStream(stream.FileStream{Ctx: ctx, Obj: src.obj, Closers: utils.EmptyClosers()}, link)
	if err != nil {
		return nil, err
	}
	defer ss.Close()
	reader, err := ss.RangeRead(http_range.Range{Length: size})
	if err != nil {
		return nil, err
	}
	if closer, ok := reader.(io.Closer); ok {
		defer closer.Close()
	}
	data, err := io.ReadAll(io.LimitReader(reader, size+1))
	if err != nil || int64(len(data)) != size {
		return nil, errors.New("incomplete source")
	}
	return data, nil
}

// 115 and Aliyun expose the SHA-1 of the original file. A signed URL may
// return a transformed file or an error document even when length matches.
func matchesSource(obj model.Obj, data []byte) bool {
	if v, ok := obj.(interface{ MatchesContent([]byte) bool }); ok {
		return v.MatchesContent(data)
	}
	want := obj.GetHash().GetHash(utils.SHA1)
	return want == "" || strings.EqualFold(want, utils.HashData(utils.SHA1, data))
}

func executeItem(ctx context.Context, p Plan, item PlanItem) string {
	ctx, u, ok := p.authorize(ctx)
	if !ok {
		return "access_changed"
	}
	check, src, dst := p.inspect(ctx, u, item)
	if check.State != "ready" {
		return check.State
	}
	if check != item {
		return "changed"
	}
	if p.Operation != "" {
		return executeRelocation(ctx, p, item, src, dst)
	}
	data := []byte(p.Text)
	if item.Source != "" {
		var err error
		data, err = readPlanSource(ctx, src)
		if err != nil {
			return "read_failed"
		}
		if !matchesSource(src.obj, data) {
			return "source_mismatch"
		}
		// The read may have taken minutes. Revalidate the identity and both
		// endpoints before any write, including for the last item of a batch.
		ctx, u, ok = p.authorize(ctx)
		if !ok {
			return "access_changed"
		}
		check, _, dst = inspectItem(ctx, u, item)
		if check.State != "ready" {
			return check.State
		}
		if check != item {
			return "changed"
		}
	}
	if ctx.Err() != nil {
		return "timeout"
	}
	// A remote directory listing can outlive the key or a role assignment.
	ctx, u, ok = p.authorize(ctx)
	if !ok {
		return "access_changed"
	}
	target, allowed := authorizedLocation(ctx, u, item.Target, common.PermWrite)
	if !allowed || target.storage != dst.storage {
		return "access_changed"
	}
	if item.Source != "" {
		source, allowed := authorizedLocation(ctx, u, item.Source, common.PermCopy)
		if !allowed || source.storage != src.storage {
			return "access_changed"
		}
	}
	err := dst.storage.(driver.ExclusiveCreator).CreateExclusive(ctx, dst.obj, path.Base(item.Target), data)
	if errors.Is(err, os.ErrExist) {
		return "conflict"
	}
	if err != nil {
		return "write_failed"
	}
	op.ClearCache(dst.storage, dst.dir)
	return "succeeded"
}
