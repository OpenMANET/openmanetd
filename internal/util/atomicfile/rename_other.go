//go:build !linux

package atomicfile

import (
	"errors"
	"os"
)

// renameNoReplace needs renameat2, which only Linux has. The daemon runs on
// Linux; elsewhere a file is made with a hard link or not at all.
func renameNoReplace(from, to string) error {
	return &os.LinkError{Op: "renameat2", Old: from, New: to, Err: errors.ErrUnsupported}
}
