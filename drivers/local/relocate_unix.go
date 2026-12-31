//go:build linux || darwin

package local

import (
	"context"
	"fmt"
	"os"
	"runtime"

	"golang.org/x/sys/unix"
)

func directoryHandleID(f *os.File) (string, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &stat); err != nil {
		return "", err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Ino == 0 {
		return "", os.ErrInvalid
	}
	return fmt.Sprintf("%d/%d", stat.Dev, stat.Ino), nil
}

func relocateAt(ctx context.Context, from *os.File, old string, to *os.File, name, expected string) (string, error) {
	defer runtime.KeepAlive(from)
	defer runtime.KeepAlive(to)
	a, b := int(from.Fd()), int(to.Fd())
	var src, dst, file unix.Stat_t
	if err := unix.Fstat(a, &src); err != nil {
		return "", err
	}
	if err := unix.Fstat(b, &dst); err != nil {
		return "", err
	}
	if err := unix.Fstatat(a, old, &file, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return "", err
	}
	if file.Mode&unix.S_IFMT != unix.S_IFREG || file.Dev != dst.Dev || file.Dev != src.Dev {
		return "", os.ErrInvalid
	}
	version := fmt.Sprintf("%d/%d/%d/%d/%d/%v/%v", file.Dev, src.Ino, dst.Ino, file.Ino, file.Size, file.Mtim, file.Ctim)
	if expected == "" {
		return version, nil
	}
	if expected != version {
		return "", os.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return version, renameNoReplace(a, old, b, name)
}
