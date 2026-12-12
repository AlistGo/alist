package local

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/alist-org/alist/v3/internal/model"
)

// mkdevice creates a character device like /dev/null, which needs root.
func mkdevice(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mknod(path, syscall.S_IFCHR|0o644, 1<<8|3); err != nil {
		t.Skip("cannot create a device node:", err)
	}
}

func TestRemoveKeepsDeviceNodesItCannotCopy(t *testing.T) {
	failRename(t, syscall.EXDEV)

	for name, node := range map[string]string{"device": "null", "device in a folder": "docs/null"} {
		t.Run(name, func(t *testing.T) {
			root, bin := t.TempDir(), t.TempDir()
			path := filepath.Join(root, node)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			mkdevice(t, path)
			top := strings.Split(node, "/")[0]
			obj := &model.Object{Name: top, Path: filepath.Join(root, top), IsFolder: top != node}
			d := &Local{Addition: Addition{RecycleBinPath: bin}}

			err := d.Remove(context.Background(), obj)
			if err == nil || !strings.Contains(err.Error(), "special file") {
				t.Fatalf("error = %v, want the special file error", err)
			}
			if _, err := os.Lstat(path); err != nil {
				t.Fatal("device node is gone:", err)
			}
			assertGone(t, filepath.Join(bin, top))
		})
	}
}

func TestRemoveRecyclesNamedPipeAcrossDevices(t *testing.T) {
	failRename(t, syscall.EXDEV)
	root, bin := t.TempDir(), t.TempDir()
	src := filepath.Join(root, "pipe")
	if err := syscall.Mkfifo(src, 0o644); err != nil {
		t.Fatal(err)
	}
	d := &Local{Addition: Addition{RecycleBinPath: bin}}

	if err := d.Remove(context.Background(), &model.Object{Name: "pipe", Path: src}); err != nil {
		t.Fatal(err)
	}
	assertGone(t, src)
	info, err := os.Lstat(filepath.Join(bin, "pipe"))
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("recycled pipe = %v, err = %v", info, err)
	}
}
