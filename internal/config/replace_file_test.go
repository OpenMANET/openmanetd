package config

import (
	"bytes"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// requireOnly checks that dir holds the file name with content and nothing
// else, so no temporary file either.
func requireOnly(t *testing.T, dir, name, content string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1, "files in %s", dir)
	require.Equal(t, name, entries[0].Name())

	data, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	require.Equal(t, content, string(data))
}

// lowerLimit sets the soft limit of a resource for this process until the
// returned function is called.
func lowerLimit(t *testing.T, resource int, limit uint64) (restore func()) {
	t.Helper()

	var before syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(resource, &before))

	lowered := before
	lowered.Cur = limit
	require.NoError(t, syscall.Setrlimit(resource, &lowered))

	return func() { require.NoError(t, syscall.Setrlimit(resource, &before)) }
}

func skipAsRoot(t *testing.T) {
	t.Helper()

	if os.Geteuid() == 0 {
		t.Skip("root may write everywhere")
	}
}

func TestReplaceFile_KeepsMode(t *testing.T) {
	for _, mode := range []os.FileMode{0o600, 0o640, 0o644, 0o666} {
		t.Run(mode.String(), func(t *testing.T) {
			path := writeYAML(t, "old\n")
			require.NoError(t, os.Chmod(path, mode))

			require.NoError(t, replaceFile(path, []byte("new\n"), os.Rename))

			requireOnly(t, filepath.Dir(path), "config.yml", "new\n")

			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, mode, info.Mode())
		})
	}
}

// Only root can give a file away, but everybody can give one to another of
// their own groups.
func TestReplaceFile_KeepsGroup(t *testing.T) {
	groups, err := os.Getgroups()
	require.NoError(t, err)

	other := slices.IndexFunc(groups, func(gid int) bool { return gid != os.Getegid() })
	if other < 0 {
		t.Skip("this user has only one group")
	}

	path := writeYAML(t, "old\n")
	require.NoError(t, os.Chown(path, -1, groups[other]))

	require.NoError(t, replaceFile(path, []byte("new\n"), os.Rename))

	var stat unix.Stat_t
	require.NoError(t, unix.Stat(path, &stat))
	assert.Equal(t, groups[other], int(stat.Gid))
	assert.Equal(t, os.Geteuid(), int(stat.Uid))
}

func TestReplaceFile_SymlinkStays(t *testing.T) {
	linkDir, realDir := t.TempDir(), t.TempDir()
	target := filepath.Join(realDir, "real.yml")
	link := filepath.Join(linkDir, "config.yml")

	relative, err := filepath.Rel(linkDir, target)
	require.NoError(t, err)

	for _, pointsTo := range []string{target, relative} {
		require.NoError(t, os.WriteFile(target, []byte("old\n"), 0o600))
		require.NoError(t, os.Symlink(pointsTo, link))

		// A rename cannot leave its file system, so it has to start in the
		// directory of the real file.
		require.NoError(t, replaceFile(link, []byte("new\n"), func(from, to string) error {
			assert.Equal(t, filepath.Dir(to), filepath.Dir(from))

			return os.Rename(from, to)
		}))

		requireOnly(t, realDir, "real.yml", "new\n")
		requireOnly(t, linkDir, "config.yml", "new\n")

		got, err := os.Readlink(link)
		require.NoError(t, err)
		assert.Equal(t, pointsTo, got)

		require.NoError(t, os.Remove(link))
	}
}

// Whatever keeps the new file from taking its place, the old one stays whole.
func TestReplaceFile_FailureKeepsTheOldFile(t *testing.T) {
	refused := errors.New("refused")

	tests := []struct {
		name    string
		prepare func(t *testing.T, path string)
		rename  func(from, to string) error
		want    error
	}{
		{
			name: "directory cannot be written",
			prepare: func(t *testing.T, path string) {
				skipAsRoot(t)
				require.NoError(t, os.Chmod(filepath.Dir(path), 0o500))
				t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0o700) })
			},
			rename: os.Rename,
			want:   os.ErrPermission,
		},
		{
			name: "file is write-protected",
			prepare: func(t *testing.T, path string) {
				skipAsRoot(t)
				require.NoError(t, os.Chmod(path, 0o400))
			},
			rename: os.Rename,
			want:   os.ErrPermission,
		},
		{
			name: "no room for the new file",
			prepare: func(t *testing.T, _ string) {
				signal.Ignore(syscall.SIGXFSZ)
				t.Cleanup(func() { signal.Reset(syscall.SIGXFSZ) })
				t.Cleanup(lowerLimit(t, syscall.RLIMIT_FSIZE, 1000))
			},
			rename: os.Rename,
			want:   syscall.EFBIG,
		},
		{
			name:    "rename fails",
			prepare: func(*testing.T, string) {},
			rename:  func(string, string) error { return refused },
			want:    refused,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeYAML(t, "old\n")
			tt.prepare(t, path)

			err := replaceFile(path, bytes.Repeat([]byte("new\n"), 1000), tt.rename)

			require.ErrorIs(t, err, tt.want)
			requireOnly(t, filepath.Dir(path), "config.yml", "old\n")
		})
	}
}

func TestReplaceFile_NoFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")

	require.ErrorIs(t, replaceFile(path, []byte("new\n"), os.Rename), os.ErrNotExist)
	require.NoFileExists(t, path)
}

// The kernel refuses to rename over a file that is a mount with EBUSY.
func TestReplaceFile_MountIsWrittenInPlace(t *testing.T) {
	busy := func(from, to string) error {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: unix.EBUSY}
	}

	t.Run("written", func(t *testing.T) {
		path := writeYAML(t, "a longer old file\n")
		before, err := os.Stat(path)
		require.NoError(t, err)

		require.NoError(t, replaceFile(path, []byte("new\n"), busy))

		requireOnly(t, filepath.Dir(path), "config.yml", "new\n")

		after, err := os.Stat(path)
		require.NoError(t, err)
		assert.True(t, os.SameFile(before, after), "the file was replaced")
	})

	t.Run("not written", func(t *testing.T) {
		skipAsRoot(t)

		path := writeYAML(t, "old\n")

		err := replaceFile(path, []byte("new\n"), func(from, to string) error {
			require.NoError(t, os.Chmod(path, 0o400))

			return busy(from, to)
		})

		require.ErrorIs(t, err, os.ErrPermission)
		requireOnly(t, filepath.Dir(path), "config.yml", "old\n")
	})
}

// A save that fails says so and leaves the settings in memory as the file has them.
func TestPersist_FailedWriteChangesNothing(t *testing.T) {
	skipAsRoot(t)

	for _, tt := range persistCases() {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, savedYAML)
			before := settings(c)
			dir := filepath.Dir(c.GetConfigFilePath())

			require.NoError(t, os.Chmod(dir, 0o500))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

			err := tt.save(c)

			require.ErrorContains(t, err, "writing config file: ")
			require.ErrorIs(t, err, os.ErrPermission)
			requireOnly(t, dir, "config.yml", savedYAML)
			assert.Equal(t, before, settings(c))
		})
	}
}

// viper ends the process when it cannot create a watcher, so nothing may try to
// without a file to watch.
func TestNew_NoConfigFileStartsNothing(t *testing.T) {
	t.Cleanup(lowerLimit(t, syscall.RLIMIT_NOFILE, 0))

	c := New(viper.New())

	assert.Empty(t, c.GetConfigFilePath())
	assert.Equal(t, DefaultMeshNetInterface, c.GetMeshNetInterface())
}
