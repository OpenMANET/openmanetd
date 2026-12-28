// Package atomicfile puts new contents at a path so that nobody reads half a
// file, also after a power cut: they are written beside the path, synced, and
// only then moved to it.
package atomicfile

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Infix stands between the name of a file and the random end of the name of its
// temporary files.
const Infix = ".tmp-"

// File is a file that can be written, synced and closed, as an *os.File can.
type File interface {
	io.WriteCloser
	Sync() error
}

// Create makes the file at path with data and mode. A file that is there, or
// appears meanwhile, is never replaced; the error is then fs.ErrExist. It moves
// the new file into place with a hard link, or, where the file system has none,
// such as vfat and exfat, with a rename that does not replace. A file system
// that can do neither gets no file, and an error.
func Create(path string, data []byte, mode os.FileMode) error {
	return create(path, data, mode, os.Link, SyncDir)
}

func create(path string, data []byte, mode os.FileMode,
	link func(from, to string) error, syncDir func(dir string) error,
) error {
	tmp, err := WriteBeside(path, data, func(f *os.File) error { return setMode(f, mode) })
	if err != nil {
		return err
	}

	// After a rename there is nothing to remove. Otherwise this is best effort:
	// a second name of the new file, or a file that nothing reads, stays.
	defer func() { _ = os.Remove(tmp) }()

	// Unlike a plain rename, a link fails when the name is taken.
	if err = link(tmp, path); errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("link: %w", err)
	} else if err != nil {
		if moveErr := renameNoReplace(tmp, path); moveErr != nil {
			return fmt.Errorf("link: %w, and rename without replacing: %w", err, moveErr)
		}
	}

	// Removed before the sync, so that one sync makes both changes durable.
	_ = os.Remove(tmp)

	// Best effort: the file is in place, so it has been created.
	_ = syncDir(filepath.Dir(path))

	return nil
}

// setMode gives f the mode outright: the umask narrows the mode of a new file.
func setMode(f *os.File, mode os.FileMode) error {
	if err := f.Chmod(mode); err != nil {
		return fmt.Errorf("set mode: %w", err)
	}

	return nil
}

// WriteBeside writes data to a new temporary file in the directory of path and
// returns its name. prepare sets up the file, its mode for one, before the data
// is in it. After an error no file is left behind.
func WriteBeside(path string, data []byte, prepare func(*os.File) error) (name string, err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+Infix+"*")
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

	if err = prepare(tmp); err != nil {
		return "", err
	}

	if err = WriteAndClose(tmp, data); err != nil {
		return "", err
	}

	return tmp.Name(), nil
}

// WriteAndClose writes data to file, waits until it is on the disk, and closes
// the file in any case.
func WriteAndClose(file File, data []byte) (err error) {
	defer func() {
		if closeErr := file.Close(); err == nil && closeErr != nil {
			err = fmt.Errorf("close: %w", closeErr)
		}
	}()

	if _, err = file.Write(data); err != nil {
		return fmt.Errorf("write: %w", err)
	}

	if err = file.Sync(); err != nil {
		return fmt.Errorf("sync: %w", err)
	}

	return nil
}

// SyncDir makes a new or changed name in dir survive a power cut.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open directory: %w", err)
	}

	// Nothing was written through d, so closing it cannot lose anything.
	defer func() { _ = d.Close() }()

	if err = d.Sync(); err != nil {
		return fmt.Errorf("sync directory: %w", err)
	}

	return nil
}
