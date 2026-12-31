package local

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"

	"github.com/alist-org/alist/v3/internal/model"
)

func (d *Local) CanCreateExclusive() bool { return true }

// Only publish a complete file. Link fails if a competing writer won the name.
// Filesystems without hard links fail closed.
func (d *Local) CreateExclusive(ctx context.Context, dir model.Obj, name string, data []byte) error {
	if !filepath.IsLocal(name) || filepath.Base(name) != name || strings.ContainsAny(name, "\\/:") {
		return os.ErrInvalid
	}
	rel, err := filepath.Rel(d.GetRootPath(), dir.GetPath())
	if err != nil || !filepath.IsLocal(rel) {
		return os.ErrInvalid
	}
	root, err := os.OpenRoot(d.GetRootPath())
	if err != nil {
		return err
	}
	defer root.Close()
	parent, err := root.OpenRoot(rel)
	if err != nil {
		return err
	}
	defer parent.Close()
	tmp := ".alist-" + rand.Text() + ".part"
	f, err := parent.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer parent.Remove(tmp)
	_, err = f.Write(data)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return parent.Link(tmp, name)
}
