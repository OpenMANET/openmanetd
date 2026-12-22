package auth

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLoadOrCreateToken_CannotInspect(t *testing.T) {
	file := filepath.Join(t.TempDir(), "plain")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	_, err := loadOrCreateToken(filepath.Join(file, "roapi.token"))

	require.ErrorIs(t, err, syscall.ENOTDIR)
	require.ErrorContains(t, err, "inspect: ")
}

// A directory opens, but cannot be read. Ensure refuses it before, so this is
// what a failing read of the file gives.
func TestReadToken_CannotRead(t *testing.T) {
	_, err := readToken(t.TempDir())

	require.ErrorIs(t, err, syscall.EISDIR)
	require.ErrorContains(t, err, "read: ")
}

func TestRestrictPermissions(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "roapi.token")

	require.NoError(t, restrictPermissions(missing, tokenFileMode), "nothing to change")

	err := restrictPermissions(missing, 0o644)

	require.ErrorIs(t, err, fs.ErrNotExist)
	require.ErrorContains(t, err, "restrict permissions: ")
}

// The error of the chmod reaches the caller. It takes a file that can be read,
// holds a token, and belongs to somebody else. A test can make no such file
// without being root, and the kernel has one.
func TestLoadOrCreateToken_CannotRestrict(t *testing.T) {
	const path = "/proc/sys/kernel/random/uuid"

	if _, err := os.Stat(path); err != nil || os.Geteuid() == 0 {
		t.Skip("needs Linux and a user other than root")
	}

	token, err := loadOrCreateToken(path)

	// EPERM, or EROFS where /proc/sys is mounted read-only, as in a container.
	require.ErrorContains(t, err, "restrict permissions: ")
	require.Empty(t, token)
}
