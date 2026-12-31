package local

import "golang.org/x/sys/unix"

func renameNoReplace(a int, old string, b int, name string) error {
	return unix.RenameatxNp(a, old, b, name, unix.RENAME_EXCL)
}
