//go:build windows || linux || darwin

package local

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
)

var _ driver.ExclusiveDirectoryCreator = (*Local)(nil)

// Open components relative to a held root. Reject links at every level,
// including a directory replaced after the approval was displayed.
func (d *Local) openDirectory(dir model.Obj) (*os.Root, error) {
	rel, err := filepath.Rel(d.GetRootPath(), dir.GetPath())
	if err != nil || !dir.IsDir() || !filepath.IsLocal(rel) {
		return nil, os.ErrInvalid
	}
	root, err := os.OpenRoot(d.GetRootPath())
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "." {
			continue
		}
		next, err := openChildDirectory(root, part)
		root.Close()
		if err != nil {
			return nil, err
		}
		root = next
	}
	return root, nil
}

func openChildDirectory(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, os.ErrInvalid
	}
	child, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := child.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		child.Close()
		return nil, os.ErrInvalid
	}
	return child, nil
}

func directoryID(root *os.Root) (string, error) {
	f, err := root.Open(".")
	if err != nil {
		return "", err
	}
	defer f.Close()
	return directoryHandleID(f)
}

func (d *Local) DirectoryIdentity(dir model.Obj) (string, error) {
	root, err := d.openDirectory(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return directoryID(root)
}

func (d *Local) MkdirExclusive(ctx context.Context, parent model.Obj, name, expected string) (string, error) {
	if name == "." || !filepath.IsLocal(name) || filepath.Base(name) != name || strings.ContainsAny(name, "/\\:") || strings.TrimRight(name, " .") != name {
		return "", os.ErrInvalid
	}
	root, err := d.openDirectory(parent)
	if err != nil {
		return "", err
	}
	defer root.Close()
	id, err := directoryID(root)
	if err != nil || id == "" || id != expected {
		return "", os.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := root.Mkdir(name, os.FileMode(d.mkdirPerm)); err != nil {
		return "", err
	}
	child, err := openChildDirectory(root, name)
	if err != nil {
		return "", driver.ErrDirectoryUnconfirmed
	}
	defer child.Close()
	id, err = directoryID(child)
	if err != nil || id == "" {
		return "", driver.ErrDirectoryUnconfirmed
	}
	return id, nil
}
