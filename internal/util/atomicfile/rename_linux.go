package atomicfile

import (
	"os"

	"golang.org/x/sys/unix"
)

// renameNoReplace moves from to to, and fails with fs.ErrExist when to is taken.
func renameNoReplace(from, to string) error {
	if err := unix.Renameat2(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_NOREPLACE); err != nil {
		return &os.LinkError{Op: "renameat2", Old: from, New: to, Err: err}
	}

	return nil
}
