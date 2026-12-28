package openmanet

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openmanet/openmanetd/internal/auth"
	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/rs/zerolog"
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
	const (
		open   = "devices connect without an access token"
		locked = "devices need the access token"
	)

	// comms calls prepare each time that it starts with ROAPI on.
	start := func(t *testing.T, path string, login bool, required *bool) (token *auth.TokenFile, prepare func() (string, error)) {
		t.Helper()

		var log bytes.Buffer

		parts := &fakeParts{}
		token = prepareRoapiToken(parts, path, login, func() bool { return *required }, zerolog.New(&log))
		require.NotNil(t, parts.prepare, "comms prepares the token")

		return token, func() (string, error) {
			log.Reset()

			err := parts.prepare()

			return log.String(), err
		}
	}

	t.Run("none before one is required", func(t *testing.T) {
		dir, required := t.TempDir(), false
		file := filepath.Join(dir, "roapi.token")
		token, prepare := start(t, filepath.Join(dir, "config.yml"), true, &required)

		log, err := prepare()
		require.NoError(t, err)
		assert.Contains(t, log, open)
		assert.NotContains(t, log, locked)
		assert.NoFileExists(t, file)

		required = true
		log, err = prepare()
		require.NoError(t, err)
		assert.Contains(t, log, locked)
		assert.Contains(t, log, file, "where it is")
		assert.NotContains(t, log, open)
		assert.FileExists(t, file)

		// Not NotEmpty, which would print the token.
		first := token.Token()
		assert.True(t, first != "", "the server gets the token that comms has prepared") //nolint:testifylint // see above
		assert.False(t, strings.Contains(log, first), "the token is never logged")

		required = false
		_, err = prepare()
		require.NoError(t, err)
		assert.FileExists(t, file, "the devices have this token")

		required = true
		_, err = prepare()
		require.NoError(t, err)
		assert.True(t, token.Token() == first, "off and on again keeps the token")
	})

	t.Run("none while the login is off", func(t *testing.T) {
		dir, required := t.TempDir(), true
		_, prepare := start(t, filepath.Join(dir, "config.yml"), false, &required)

		log, err := prepare()
		require.NoError(t, err)
		assert.Contains(t, log, open)
		assert.NotContains(t, log, locked)
		assert.NoFileExists(t, filepath.Join(dir, "roapi.token"))
	})

	t.Run("damaged", func(t *testing.T) {
		dir, required := t.TempDir(), true
		require.NoError(t, os.WriteFile(filepath.Join(dir, "roapi.token"), []byte("short"), 0o600))

		_, prepare := start(t, filepath.Join(dir, "config.yml"), true, &required)
		log, err := prepare()
		require.Error(t, err)
		assert.Empty(t, log, "comms logs the error; nobody can connect")

		required = false
		_, err = prepare()
		require.NoError(t, err, "nobody needs the file")
	})

	t.Run("without a config file", func(t *testing.T) {
		dir, required := t.TempDir(), true
		t.Chdir(dir)

		_, prepare := start(t, "", true, &required)
		_, err := prepare()
		require.Error(t, err)

		left, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Empty(t, left, "nothing is created in the working directory")

		required = false
		_, err = prepare()
		require.NoError(t, err)
	})
}
