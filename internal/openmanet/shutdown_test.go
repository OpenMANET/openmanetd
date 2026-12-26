package openmanet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeParts stands in for the API server and the comms manager and notes in which order
// they are stopped.
type fakeParts struct {
	stopErr     error
	disableTime time.Duration
	stopTime    time.Duration // how long Stop was allowed to take
	calls       []string
	prepare     func() error
}

func (f *fakeParts) Stop(ctx context.Context) error {
	f.calls = append(f.calls, "stop the API")

	if deadline, ok := ctx.Deadline(); ok {
		f.stopTime = time.Until(deadline)
	}

	return f.stopErr
}

func (f *fakeParts) Enable() error {
	f.calls = append(f.calls, "enable comms")

	return nil
}

func (f *fakeParts) Disable() {
	f.calls = append(f.calls, "disable comms")

	time.Sleep(f.disableTime)
}

func (f *fakeParts) IsRunning() bool { return true }

func (f *fakeParts) State() comms.State { return comms.StateOn }

func (f *fakeParts) SetRoapiPrepare(prepare func() error) { f.prepare = prepare }

func TestStopAPI(t *testing.T) {
	for name, tt := range map[string]struct {
		service *comms.Service
		want    []string
	}{
		"with ROAPI":    {&comms.Service{Rt: &comms.CommsRuntime{Roapi: &roapi.Engine{}}}, []string{"disable comms", "stop the API"}},
		"without ROAPI": {&comms.Service{Rt: &comms.CommsRuntime{}}, []string{"stop the API"}},
		"comms off":     {nil, []string{"stop the API"}},
	} {
		t.Run(name, func(t *testing.T) {
			comms.SetDefault(tt.service)
			t.Cleanup(func() { comms.SetDefault(nil) })

			synctest.Test(t, func(t *testing.T) {
				parts := &fakeParts{stopErr: errors.New("still busy"), disableTime: 9 * time.Second}

				require.ErrorIs(t, stopAPI(parts, parts), parts.stopErr)
				assert.Equal(t, tt.want, parts.calls)
				assert.Equal(t, 10*time.Second, parts.stopTime, "no matter how long comms takes")

				require.NoError(t, stopAPI(&fakeParts{}, &fakeParts{}))
			})
		})
	}
}

func TestPrepareRoapiToken(t *testing.T) {
	t.Run("next to the config file", func(t *testing.T) {
		dir := t.TempDir()
		parts := &fakeParts{}
		token := prepareRoapiToken(parts, filepath.Join(dir, "config.yml"))
		require.NotNil(t, parts.prepare, "comms prepares the token")

		require.NoError(t, parts.prepare())
		assert.FileExists(t, filepath.Join(dir, "roapi.token"))
		// Not NotEmpty, which would print the token.
		assert.True(t, token.Token() != "", "the server gets the token that comms has prepared") //nolint:testifylint // see above
	})

	t.Run("without a config file", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)

		parts := &fakeParts{}
		prepareRoapiToken(parts, "")
		require.NotNil(t, parts.prepare, "comms prepares the token")
		require.Error(t, parts.prepare())

		left, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, left, "nothing is created in the working directory")
	})
}
