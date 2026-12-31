package mcp

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alist-org/alist/v3/internal/fs"
	"github.com/alist-org/alist/v3/internal/model"
	"github.com/alist-org/alist/v3/internal/op"
	"github.com/alist-org/alist/v3/pkg/utils"
)

// Count each visible file path once. Negative sizes are unknown. Never add
// directory sizes, which can already include all of the children.
type usageTotals struct {
	Files   int   `json:"files"`
	Bytes   int64 `json:"known_bytes"`
	Unknown int   `json:"unknown_sizes"`
}

func (t *usageTotals) add(size int64) {
	t.Files++
	if size < 0 {
		t.Unknown++
		return
	}
	t.Bytes += size
}

type folderUsage struct {
	Path string `json:"path"`
	usageTotals
	Directories int    `json:"subdirectories"`
	Coverage    string `json:"coverage"`
	pending     int
}

// A folder whose own listing never returned must not look like an empty one.
func (f *folderUsage) finish() {
	if f.Coverage == "" {
		f.Coverage = "not_scanned"
	} else if f.pending > 0 && f.Coverage == "complete" {
		f.Coverage = "partial"
	}
}

type analyzedFile struct {
	Path     string    `json:"path"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	Driver   string    `json:"driver"`
	mount    uint
	hashes   fileDigests
}

type scanDirectory struct {
	abs   string
	mount uint
	depth int
	root  *folderUsage
	child *folderUsage
}

type fileScan struct {
	roots    []*folderUsage
	children []*folderUsage
	totals   usageTotals
	files    []analyzedFile
	reasons  []string
	visited  int
	starts   []model.MCPRoot
}

func newFileScan(roots []model.MCPRoot) *fileScan {
	return &fileScan{starts: roots, children: make([]*folderUsage, 0)}
}

func (s *fileScan) partial(reason string) {
	if !slices.Contains(s.reasons, reason) {
		s.reasons = append(s.reasons, reason)
	}
}

func (s *fileScan) walk(ctx context.Context, u *model.User, depth int, collectHashes bool) {
	if ctx.Value(partialKey) == true {
		s.partial("unavailable_roots")
	}
	defer func() {
		for _, root := range s.roots {
			root.finish()
		}
		for _, child := range s.children {
			child.finish()
		}
	}()
	queue := make([]scanDirectory, 0, analysisMaxDirs)
	for _, start := range s.starts {
		root := &folderUsage{Path: relativePath(u, start.Path), pending: 1}
		s.roots = append(s.roots, root)
		queue = append(queue, scanDirectory{abs: start.Path, mount: start.StorageID, root: root})
	}
	remaining := analysisMaxEntries
	for i := 0; i < len(queue); i++ {
		if ctx.Err() != nil {
			s.partial("timeout")
			break
		}
		if remaining == 0 {
			s.partial("entry_limit")
			break
		}
		dir := queue[i]
		incomplete := false
		mark := func(reason string) { s.partial(reason); incomplete = true }
		listing := dir.root
		if dir.depth > 0 {
			listing = dir.child
		}
		unavailable := func() {
			s.partial("directory_unavailable")
			if dir.depth <= 1 {
				listing.Coverage = "unavailable"
			}
		}
		if !canReadScoped(ctx, u, dir.abs) || storageID(dir.abs) != dir.mount {
			unavailable()
			continue
		}
		d := op.GetSingleStorage(dir.abs)
		if d == nil || d.GetStorage().ID != dir.mount {
			unavailable()
			continue
		}
		driver := d.Config().Name
		folderCtx, abs, err := buildFsContext(ctx, u, relativePath(u, dir.abs))
		if err != nil || abs != dir.abs {
			unavailable()
			continue
		}
		list, err := fs.List(folderCtx, abs, &fs.ListArgs{NoLog: true, NoUpdateIndex: true})
		if ctx.Err() != nil {
			s.partial("timeout")
			break
		}
		if err != nil || d != op.GetSingleStorage(abs) {
			unavailable()
			continue
		}
		s.visited++
		if dir.depth <= 1 {
			listing.Coverage = "complete"
		}
		// Reserve a share of the budget for other requested roots before
		// processing descendants. Drivers can return an entire directory at once.
		allowance := remaining / max(1, len(s.starts)-i)
		if len(list) > allowance {
			mark("entry_limit")
			list = list[:allowance]
		}
		remaining -= len(list)
		for _, obj := range list {
			if ctx.Err() != nil {
				s.partial("timeout")
				return
			}
			child, err := utils.JoinUnderBase(abs, obj.GetName())
			if err != nil || !utf8.ValidString(child) || len(child) > 2048 {
				mark("invalid_entry")
				continue
			}
			// Separate grants for nested mounts have their own queue entries.
			if storageID(child) != dir.mount || !readable(ctx, u, child, false) {
				continue
			}
			rel := relativePath(u, child)
			if len(rel) > 1024 {
				mark("path_limit")
				continue
			}
			if obj.IsDir() {
				dir.root.Directories++
				if dir.child != nil {
					dir.child.Directories++
				}
				if dir.depth >= depth {
					mark("depth_limit")
					continue
				}
				if len(queue) >= analysisMaxDirs {
					mark("directory_limit")
					continue
				}
				bucket := dir.child
				if bucket == nil {
					bucket = &folderUsage{Path: rel}
					s.children = append(s.children, bucket)
				}
				dir.root.pending++
				bucket.pending++
				queue = append(queue, scanDirectory{abs: child, mount: dir.mount, depth: dir.depth + 1, root: dir.root, child: bucket})
				continue
			}
			size := obj.GetSize()
			if size < 0 {
				mark("unknown_sizes")
			} else if size > maxExactBytes-s.totals.Bytes {
				size = -1
				mark("size_overflow")
			}
			s.totals.add(size)
			dir.root.add(size)
			if dir.child != nil {
				dir.child.add(size)
			}
			f := analyzedFile{Path: rel, Size: size, Modified: obj.ModTime(), Driver: driver, mount: dir.mount}
			if collectHashes && size > 0 {
				f.hashes = providerDigests(obj, driver)
			}
			s.files = append(s.files, f)
		}
		if !incomplete {
			dir.root.pending--
			if dir.child != nil {
				dir.child.pending--
			}
		}
	}
}

func (s *fileScan) usage(out map[string]any, limit int) {
	categories := map[string]*usageTotals{}
	for _, file := range s.files {
		category := fileCategory(file.Path)
		if categories[category] == nil {
			categories[category] = &usageTotals{}
		}
		categories[category].add(file.Size)
	}
	slices.SortFunc(s.children, func(a, b *folderUsage) int {
		if n := cmp.Compare(b.Bytes, a.Bytes); n != 0 {
			return n
		}
		return strings.Compare(a.Path, b.Path)
	})
	out["categories"] = categories
	out["directories"] = s.children[:min(limit, len(s.children))]
	out["has_more"] = len(s.children) > limit
}

func (s *fileScan) largest(out map[string]any, o analysisOptions) {
	slices.SortFunc(s.files, func(a, b analyzedFile) int {
		if n := cmp.Compare(b.Size, a.Size); n != 0 {
			return n
		}
		return strings.Compare(a.Path, b.Path)
	})
	count := 0
	for _, f := range s.files {
		if f.Size < o.minimum {
			break
		}
		count++
	}
	files := make([]analyzedFile, min(count, o.limit))
	copy(files, s.files)
	out["files"] = files
	out["matching_files"] = count
	out["has_more"] = count > o.limit
}
