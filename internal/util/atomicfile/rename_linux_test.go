package atomicfile

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// The kernel moves a file to a free name, and refuses a taken one.
func TestRenameNoReplace(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
	require.NoError(t, os.WriteFile(from, []byte("first"), 0o600))

	require.NoError(t, renameNoReplace(from, to))
	requireFiles(t, dir, map[string]string{"to": "first"})

	require.NoError(t, os.WriteFile(from, []byte("second"), 0o600))
	require.ErrorIs(t, renameNoReplace(from, to), fs.ErrExist)
	requireFiles(t, dir, map[string]string{"from": "second", "to": "first"})
}
