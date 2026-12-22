package config

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openmanet/openmanetd/internal/util/atomicfile"
	"github.com/rs/zerolog"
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

// childTest tells a process which test it is the child of.
const childTest = "OPENMANET_CONFIG_CHILD_TEST"

// inChild runs the calling test once more in a process of its own, for a test
// that limits what its whole process may do: here that would hit go test too,
// which writes its log from this process. It reports whether this is the child.
// The child gets none of the flags that make it write a log or a coverage file.
func inChild(t *testing.T) bool {
	t.Helper()

	if os.Getenv(childTest) == t.Name() {
		return true
	}

	program, err := os.Executable()
	require.NoError(t, err)

	command := exec.CommandContext(t.Context(), program, "-test.run=^"+t.Name()+"$", "-test.v", "-test.timeout=30s")
	command.Env = append(os.Environ(), childTest+"="+t.Name())

	out, err := command.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "--- PASS: "+t.Name(), "the child ran no test")

	return false
}

// lowerLimit sets the soft limit of a resource for this process until the
// returned function is called. Only a test that runs inChild may use it.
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

// A disk without room for the new file leaves the old one whole, and nothing
// beside it. A limit on the size of files stands in for the full disk.
func TestReplaceFile_NoRoomKeepsTheOldFile(t *testing.T) {
	if !inChild(t) {
		return
	}

	path := writeYAML(t, "old\n")

	signal.Ignore(syscall.SIGXFSZ) // without this the signal ends the process

	restore := lowerLimit(t, syscall.RLIMIT_FSIZE, 1000)
	err := replaceFile(path, bytes.Repeat([]byte("new\n"), 1000), os.Rename)

	restore()

	require.ErrorIs(t, err, syscall.EFBIG)
	requireOnly(t, filepath.Dir(path), "config.yml", "old\n")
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

// Linux cannot sync a pipe, so the error shows that the sync was tried.
func TestReplaceFile_InPlaceIsSynced(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a Mac syncs a pipe without an error")
	}

	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, unix.Mkfifo(path, 0o600))

	pipe, err := os.OpenFile(path, os.O_RDWR, 0) // so that writing does not wait for a reader
	require.NoError(t, err)
	t.Cleanup(func() { _ = pipe.Close() })

	err = replaceFile(path, []byte("new\n"), func(string, string) error { return unix.EBUSY })

	require.ErrorContains(t, err, "write in place: sync: ")
}

// Without the right to read a directory nobody can sync it. The file is
// replaced all the same, so the save has not failed.
func TestReplaceFile_DirectoryCannotBeSynced(t *testing.T) {
	skipAsRoot(t)

	path := writeYAML(t, "old\n")
	dir := filepath.Dir(path)
	require.NoError(t, os.Chmod(dir, 0o300))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	require.ErrorIs(t, atomicfile.SyncDir(dir), os.ErrPermission)

	require.NoError(t, replaceFile(path, []byte("new\n"), os.Rename))

	require.NoError(t, os.Chmod(dir, 0o700))
	requireOnly(t, dir, "config.yml", "new\n")
}

// age makes a file look two minutes old, and of a symlink the link itself.
func age(t *testing.T, path string) {
	t.Helper()

	old := unix.NsecToTimeval(time.Now().Add(-2 * time.Minute).UnixNano())
	require.NoError(t, unix.Lutimes(path, []unix.Timeval{old, old}))
}

func names(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	all := make([]string, 0, len(entries))
	for _, entry := range entries {
		all = append(all, entry.Name())
	}

	return all
}

func TestNew_RemovesLeftovers(t *testing.T) {
	// The name of the directory would be a pattern for filepath.Glob.
	dir := filepath.Join(t.TempDir(), "[x]*")
	require.NoError(t, os.Mkdir(dir, 0o700))

	path := filepath.Join(dir, "config.yml")
	leftovers := []string{"config.yml.tmp-1", "config.yml.tmp-2345678901"}
	want := []string{
		"config.yml",
		"config.yml.tmp",
		"config.yml.tmp1",
		"config.yml.bak",
		"config.yml-tmp-1",
		"configXyml.tmp-1",
		"Config.yml.tmp-0",
		"my-config.yml.tmp-1",
		".config.yml.tmp-1",
		"roapi.token.tmp-1",
	}

	for _, name := range append(leftovers, want...) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(savedYAML), 0o600))
	}

	// These carry the prefix but are no regular files.
	require.NoError(t, os.Mkdir(path+".tmp-directory", 0o700))
	require.NoError(t, os.Symlink("config.yml", path+".tmp-link"))

	want = append(want, "config.yml.tmp-directory", "config.yml.tmp-link")

	for _, name := range append(leftovers, want...) {
		age(t, filepath.Join(dir, name))
	}

	// Another process may be saving at this moment.
	require.NoError(t, os.WriteFile(path+".tmp-new", nil, 0o600))

	want = append(want, "config.yml.tmp-new")

	v := viper.New()
	v.SetConfigFile(path)
	require.NoError(t, v.ReadInConfig())

	c := New(v)

	assert.ElementsMatch(t, want, names(t, dir))
	assert.Equal(t, "mesh-test", c.GetMeshNetInterface())
}

// A save writes beside the real file, so that is where its leftovers are.
func TestNew_RemovesLeftoversBehindASymlink(t *testing.T) {
	target := writeYAML(t, savedYAML)
	link := filepath.Join(t.TempDir(), "link.yml")
	require.NoError(t, os.Symlink(target, link))
	require.NoError(t, os.WriteFile(target+".tmp-1", nil, 0o600))
	age(t, target+".tmp-1")

	v := viper.New()
	v.SetConfigFile(link)

	_ = New(v)

	requireOnly(t, filepath.Dir(target), "config.yml", savedYAML)
}

// Without a config file there is no name to look for. An empty path would mean
// the working directory.
func TestNew_NoConfigFileRemovesNothing(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.WriteFile("..tmp-1", nil, 0o600))
	age(t, "..tmp-1")

	_ = New(viper.New())

	assert.Equal(t, []string{"..tmp-1"}, names(t, dir))
}

// What cannot be removed stays, and only somebody who debugs hears of it.
func TestRemoveLeftovers_FailureIsOnlyLogged(t *testing.T) {
	skipAsRoot(t)

	tests := []struct {
		name string
		mode os.FileMode // of the directory
	}{
		{"file cannot be removed", 0o500},
		{"directory cannot be read", 0o300},
		{"file cannot be found", 0o600},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeYAML(t, savedYAML)
			dir := filepath.Dir(path)
			require.NoError(t, os.WriteFile(path+".tmp-1", nil, 0o600))
			age(t, path+".tmp-1")
			require.NoError(t, os.Chmod(dir, tt.mode))
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

			var log bytes.Buffer

			removeLeftovers(path, os.Remove, zerolog.New(&log))

			assert.Equal(t, 1, bytes.Count(log.Bytes(), []byte("\n")), log.String())
			assert.Contains(t, log.String(), `"level":"debug"`)
			assert.Contains(t, log.String(), "permission denied")

			require.NoError(t, os.Chmod(dir, 0o700))
			assert.Equal(t, []string{"config.yml", "config.yml.tmp-1"}, names(t, dir))
		})
	}
}

// A save takes far less than a minute, so only a file older than that is left
// over. The clock of the bubble stands still, which makes the limit exact.
func TestRemoveLeftovers_AgeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := writeYAML(t, savedYAML)

		for name, old := range map[string]time.Duration{
			".tmp-below": time.Minute - time.Microsecond,
			".tmp-at":    time.Minute,
			".tmp-above": time.Minute + time.Microsecond,
		} {
			require.NoError(t, os.WriteFile(path+name, nil, 0o600))

			mtime := unix.NsecToTimeval(time.Now().Add(-old).UnixNano())
			require.NoError(t, unix.Lutimes(path+name, []unix.Timeval{mtime, mtime}))
		}

		removeLeftovers(path, os.Remove, zerolog.Nop())

		assert.Equal(t, []string{"config.yml", "config.yml.tmp-at", "config.yml.tmp-below"},
			names(t, filepath.Dir(path)))
	})
}

func TestRemoveLeftovers_GoesOnAfterAFailure(t *testing.T) {
	path := writeYAML(t, savedYAML)

	for _, name := range []string{".tmp-1", ".tmp-2", ".tmp-3"} {
		require.NoError(t, os.WriteFile(path+name, nil, 0o600))
		age(t, path+name)
	}

	var (
		log   bytes.Buffer
		tried []string
	)

	removeLeftovers(path, func(name string) error {
		tried = append(tried, filepath.Base(name))
		if len(tried) == 1 {
			return errors.New("refused")
		}

		return os.Remove(name)
	}, zerolog.New(&log))

	assert.Equal(t, []string{"config.yml.tmp-1", "config.yml.tmp-2", "config.yml.tmp-3"}, tried)
	assert.Equal(t, []string{"config.yml", "config.yml.tmp-1"}, names(t, filepath.Dir(path)))
	assert.Equal(t, 1, bytes.Count(log.Bytes(), []byte("\n")), log.String())
	assert.Contains(t, log.String(), "refused")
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

			// Nor may the change wait in viper for the next reload.
			require.NoError(t, os.Chmod(dir, 0o700))
			require.NoError(t, c.reloadFile(c.GetConfigFilePath()))
			assert.Equal(t, before, settings(c))
		})
	}
}

// viper ends the process when it cannot create a watcher, so nothing may try to
// without a file to watch.
func TestNew_NoConfigFileStartsNothing(t *testing.T) {
	if !inChild(t) {
		return
	}

	restore := lowerLimit(t, syscall.RLIMIT_NOFILE, 0)
	c := New(viper.New())

	restore()

	assert.Empty(t, c.GetConfigFilePath())
	assert.Equal(t, DefaultMeshNetInterface, c.GetMeshNetInterface())
}

func TestWriteBeside_NoFile(t *testing.T) {
	dir := t.TempDir()

	_, err := writeBeside(filepath.Join(dir, "config.yml"), []byte("new\n"))

	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "inspect: ")
	assert.Empty(t, names(t, dir))
}

func TestTakeOver_ModeCannotBeSet(t *testing.T) {
	path := writeYAML(t, "old\n")
	info, err := os.Stat(path)
	require.NoError(t, err)

	file, err := os.Open(path)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	err = takeOver(file, info)

	require.ErrorIs(t, err, os.ErrClosed)
	require.ErrorContains(t, err, "set mode: ")
}
