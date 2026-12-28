package auth

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/openmanet/openmanetd/internal/util/atomicfile"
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

// NewBearerCheck returns a check of a request's header. While required says so, it accepts
// only "Authorization: Bearer <token()>". Session cookies and login sessions are not
// accepted then, and an empty server token refuses every request. Otherwise it accepts any
// header. It asks both functions each time.
func NewBearerCheck(token func() string, required func() bool) func(http.Header) bool {
	return func(header http.Header) bool {
		if !required() {
			return true
		}

		want := token()

		return want != "" && subtle.ConstantTimeCompare([]byte(bearerToken(header)), []byte(want)) == 1
	}
}

// NewBearerMiddleware returns HTTP middleware that refuses every request whose header is not
// allowed, as NewBearerCheck says.
func NewBearerMiddleware(allowed func(http.Header) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !allowed(r.Header) {
				// An HTTP/1.1 server first reads the rest of the request, unless it closes the
				// connection. A stream has no end, so its caller would wait for the read timeout.
				if r.ProtoMajor == 1 {
					w.Header().Set("Connection", "close")
				}

				writeUnauthorized(w)

				return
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
		token, createErr := createToken(path)
		if !errors.Is(createErr, fs.ErrExist) {
			return token, createErr
		}

		// Somebody else made the file in this instant, so theirs is the token.
		return loadOrCreateToken(path)
	case err != nil:
		return "", fmt.Errorf("inspect: %w", err)
	case !info.Mode().IsRegular():
		return "", fmt.Errorf("%s is not a regular file", path)
	}

	token, err := readToken(path)
	if err != nil {
		return "", err
	}

	if err := restrictPermissions(path, info.Mode().Perm()); err != nil {
		return "", err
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

// createToken writes a new token to path. A power cut cannot leave half a token,
// and a file that is already there stays; the error is then fs.ErrExist. Any
// other error says how to make the file by hand, which also serves on a file
// system that atomicfile cannot create a file on.
func createToken(path string) (string, error) {
	token := generateToken()

	if err := atomicfile.Create(path, []byte(token+"\n"), tokenFileMode); err != nil {
		return "", fmt.Errorf("create %s: %w; or make the file by hand, with a token of at least %d printable "+
			"ASCII characters without spaces, and restart openmanetd", path, err, minTokenLen)
	}

	return token, nil
}

// restrictPermissions takes the rights of others away from a token file that
// has mode.
func restrictPermissions(path string, mode os.FileMode) error {
	if mode == tokenFileMode {
		return nil
	}

	if err := os.Chmod(path, tokenFileMode); err != nil {
		return fmt.Errorf("restrict permissions: %w", err)
	}

	return nil
}
