//go:build windows || linux || darwin

package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/alist-org/alist/v3/internal/driver"
	"github.com/alist-org/alist/v3/internal/model"
)

var _ driver.ExclusiveRelocator = (*Local)(nil)

func (d *Local) CanRelocateExclusive() bool { return true }

func (d *Local) RelocationVersion(ctx context.Context, r driver.Relocation) (string, error) {
	return d.relocation(ctx, r.Source, r.TargetDir, r.TargetName, "")
}

func (d *Local) RelocateExclusive(ctx context.Context, r driver.Relocation, expected string) error {
	if expected == "" {
		return os.ErrInvalid
	}
	_, err := d.relocation(ctx, r.Source, r.TargetDir, r.TargetName, expected)
	return err
}

// Keep both parent directories open until the OS commits the rename.
// Relative names cannot escape the mount, even if a parent path is replaced.
func (d *Local) relocation(ctx context.Context, source, dstDir model.Obj, name, expected string) (string, error) {
	old := source.GetName()
	for _, part := range []string{old, name} {
		if !filepath.IsLocal(part) || part == "." || filepath.Base(part) != part || strings.ContainsAny(part, "/\\:") || strings.TrimRight(part, " .") != part {
			return "", os.ErrInvalid
		}
	}
	if source.IsDir() || !dstDir.IsDir() || filepath.Base(source.GetPath()) != old {
		return "", os.ErrInvalid
	}
	base := d.GetRootPath()
	root, err := os.OpenRoot(base)
	if err != nil {
		return "", err
	}
	defer root.Close()
	openDir := func(p string) (*os.File, string, error) {
		rel, err := filepath.Rel(base, p)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, "", os.ErrInvalid
		}
		current := "."
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			current = filepath.Join(current, part)
			info, err := root.Lstat(current)
			if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return nil, "", os.ErrInvalid
			}
		}
		f, err := root.Open(rel)
		return f, rel, err
	}
	from, src, err := openDir(filepath.Dir(source.GetPath()))
	if err != nil {
		return "", err
	}
	defer from.Close()
	to, dst, err := openDir(dstDir.GetPath())
	if err != nil {
		return "", err
	}
	defer to.Close()
	info, err := root.Lstat(filepath.Join(src, old))
	if err != nil || !info.Mode().IsRegular() || info.Size() != source.GetSize() || !info.ModTime().Equal(source.ModTime()) {
		return "", os.ErrInvalid
	}
	if _, err = root.Lstat(filepath.Join(dst, name)); err == nil {
		return "", os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return relocateAt(ctx, from, old, to, name, expected)
}
