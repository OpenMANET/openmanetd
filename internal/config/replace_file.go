package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/openmanet/openmanetd/internal/util/atomicfile"
	"github.com/rs/zerolog"
	"golang.org/x/sys/unix"
)

// leftoverAge is the age from which a temporary file counts as left over. A
// save takes far less, also one that another process makes at the same time.
const leftoverAge = time.Minute

// replaceFile gives the file at path new contents in one step, so nobody ever
// reads half a file, and a power cut leaves the old file or the new one. It
// writes a temporary file in the same directory and then calls rename, which is
// os.Rename except in tests.
//
// Once it returns nil, the new contents survive a power cut as far as the file
// system allows. An error of the sync that makes the rename durable is ignored:
// the file is replaced by then, so the save has not failed.
//
// The file keeps its mode and, where this process may set it, its owner. A
// symlink stays, and the file that it points to is replaced.
//
// The exception is a file that cannot be replaced because it is a mount of its
// own. It is written in place, so a reader can find half a file, and an error or
// a power cut can leave one. After any other error the old file is still whole.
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
		// Best effort: after an error a power cut could bring the old file back.
		_ = atomicfile.SyncDir(filepath.Dir(target))

		return nil
	}

	// Best effort: the error of the rename is the one worth reporting.
	_ = os.Remove(tmp)

	if !errors.Is(err, unix.EBUSY) {
		return fmt.Errorf("rename: %w", err)
	}

	// The file is a mount of its own, as it can be in a container. It cannot be
	// replaced, only written.
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return fmt.Errorf("write in place: %w", err)
	}

	if err = atomicfile.WriteAndClose(file, data); err != nil {
		return fmt.Errorf("write in place: %w", err)
	}

	return nil
}

// writeBeside writes data to a new temporary file in the directory of target,
// with the mode and the owner of target, and returns its name. After an error
// it leaves no file behind.
func writeBeside(target string, data []byte) (string, error) {
	info, err := os.Stat(target)
	if err != nil {
		return "", fmt.Errorf("inspect: %w", err)
	}

	name, err := atomicfile.WriteBeside(target, data, func(tmp *os.File) error { return takeOver(tmp, info) })
	if err != nil {
		return "", fmt.Errorf("write beside: %w", err)
	}

	return name, nil
}

// takeOver gives file the owner and the mode in info.
func takeOver(file *os.File, info os.FileInfo) error {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		// Only root may give a file away. For anybody else the new file is
		// their own.
		_ = file.Chown(int(stat.Uid), int(stat.Gid))
	}

	if err := file.Chmod(info.Mode()); err != nil {
		return fmt.Errorf("set mode: %w", err)
	}

	return nil
}

// removeLeftovers removes the temporary files of the file at path that stayed
// behind because a process ended during a save. They do no harm except for the
// room that they take, so an error is only logged, and the others are removed all
// the same. remove is os.Remove except in tests.
func removeLeftovers(path string, remove func(name string) error, log zerolog.Logger) {
	if path == "" {
		return
	}

	log = log.With().Str("path", path).Logger()

	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		log.Debug().Err(err).Msg("no config file to look for leftovers of")

		return
	}

	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		log.Debug().Err(err).Msg("leftovers of the config file not looked for")

		return
	}

	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), filepath.Base(target)+atomicfile.Infix) || !entry.Type().IsRegular() {
			continue
		}

		// Another process may finish its save meanwhile, so the file can be gone.
		info, err := entry.Info()
		if err == nil && time.Since(info.ModTime()) > leftoverAge {
			err = remove(filepath.Join(filepath.Dir(target), entry.Name()))
		}

		if err != nil {
			log.Debug().Err(err).Msg("leftover of the config file not removed")
		}
	}
}
