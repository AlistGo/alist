package local

import "golang.org/x/sys/unix"

func renameNoReplace(a int, old string, b int, name string) error {
	return unix.Renameat2(a, old, b, name, unix.RENAME_NOREPLACE)
}
