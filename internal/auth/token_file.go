package auth

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	// tokenFileMode lets only the owner, root on a node, read the token.
	tokenFileMode os.FileMode = 0o600
	// minTokenLen is the shortest token accepted from the file.
	minTokenLen = 32
	// maxTokenFileSize bounds the read of a damaged or wrong file.
	maxTokenFileSize = 4096
)

// TokenFile holds one long-lived token kept in a root-only file. It is safe for
// concurrent use.
type TokenFile struct {
	Path  string // empty when the daemon has no configuration file to keep the token next to
	token string // protected by mu

	mu       sync.RWMutex // protects token
	ensureMu sync.Mutex   // serializes Ensure, which does file I/O
}

// Ensure loads the token from Path, or creates it when the file does not exist.
// Any other problem is an error that leaves the file as it is, so a damaged
// token is never replaced without the operator noticing. After an error Token
// returns "". Calling Ensure again reads the file again.
func (f *TokenFile) Ensure() error {
	f.ensureMu.Lock()
	defer f.ensureMu.Unlock()

	token, err := loadOrCreateToken(f.Path)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.token = token

	if err != nil {
		return fmt.Errorf("token file: %w", err)
	}

	return nil
}

// Token returns the token, or "" when Ensure has not succeeded.
func (f *TokenFile) Token() string {
	f.mu.RLock()
	defer f.mu.RUnlock()

	return f.token
}

// NewBearerMiddleware returns HTTP middleware that accepts only
// "Authorization: Bearer <token()>". Session cookies and login sessions are not
// accepted, and an empty server token refuses every request. When enabled is
// false the middleware is a no-op.
func NewBearerMiddleware(token func() string, enabled bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if enabled {
				want := token()
				if want == "" || subtle.ConstantTimeCompare([]byte(bearerToken(r)), []byte(want)) != 1 {
					// An HTTP/1.1 server first reads the rest of the request, unless it closes the
					// connection. A stream has no end, so its caller would wait for the read timeout.
					if r.ProtoMajor == 1 {
						w.Header().Set("Connection", "close")
					}

					writeUnauthorized(w)

					return
				}
			}

			next.ServeHTTP(w, r)
		})
	}
}

// loadOrCreateToken returns the token in the file at path, creating the file
// first when there is none. Errors never include the file's contents.
func loadOrCreateToken(path string) (string, error) {
	if path == "" {
		return "", errors.New("there is no configuration file to keep the token next to")
	}

	// Lstat, so that a symlink or a FIFO is refused rather than followed or
	// opened.
	info, err := os.Lstat(path)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return createToken(path)
	case err != nil:
		return "", fmt.Errorf("inspect: %w", err)
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("%s is not a regular file", path)
	}

	token, err := readToken(path)
	if err != nil {
		return "", err
	}

	if info.Mode().Perm() != tokenFileMode {
		if err := os.Chmod(path, tokenFileMode); err != nil {
			return "", fmt.Errorf("restrict permissions: %w", err)
		}
	}

	return token, nil
}

// readToken reads and checks the token in the file at path.
func readToken(path string) (string, error) {
	file, err := os.Open(path) //nolint:gosec // the path comes from the daemon's own config location
	if err != nil {
		return "", fmt.Errorf("open: %w", err)
	}

	// The file was only read, so a close error loses nothing.
	defer func() { _ = file.Close() }()

	data, err := io.ReadAll(io.LimitReader(file, maxTokenFileSize+1))
	if err != nil {
		return "", fmt.Errorf("read: %w", err)
	}

	token := strings.TrimSpace(string(data))
	if len(data) > maxTokenFileSize || len(token) < minTokenLen || strings.ContainsFunc(token, notTokenRune) {
		return "", fmt.Errorf("%s does not hold a token of at least %d printable ASCII characters without spaces "+
			"in a file of at most %d bytes; delete it to create a new one", path, minTokenLen, maxTokenFileSize)
	}

	return token, nil
}

// notTokenRune reports whether r is not printable ASCII, or is a space. Such a
// rune marks a damaged file, and most could not be sent in a header.
func notTokenRune(r rune) bool {
	return r < '!' || r > '~'
}

// createToken writes a new token to path. It writes a temporary file in the same
// directory and renames it, so a power cut cannot leave half a token.
func createToken(path string) (token string, err error) {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("create temporary file for %s: %w", path, err)
	}

	defer func() {
		if err != nil {
			// Best effort: the file may already be closed, and the first
			// error is the one worth reporting.
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()

	token = generateToken()

	// CreateTemp's mode is narrowed by the umask, so set it outright.
	if err = tmp.Chmod(tokenFileMode); err != nil {
		return "", fmt.Errorf("restrict permissions: %w", err)
	}

	if _, err = tmp.WriteString(token + "\n"); err != nil {
		return "", fmt.Errorf("write: %w", err)
	}

	if err = tmp.Sync(); err != nil {
		return "", fmt.Errorf("sync: %w", err)
	}

	if err = tmp.Close(); err != nil {
		return "", fmt.Errorf("close: %w", err)
	}

	if err = os.Rename(tmp.Name(), path); err != nil {
		return "", fmt.Errorf("rename: %w", err)
	}

	return token, nil
}
