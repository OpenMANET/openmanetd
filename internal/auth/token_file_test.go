package auth_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/openmanet/openmanetd/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Failure messages here must not print a token, so tokens are compared with
// assert.True rather than assert.Equal, Len or Empty.

// writeTokenFile writes contents to a new token file with the given mode.
func writeTokenFile(t *testing.T, contents string, mode os.FileMode) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "roapi.token")
	require.NoError(t, os.WriteFile(path, []byte(contents), mode))
	require.NoError(t, os.Chmod(path, mode)) // the umask may have narrowed it

	return path
}

// assertMode checks the permission bits of the file at path.
func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()

	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, want, info.Mode().Perm())
}

// ensuredToken returns a TokenFile that has already loaded a new token.
func ensuredToken(t *testing.T) *auth.TokenFile {
	t.Helper()

	f := &auth.TokenFile{Path: filepath.Join(t.TempDir(), "roapi.token")}
	require.NoError(t, f.Ensure())

	return f
}

func TestTokenFile_CreatesThenReuses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "roapi.token")
	first := &auth.TokenFile{Path: path}
	assert.True(t, first.Token() == "", "token before Ensure")
	require.NoError(t, first.Ensure())
	assert.True(t, len(first.Token()) == 64, "token is not 64 characters")
	assertMode(t, path, 0o600)

	second := &auth.TokenFile{Path: path}
	require.NoError(t, second.Ensure())
	assert.True(t, first.Token() == second.Token(), "token was not reused")

	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "temporary file left behind")
}

func TestTokenFile_TrimsContents(t *testing.T) {
	want := strings.Repeat("k", 32)
	f := &auth.TokenFile{Path: writeTokenFile(t, " "+want+"\n", 0o600)}

	require.NoError(t, f.Ensure())
	assert.True(t, f.Token() == want, "token was not trimmed")
}

func TestTokenFile_AcceptsAllPrintableASCII(t *testing.T) {
	var b strings.Builder
	for c := byte('!'); c <= '~'; c++ {
		b.WriteByte(c)
	}

	want := b.String()
	f := &auth.TokenFile{Path: writeTokenFile(t, want+"\r\n", 0o600)}

	require.NoError(t, f.Ensure())
	assert.True(t, f.Token() == want, "token was not loaded as written")
}

func TestTokenFile_TightensPermissions(t *testing.T) {
	path := writeTokenFile(t, strings.Repeat("k", 64), 0o644)

	require.NoError(t, (&auth.TokenFile{Path: path}).Ensure())
	assertMode(t, path, 0o600)
}

func TestTokenFile_BadContentIsAnError(t *testing.T) {
	tests := []struct {
		name     string
		contents string
	}{
		{name: "short", contents: "abc"},
		{name: "empty", contents: ""},
		{name: "one below the minimum after trimming", contents: "  " + strings.Repeat("q", 31) + "\n"},
		{name: "far too large", contents: strings.Repeat("q", 1<<16)},
		{name: "NUL bytes", contents: strings.Repeat("\x00", 64)},
		{name: "two lines", contents: strings.Repeat("q", 32) + "\n" + strings.Repeat("r", 32) + "\n"},
		{name: "space inside", contents: strings.Repeat("q", 32) + " " + strings.Repeat("r", 32)},
		{name: "byte order mark", contents: "\ufeff" + strings.Repeat("q", 64) + "\n"},
		{name: "0xFF bytes", contents: strings.Repeat("\xff", 64)},
		{name: "delete character", contents: strings.Repeat("q", 32) + "\x7f"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTokenFile(t, tc.contents, 0o644)
			f := &auth.TokenFile{Path: path}

			err := f.Ensure()
			require.Error(t, err)
			assert.Contains(t, err.Error(), path)

			if trimmed := strings.TrimSpace(tc.contents); trimmed != "" {
				assert.False(t, strings.Contains(err.Error(), trimmed), "error holds the contents")
			}

			got, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			assert.True(t, string(got) == tc.contents, "file was changed")
			assertMode(t, path, 0o644)
			assert.True(t, f.Token() == "", "token after a failed Ensure")
		})
	}
}

func TestTokenFile_WrongFileTypeIsAnError(t *testing.T) {
	tests := []struct {
		setup func(t *testing.T, path string)
		name  string
	}{
		{name: "directory", setup: func(t *testing.T, path string) {
			t.Helper()
			require.NoError(t, os.Mkdir(path, 0o700))
		}},
		{name: "symlink to a valid token", setup: func(t *testing.T, path string) {
			t.Helper()
			require.NoError(t, os.Symlink(writeTokenFile(t, strings.Repeat("k", 64), 0o600), path))
		}},
		{name: "dangling symlink", setup: func(t *testing.T, path string) {
			t.Helper()
			require.NoError(t, os.Symlink(path+".missing", path))
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "roapi.token")
			tc.setup(t, path)

			before, err := os.Lstat(path)
			require.NoError(t, err)

			f := &auth.TokenFile{Path: path}
			err = f.Ensure()
			require.Error(t, err)
			assert.Contains(t, err.Error(), path)
			assert.True(t, f.Token() == "", "token after a failed Ensure")

			after, err := os.Lstat(path)
			require.NoError(t, err)
			assert.Equal(t, before.Mode(), after.Mode())
		})
	}
}

func TestTokenFile_UnreadableIsAnError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any file")
	}

	path := writeTokenFile(t, strings.Repeat("k", 64), 0o000)
	f := &auth.TokenFile{Path: path}

	err := f.Ensure()
	require.Error(t, err)
	assert.Contains(t, err.Error(), path)
	assert.True(t, f.Token() == "", "token after a failed Ensure")
	assertMode(t, path, 0o000)
}

func TestTokenFile_MissingDirectoryIsAnError(t *testing.T) {
	f := &auth.TokenFile{Path: filepath.Join(t.TempDir(), "absent", "roapi.token")}

	err := f.Ensure()
	require.Error(t, err)
	assert.Contains(t, err.Error(), f.Path)
	assert.True(t, f.Token() == "", "token after a failed Ensure")
}

// A daemon without a configuration file has no place for the token. The directory that it
// happens to run in is not one.
func TestTokenFile_NoPathIsAnError(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	f := &auth.TokenFile{}

	require.ErrorContains(t, f.Ensure(), "no configuration file")
	assert.True(t, f.Token() == "", "there is a token")

	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, left)
}

func TestTokenFile_FailedCreationLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	// The directory "absent" does not exist, so the file is reported missing and
	// the rename onto this path fails. The temporary file is still created,
	// because its directory is taken from the cleaned path, which is dir.
	// filepath.Join would clean "absent/.." away.
	f := &auth.TokenFile{Path: dir + "/absent/../roapi.token"}

	err := f.Ensure()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rename without replacing: ")
	assert.Contains(t, err.Error(), "make the file by hand, with a token of at least 32 ")
	assert.Contains(t, err.Error(), f.Path)
	assert.True(t, f.Token() == "", "token after a failed Ensure")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "temporary file left behind")
}

func TestTokenFile_EnsureAgain(t *testing.T) {
	t.Run("deleted file gets a new token", func(t *testing.T) {
		f := ensuredToken(t)
		old := f.Token()

		require.NoError(t, os.Remove(f.Path))
		require.NoError(t, f.Ensure())
		assert.True(t, len(f.Token()) == 64, "token is not 64 characters")
		assert.True(t, f.Token() != old, "token was not replaced")
	})

	t.Run("changed contents count", func(t *testing.T) {
		f := ensuredToken(t)
		want := strings.Repeat("n", 40)

		require.NoError(t, os.WriteFile(f.Path, []byte(want), 0o600))
		require.NoError(t, f.Ensure())
		assert.True(t, f.Token() == want, "new contents were not loaded")
	})

	t.Run("damaged file clears the token", func(t *testing.T) {
		f := ensuredToken(t)

		require.NoError(t, os.WriteFile(f.Path, []byte("abc"), 0o600))
		require.Error(t, f.Ensure())
		assert.True(t, f.Token() == "", "token after a failed Ensure")
	})
}

func TestTokenFile_ConcurrentUse(t *testing.T) {
	f := &auth.TokenFile{Path: filepath.Join(t.TempDir(), "roapi.token")}
	tokens := make([]string, 8)

	var wg sync.WaitGroup

	for i := range tokens {
		wg.Go(func() {
			assert.NoError(t, f.Ensure())
			tokens[i] = f.Token()
		})
	}

	wg.Wait()

	for _, got := range tokens {
		assert.True(t, got != "" && got == f.Token(), "callers saw different tokens")
	}
}

func TestBearerMiddleware(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"

	tests := []struct {
		name        string
		serverToken string
		header      string
		cookie      string
		notRequired bool
		want        int
	}{
		{name: "right token", serverToken: token, header: "Bearer " + token, want: http.StatusOK},
		{name: "lower case scheme", serverToken: token, header: "bearer " + token, want: http.StatusOK},
		{name: "wrong token", serverToken: token, header: "Bearer nope", want: http.StatusUnauthorized},
		{name: "wrong token of the same length", serverToken: token, header: "Bearer " + token[:len(token)-1] + "0", want: http.StatusUnauthorized},
		{name: "token without scheme", serverToken: token, header: token, want: http.StatusUnauthorized},
		{name: "no header", serverToken: token, want: http.StatusUnauthorized},
		{name: "token only in the session cookie", serverToken: token, cookie: token, want: http.StatusUnauthorized},
		{name: "no server token, no header", want: http.StatusUnauthorized},
		{name: "no server token, empty bearer", header: "Bearer ", want: http.StatusUnauthorized},
		{name: "no server token, any header", header: "Bearer " + token, want: http.StatusUnauthorized},
		{name: "not required, no header", serverToken: token, notRequired: true, want: http.StatusOK},
		{name: "not required, wrong token", serverToken: token, header: "Bearer nope", notRequired: true, want: http.StatusOK},
		{name: "not required, no server token", notRequired: true, want: http.StatusOK},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mw := auth.NewBearerMiddleware(auth.NewBearerCheck(
				func() string { return tc.serverToken }, func() bool { return !tc.notRequired }))
			called := false
			handler := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				called = true

				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequest(http.MethodPost, "/some.Service/Stream", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}

			if tc.cookie != "" {
				req.Header.Set("Cookie", auth.SessionCookieName+"="+tc.cookie)
			}

			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			assert.Equal(t, tc.want, rr.Code)
			assert.Equal(t, tc.want == http.StatusOK, called, "whether the handler ran")
		})
	}
}

// The setting may change at any time, and the next request goes by the new one.
func TestBearerCheck_AsksEachTime(t *testing.T) {
	var (
		token    string
		required bool
	)

	allowed := auth.NewBearerCheck(func() string { return token }, func() bool { return required })
	right := http.Header{"Authorization": {"Bearer secret"}}

	assert.True(t, allowed(nil), "nothing is required")

	required = true

	assert.False(t, allowed(nil), "required now")
	assert.False(t, allowed(right), "the server has no token yet")

	token = "secret"

	assert.True(t, allowed(right), "the server has its token")
	assert.False(t, allowed(nil), "still required")

	required = false

	assert.True(t, allowed(nil), "nothing is required again")
}

// An HTTP/1.1 server reads the rest of a request before it answers, unless the answer
// closes the connection. A stream has no rest to wait for. With HTTP/2 the header would
// close the connection for the other calls on it too.
func TestBearerMiddleware_RefusalClosesHTTP1(t *testing.T) {
	handler := auth.NewBearerMiddleware(func(http.Header) bool { return false })(http.NotFoundHandler())

	for major, want := range map[int]string{1: "close", 2: ""} {
		req := httptest.NewRequest(http.MethodPost, "/some.Service/Stream", nil)
		req.ProtoMajor = major

		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)

		assert.Equal(t, http.StatusUnauthorized, rr.Code)
		assert.Equal(t, want, rr.Header().Get("Connection"), "HTTP/%d", major)
	}
}

// Two holders of one path, as two processes would be. Whoever makes the file
// first, nobody may replace it: everybody ends up with the token in the file.
func TestTokenFile_CreationNeverReplaces(t *testing.T) {
	const rounds, holders = 100, 8

	for range rounds {
		path := filepath.Join(t.TempDir(), "roapi.token")
		tokens := make([]string, holders)
		start := make(chan struct{})

		var wg sync.WaitGroup

		for i := range tokens {
			wg.Go(func() {
				<-start

				f := &auth.TokenFile{Path: path}
				assert.NoError(t, f.Ensure())
				tokens[i] = f.Token()
			})
		}

		close(start)
		wg.Wait()

		data, err := os.ReadFile(path)
		require.NoError(t, err)

		for _, got := range tokens {
			require.True(t, got == strings.TrimSpace(string(data)), "a token that is not in the file")
		}

		entries, err := os.ReadDir(filepath.Dir(path))
		require.NoError(t, err)
		require.Len(t, entries, 1, "temporary file left behind")
	}
}

func TestTokenFile_ExactlyTheSizeLimit(t *testing.T) {
	for _, tt := range []struct {
		name     string
		contents string
		ok       bool
	}{
		{"4096 bytes", strings.Repeat("q", 4095) + "\n", true},
		{"4097 bytes", strings.Repeat("q", 4096) + "\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &auth.TokenFile{Path: writeTokenFile(t, tt.contents, 0o600)}

			err := f.Ensure()
			assert.Equal(t, tt.ok, err == nil)
			assert.Equal(t, tt.ok, f.Token() != "")
		})
	}
}
