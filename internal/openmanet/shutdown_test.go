package openmanet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeParts stands in for the API server and the comms manager and notes in which order
// they are stopped.
type fakeParts struct {
	stopErr error
	stopCtx context.Context //nolint:containedctx // what Stop was called with
	calls   []string
}

func (f *fakeParts) Stop(ctx context.Context) error {
	f.calls = append(f.calls, "stop the API")
	f.stopCtx = ctx

	return f.stopErr
}

func (f *fakeParts) Enable() error {
	f.calls = append(f.calls, "enable comms")

	return nil
}

func (f *fakeParts) Disable() { f.calls = append(f.calls, "disable comms") }

func (f *fakeParts) IsRunning() bool { return true }

func TestStopAPI_Order(t *testing.T) {
	for name, tt := range map[string]struct {
		roapi bool
		want  []string
	}{
		"with ROAPI":    {true, []string{"disable comms", "stop the API"}},
		"without ROAPI": {false, []string{"stop the API"}},
	} {
		t.Run(name, func(t *testing.T) {
			parts := &fakeParts{stopErr: errors.New("still busy")}

			require.ErrorIs(t, stopAPI(t.Context(), parts, parts, tt.roapi), parts.stopErr)
			assert.Equal(t, tt.want, parts.calls)
			assert.Equal(t, t.Context(), parts.stopCtx)
		})
	}
}

func TestRoapiToken(t *testing.T) {
	t.Run("next to the config file", func(t *testing.T) {
		dir := t.TempDir()
		token := roapiToken(filepath.Join(dir, "config.yml"))

		require.NoError(t, token.Ensure())
		assert.FileExists(t, filepath.Join(dir, "roapi.token"))
	})

	t.Run("without a config file", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		require.Error(t, roapiToken("").Ensure())

		left, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, left, "nothing is created in the working directory")
	})
}
