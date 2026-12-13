package local

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alist-org/alist/v3/internal/model"
)

// failRename makes rename fail with errno, as it does when the recycle bin
// is on a different device than the storage.
func failRename(t *testing.T, errno syscall.Errno) {
	t.Helper()
	orig := rename
	rename = func(oldpath, newpath string) error {
		return &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: errno}
	}
	t.Cleanup(func() { rename = orig })
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertContent(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("content of %s = %q, want %q", path, got, want)
	}
}

func assertGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s still exists (err = %v)", path, err)
	}
}

func TestRemoveToRecycleBinOnAnotherDevice(t *testing.T) {
	failRename(t, syscall.EXDEV)

	t.Run("file", func(t *testing.T) {
		root, bin := t.TempDir(), t.TempDir()
		src := filepath.Join(root, "empty.md")
		writeFile(t, src, "")
		d := &Local{Addition: Addition{RecycleBinPath: bin}}

		if err := d.Remove(context.Background(), &model.Object{Name: "empty.md", Path: src}); err != nil {
			t.Fatal(err)
		}
		assertGone(t, src)
		assertContent(t, filepath.Join(bin, "empty.md"), "")
	})

	t.Run("folder", func(t *testing.T) {
		root, bin := t.TempDir(), t.TempDir()
		src := filepath.Join(root, "docs")
		writeFile(t, filepath.Join(src, "sub", "a.txt"), "hello")
		d := &Local{Addition: Addition{RecycleBinPath: bin}}

		obj := &model.Object{Name: "docs", Path: src, IsFolder: true}
		if err := d.Remove(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
		assertGone(t, src)
		assertContent(t, filepath.Join(bin, "docs", "sub", "a.txt"), "hello")
	})

	t.Run("recycle bin inside the removed folder", func(t *testing.T) {
		src := filepath.Join(t.TempDir(), "docs")
		bin := filepath.Join(src, "bin")
		writeFile(t, filepath.Join(src, "a.txt"), "hello")
		if err := os.Mkdir(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		d := &Local{Addition: Addition{RecycleBinPath: bin}}

		obj := &model.Object{Name: "docs", Path: src, IsFolder: true}
		err := d.Remove(context.Background(), obj)
		if err == nil || !strings.Contains(err.Error(), "subfolder") {
			t.Fatalf("error = %v, want the subfolder error", err)
		}
		assertContent(t, filepath.Join(src, "a.txt"), "hello")
		assertGone(t, filepath.Join(bin, "docs"))
	})

	t.Run("failed copy keeps the source and leaves nothing in the bin", func(t *testing.T) {
		if os.Geteuid() <= 0 {
			t.Skip("needs a file that cannot be read")
		}
		root, bin := t.TempDir(), t.TempDir()
		src := filepath.Join(root, "docs")
		writeFile(t, filepath.Join(src, "a.txt"), "hello")
		writeFile(t, filepath.Join(src, "z.txt"), "secret")
		if err := os.Chmod(filepath.Join(src, "z.txt"), 0); err != nil {
			t.Fatal(err)
		}
		d := &Local{Addition: Addition{RecycleBinPath: bin}}

		obj := &model.Object{Name: "docs", Path: src, IsFolder: true}
		if err := d.Remove(context.Background(), obj); err == nil {
			t.Fatal("expected an error")
		}
		assertContent(t, filepath.Join(src, "a.txt"), "hello")
		assertGone(t, filepath.Join(bin, "docs"))
	})

	t.Run("dangling symlink of the same name in the bin", func(t *testing.T) {
		root, bin := t.TempDir(), t.TempDir()
		src := filepath.Join(root, "a.txt")
		writeFile(t, src, "hello")
		target := filepath.Join(root, "target")
		if err := os.Symlink(target, filepath.Join(bin, "a.txt")); err != nil {
			t.Skip("symlinks not available:", err)
		}
		d := &Local{Addition: Addition{RecycleBinPath: bin}}

		if err := d.Remove(context.Background(), &model.Object{Name: "a.txt", Path: src}); err != nil {
			t.Fatal(err)
		}
		assertGone(t, src)
		assertGone(t, target)
		copies, err := filepath.Glob(filepath.Join(bin, "a.txt_*"))
		if err != nil || len(copies) != 1 {
			t.Fatalf("recycled copies = %v, err = %v", copies, err)
		}
		assertContent(t, copies[0], "hello")
	})

	t.Run("does not merge into a folder already in the bin", func(t *testing.T) {
		root, bin := t.TempDir(), t.TempDir()
		src := filepath.Join(root, "docs")
		writeFile(t, filepath.Join(src, "a.txt"), "new")
		// occupy the plain name and every timestamped name Remove could pick
		taken := []string{filepath.Join(bin, "docs")}
		for i := 0; i < 5; i++ {
			stamp := time.Now().Add(time.Duration(i) * time.Second).Format("20060102150405")
			taken = append(taken, filepath.Join(bin, "docs_"+stamp))
		}
		for _, dir := range taken {
			writeFile(t, filepath.Join(dir, "a.txt"), "old")
		}
		d := &Local{Addition: Addition{RecycleBinPath: bin}}

		obj := &model.Object{Name: "docs", Path: src, IsFolder: true}
		if err := d.Remove(context.Background(), obj); err == nil {
			t.Fatal("expected an error")
		}
		assertContent(t, filepath.Join(src, "a.txt"), "new")
		for _, dir := range taken {
			assertContent(t, filepath.Join(dir, "a.txt"), "old")
		}
	})
}

func TestRemoveReturnsOtherRenameErrors(t *testing.T) {
	failRename(t, syscall.EACCES)
	root, bin := t.TempDir(), t.TempDir()
	src := filepath.Join(root, "a.txt")
	writeFile(t, src, "hello")
	d := &Local{Addition: Addition{RecycleBinPath: bin}}

	err := d.Remove(context.Background(), &model.Object{Name: "a.txt", Path: src})
	if !errors.Is(err, syscall.EACCES) {
		t.Fatalf("error = %v, want EACCES", err)
	}
	assertContent(t, src, "hello")
	assertGone(t, filepath.Join(bin, "a.txt"))
}

func TestRemoveKeepsSocketsItCannotCopy(t *testing.T) {
	failRename(t, syscall.EXDEV)

	for name, node := range map[string]string{"socket": "s", "socket in a folder": "d/s"} {
		t.Run(name, func(t *testing.T) {
			// socket paths are limited to about 100 bytes, too short for t.TempDir
			root, err := os.MkdirTemp("", "s")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(root) })
			path := filepath.Join(root, node)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("unix", path)
			if err != nil {
				t.Skip("unix sockets not available:", err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			bin := t.TempDir()
			top, _, isFolder := strings.Cut(node, "/")
			obj := &model.Object{Name: top, Path: filepath.Join(root, top), IsFolder: isFolder}
			d := &Local{Addition: Addition{RecycleBinPath: bin}}

			err = d.Remove(context.Background(), obj)
			if err == nil || !strings.Contains(err.Error(), "special file") {
				t.Fatalf("error = %v, want the special file error", err)
			}
			if _, err := os.Lstat(path); err != nil {
				t.Fatal("socket is gone:", err)
			}
			assertGone(t, filepath.Join(bin, top))
		})
	}
}

func TestRemoveMissingSourceAcrossDevices(t *testing.T) {
	failRename(t, syscall.EXDEV)
	d := &Local{Addition: Addition{RecycleBinPath: t.TempDir()}}
	obj := &model.Object{Name: "gone", Path: filepath.Join(t.TempDir(), "gone")}

	if err := d.Remove(context.Background(), obj); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v, want not exist", err)
	}
}

func TestRefuseSpecial(t *testing.T) {
	for _, tc := range []struct {
		mode    fs.FileMode
		refused bool
	}{
		{mode: 0},
		{mode: fs.ModeDir},
		{mode: fs.ModeSymlink},
		{mode: fs.ModeNamedPipe},
		{mode: fs.ModeDevice, refused: true},
		{mode: fs.ModeCharDevice, refused: true},
		{mode: fs.ModeSocket, refused: true},
		{mode: fs.ModeIrregular, refused: true},
	} {
		if err := refuseSpecial(tc.mode, "x"); (err != nil) != tc.refused {
			t.Errorf("refuseSpecial(%v) = %v, want refused %v", tc.mode, err, tc.refused)
		}
	}
}
