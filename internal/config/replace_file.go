package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// replaceFile gives the file at path new contents in one step, so nobody ever
// reads half a file, and a power cut leaves the old file or the new one. It
// writes a temporary file in the same directory and then calls rename, which is
// os.Rename except in tests.
//
// The file keeps its mode and, where this process may set it, its owner. A
// symlink stays, and the file that it points to is replaced. After an error the
// old file is still whole, unless it had to be written in place.
func replaceFile(path string, data []byte, rename func(from, to string) error) error {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("resolve: %w", err)
	}

	// A rename needs the right to write the directory, not the file. Without
	// this check a write-protected file would be replaced all the same.
	if err = unix.Access(target, unix.W_OK); err != nil {
		return fmt.Errorf("%s: %w", target, err)
	}

	tmp, err := writeBeside(target, data)
	if err != nil {
		return err
	}

	if err = rename(tmp, target); err == nil {
		return nil
	}

	// Best effort: the error of the rename is the one worth reporting.
	_ = os.Remove(tmp)

	if !errors.Is(err, unix.EBUSY) {
		return fmt.Errorf("rename: %w", err)
	}

	// The file is a mount of its own, as it can be in a container. It cannot be
	// replaced, only written.
	if err = os.WriteFile(target, data, 0o644); err != nil {
		return fmt.Errorf("write in place: %w", err)
	}

	return nil
}

// writeBeside writes data to a new temporary file in the directory of target,
// with the mode and the owner of target, and returns its name. After an error
// it leaves no file behind.
func writeBeside(target string, data []byte) (name string, err error) {
	info, err := os.Stat(target)
	if err != nil {
		return "", fmt.Errorf("inspect: %w", err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(target), filepath.Base(target)+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("create temporary file: %w", err)
	}

	defer func() {
		if err != nil {
			// Best effort: the file may already be closed, and the first
			// error is the one worth reporting.
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()

	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		// Only root may give a file away. For anybody else the new file is
		// their own.
		_ = tmp.Chown(int(stat.Uid), int(stat.Gid))
	}

	if err = tmp.Chmod(info.Mode()); err != nil {
		return "", fmt.Errorf("set mode: %w", err)
	}

	if _, err = tmp.Write(data); err != nil {
		return "", fmt.Errorf("write: %w", err)
	}

	if err = tmp.Sync(); err != nil {
		return "", fmt.Errorf("sync: %w", err)
	}

	if err = tmp.Close(); err != nil {
		return "", fmt.Errorf("close: %w", err)
	}

	return tmp.Name(), nil
}
