package atomicfile

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// requireFiles checks that dir holds exactly the named files with their
// contents, so no temporary file either.
func requireFiles(t *testing.T, dir string, want map[string]string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	got := make(map[string]string, len(entries))

	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		require.NoError(t, err)

		got[entry.Name()] = string(data)
	}

	require.Equal(t, want, got)
}

// noLinks fails as a file system without hard links does.
func noLinks(from, to string) error {
	return &os.LinkError{Op: "link", Old: from, New: to, Err: errors.ErrUnsupported}
}

// onlyLinux skips what needs a rename that does not replace.
func onlyLinux(t *testing.T) {
	t.Helper()

	if runtime.GOOS != "linux" {
		t.Skip("only Linux can rename without replacing")
	}
}

func TestCreate(t *testing.T) {
	links := map[string]func(from, to string) error{"hard links": os.Link, "no hard links": noLinks}

	for name, link := range links {
		t.Run(name, func(t *testing.T) {
			if name != "hard links" {
				onlyLinux(t)
			}

			dir := t.TempDir()
			path := filepath.Join(dir, "token")

			var synced []string

			// The new name and the end of the temporary one are both there
			// when the directory is synced.
			syncDir := func(d string) error {
				synced = append(synced, d)

				requireFiles(t, dir, map[string]string{"token": "new"})

				return errors.New("an error of the sync is no failure to create")
			}

			require.NoError(t, create(path, []byte("new"), 0o640, link, syncDir))

			assert.Equal(t, []string{dir}, synced)

			info, err := os.Stat(path)
			require.NoError(t, err)
			assert.Equal(t, os.FileMode(0o640), info.Mode())
		})

		t.Run(name+", file there", func(t *testing.T) {
			if name != "hard links" {
				onlyLinux(t)
			}

			dir := t.TempDir()
			path := filepath.Join(dir, "token")

			// It appears once the new contents are written.
			late := func(from, to string) error {
				require.NoError(t, os.WriteFile(to, []byte("theirs"), 0o600))

				return link(from, to)
			}
			noSync := func(string) error {
				t.Error("nothing was created")

				return nil
			}

			require.ErrorIs(t, create(path, []byte("new"), 0o600, late, noSync), fs.ErrExist)

			requireFiles(t, dir, map[string]string{"token": "theirs"})
		})
	}
}

// Create itself links, so a file that is there stays.
func TestCreate_Exported(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token")

	require.NoError(t, Create(path, []byte("first"), 0o600))
	require.ErrorIs(t, Create(path, []byte("second"), 0o600), fs.ErrExist)

	requireFiles(t, dir, map[string]string{"token": "first"})
}

func TestCreate_Fails(t *testing.T) {
	t.Run("nothing to write beside", func(t *testing.T) {
		err := Create(filepath.Join(t.TempDir(), "absent", "token"), nil, 0o600)

		require.ErrorIs(t, err, fs.ErrNotExist)
		require.ErrorContains(t, err, "create temporary file: ")
	})
}

// A file that appears after the link has failed, in the last moment before the
// move, stays.
func TestCreate_FileAppearsBeforeTheRename(t *testing.T) {
	onlyLinux(t)

	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	late := func(from, to string) error {
		require.NoError(t, os.WriteFile(to, []byte("theirs"), 0o600))

		return noLinks(from, to)
	}

	require.ErrorIs(t, create(path, []byte("new"), 0o600, late, SyncDir), fs.ErrExist)

	requireFiles(t, dir, map[string]string{"token": "theirs"})
}

// Where neither way works there is an error, no file, and nothing left beside
// it. Both ways fail here because a directory on the way is not there, while the
// temporary file is made in the cleaned path.
func TestCreate_NeitherWay(t *testing.T) {
	dir := t.TempDir()
	noSync := func(string) error {
		t.Error("nothing was created")

		return nil
	}

	err := create(dir+"/absent/../token", []byte("new"), 0o600, noLinks, noSync)

	require.ErrorIs(t, err, errors.ErrUnsupported, "why the link failed")
	require.ErrorContains(t, err, "rename without replacing: renameat2 ")
	requireFiles(t, dir, map[string]string{})
}

func TestSetMode_Fails(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "f"))
	require.NoError(t, err)
	require.NoError(t, file.Close())

	require.ErrorIs(t, setMode(file, 0o600), os.ErrClosed)
}

func TestWriteBeside(t *testing.T) {
	t.Run("prepared before the data is in", func(t *testing.T) {
		dir := t.TempDir()

		name, err := WriteBeside(filepath.Join(dir, "conf"), []byte("data"), func(f *os.File) error {
			info, err := f.Stat()
			require.NoError(t, err)
			assert.Zero(t, info.Size())

			return nil
		})

		require.NoError(t, err)
		assert.Equal(t, dir, filepath.Dir(name))
		assert.Contains(t, filepath.Base(name), "conf"+Infix)
		requireFiles(t, dir, map[string]string{filepath.Base(name): "data"})
	})

	refused := errors.New("refused")
	failures := map[string]struct {
		prepare func(*os.File) error
		want    error
	}{
		"prepare fails": {func(*os.File) error { return refused }, refused},
		"write fails":   {(*os.File).Close, os.ErrClosed},
	}

	for name, tt := range failures {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()

			got, err := WriteBeside(filepath.Join(dir, "conf"), []byte("data"), tt.prepare)

			require.ErrorIs(t, err, tt.want)
			assert.Empty(t, got)
			requireFiles(t, dir, map[string]string{})
		})
	}
}

// fakeFile records what is done to it and fails where told.
type fakeFile struct {
	writeErr, syncErr, closeErr error
	calls                       []string
}

func (f *fakeFile) Write(p []byte) (int, error) {
	f.calls = append(f.calls, "write "+string(p))

	return len(p), f.writeErr
}

func (f *fakeFile) Sync() error {
	f.calls = append(f.calls, "sync")

	return f.syncErr
}

func (f *fakeFile) Close() error {
	f.calls = append(f.calls, "close")

	return f.closeErr
}

func TestWriteAndClose(t *testing.T) {
	broken := errors.New("broken")
	later := errors.New("close too")

	tests := []struct {
		name    string
		file    fakeFile
		calls   []string
		wantErr string
		want    error
	}{
		{name: "all well", calls: []string{"write data", "sync", "close"}},
		{
			name: "write fails", file: fakeFile{writeErr: broken, closeErr: later},
			calls: []string{"write data", "close"}, wantErr: "write: ", want: broken,
		},
		{
			name: "sync fails", file: fakeFile{syncErr: broken, closeErr: later},
			calls: []string{"write data", "sync", "close"}, wantErr: "sync: ", want: broken,
		},
		{
			name: "close fails", file: fakeFile{closeErr: broken},
			calls: []string{"write data", "sync", "close"}, wantErr: "close: ", want: broken,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := WriteAndClose(&tt.file, []byte("data"))

			assert.Equal(t, tt.calls, tt.file.calls)

			if tt.want == nil {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, tt.want)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// An *os.File is closed after it, so no save leaves a file open.
func TestWriteAndClose_ClosesTheFile(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "f"))
	require.NoError(t, err)

	require.NoError(t, WriteAndClose(file, []byte("data")))
	require.ErrorIs(t, file.Close(), os.ErrClosed)
}

func TestSyncDir(t *testing.T) {
	require.NoError(t, SyncDir(t.TempDir()))
	require.ErrorContains(t, SyncDir(filepath.Join(t.TempDir(), "absent")), "open directory: ")
}

func TestSyncDir_SyncFails(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux is known to refuse the sync of /dev/null")
	}

	require.ErrorContains(t, SyncDir(os.DevNull), "sync directory: ")
}

// The link's answer counts, also when the other file is gone again: a rename
// after it could replace a third one.
func TestCreate_NameTakenForAMoment(t *testing.T) {
	dir := t.TempDir()
	taken := func(from, to string) error {
		return &os.LinkError{Op: "link", Old: from, New: to, Err: fs.ErrExist}
	}

	require.ErrorIs(t, create(filepath.Join(dir, "token"), []byte("new"), 0o600, taken, SyncDir), fs.ErrExist)

	requireFiles(t, dir, map[string]string{})
}
