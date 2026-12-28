package local

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

func directoryHandleID(f *os.File) (string, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return "", err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (info.FileIndexHigh == 0 && info.FileIndexLow == 0) {
		return "", os.ErrInvalid
	}
	return fmt.Sprintf("%d/%d/%d/%v", info.VolumeSerialNumber, info.FileIndexHigh, info.FileIndexLow, info.CreationTime), nil
}

// FILE_RENAME_INFORMATION with ReplaceIfExists left zero. The kernel resolves
// the destination relative to the opened directory handle.
type exclusiveRenameInfo struct {
	Flags  uint32
	Root   windows.Handle
	Length uint32
	Name   [256]uint16
}

func relocateAt(ctx context.Context, from *os.File, old string, to *os.File, name, expected string) (string, error) {
	defer runtime.KeepAlive(from)
	defer runtime.KeepAlive(to)
	a, b := windows.Handle(from.Fd()), windows.Handle(to.Fd())
	var src, dst, file windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(a, &src); err != nil {
		return "", err
	}
	if err := windows.GetFileInformationByHandle(b, &dst); err != nil {
		return "", err
	}
	oldName, err := windows.NewNTUnicodeString(old)
	if err != nil {
		return "", err
	}
	attr := windows.OBJECT_ATTRIBUTES{RootDirectory: a, ObjectName: oldName}
	attr.Length = uint32(unsafe.Sizeof(attr))
	var h windows.Handle
	var ios windows.IO_STATUS_BLOCK
	access := uint32(windows.FILE_READ_ATTRIBUTES)
	if expected != "" {
		access |= windows.DELETE
	}
	err = windows.NtCreateFile(&h, access, &attr, &ios, nil, 0, windows.FILE_SHARE_READ,
		windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT, 0, 0)
	if err != nil {
		return "", err
	}
	defer windows.CloseHandle(h)
	if err := windows.GetFileInformationByHandle(h, &file); err != nil {
		return "", err
	}
	if file.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 ||
		file.VolumeSerialNumber != src.VolumeSerialNumber || file.VolumeSerialNumber != dst.VolumeSerialNumber {
		return "", os.ErrInvalid
	}
	index := func(i windows.ByHandleFileInformation) uint64 {
		return uint64(i.FileIndexHigh)<<32 | uint64(i.FileIndexLow)
	}
	if index(src) == 0 || index(dst) == 0 || index(file) == 0 {
		return "", os.ErrInvalid
	}
	version := fmt.Sprintf("%d/%d/%d/%d/%d/%d/%v/%v", file.VolumeSerialNumber, index(src), index(dst), index(file), file.FileSizeHigh, file.FileSizeLow, file.CreationTime, file.LastWriteTime)
	var info exclusiveRenameInfo
	encoded, err := windows.UTF16FromString(name)
	if err != nil || len(encoded) > len(info.Name) {
		return "", os.ErrInvalid
	}
	if expected == "" {
		return version, nil
	}
	if version != expected {
		return "", os.ErrInvalid
	}
	info.Root = b
	info.Length = uint32(len(encoded)-1) * 2
	copy(info.Name[:], encoded)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	err = windows.NtSetInformationFile(h, &ios, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), windows.FileRenameInformation)
	if err == windows.STATUS_OBJECT_NAME_COLLISION {
		return "", os.ErrExist
	}
	return version, err
}
