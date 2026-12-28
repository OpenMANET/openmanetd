package frontend

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/openmanet/openmanetd/internal/config"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const settingsYAML = `# written by hand
comms:
    enable: true
    debug: false # for support
    roapi:
        talkgroup: 1
`

// newSettingsServer returns the handler of a server whose config file holds content.
func newSettingsServer(t *testing.T, content string) (http.Handler, *config.Config) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	v := viper.New()
	v.SetConfigFile(path)
	require.NoError(t, v.ReadInConfig())

	cfg := config.NewWithoutWatch(v)

	return newTestServer(func(s *Server) { s.cfg = cfg }).handler(), cfg
}

func configFile(t *testing.T, cfg *config.Config) string {
	t.Helper()

	data, err := os.ReadFile(cfg.GetConfigFilePath())
	require.NoError(t, err)

	return string(data)
}

func postSettings(h http.Handler, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/settings/config", strings.NewReader(body)))

	return rec
}

func TestSettingsConfig_PostChangesOnlyWhatItCarries(t *testing.T) {
	h, cfg := newSettingsServer(t, settingsYAML)

	rec := postSettings(h, `{"comms":{"debug":true}}`)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"status":"saved"}`, rec.Body.String())
	assert.Equal(t, strings.Replace(settingsYAML, "debug: false", "debug: true", 1), configFile(t, cfg))
	assert.True(t, cfg.GetCommsDebug())
}

// restart_service tells the server what to do next. It is no setting.
func TestSettingsConfig_PostKeepsTheRestartFlagOutOfTheFile(t *testing.T) {
	for _, flag := range []string{"false", `"yes"`, "null"} {
		t.Run(flag, func(t *testing.T) {
			h, cfg := newSettingsServer(t, settingsYAML)

			rec := postSettings(h, `{"restart_service":`+flag+`}`)

			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, settingsYAML, configFile(t, cfg))
		})
	}
}

// A file that cannot be read as YAML may still hold all of the operator's settings.
func TestSettingsConfig_PostLeavesADamagedFileAlone(t *testing.T) {
	h, cfg := newSettingsServer(t, settingsYAML)
	require.NoError(t, os.WriteFile(cfg.GetConfigFilePath(), []byte("comms: ["), 0o600))

	rec := postSettings(h, `{"comms":{"debug":true}}`)

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, rec.Body.String(), "parsing config file")
	assert.Equal(t, "comms: [", configFile(t, cfg))
}

func TestSettingsConfig_PostRefusesWhatIsNoObject(t *testing.T) {
	h, cfg := newSettingsServer(t, settingsYAML)

	rec := postSettings(h, `[1]`)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, settingsYAML, configFile(t, cfg))
}

func TestSettingsConfig_GetReadsTheFileInUse(t *testing.T) {
	h, _ := newSettingsServer(t, settingsYAML)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/settings/config", nil))

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"comms":{"enable":true,"debug":false,"roapi":{"talkgroup":1}}}`, rec.Body.String())
}

func TestSettingsConfig_GetReportsAFileItCannotRead(t *testing.T) {
	h, cfg := newSettingsServer(t, settingsYAML)

	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/settings/config", nil))

		return rec
	}

	require.NoError(t, os.WriteFile(cfg.GetConfigFilePath(), []byte("comms: ["), 0o600))

	rec := get()
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, rec.Body.String(), "failed to parse config")

	require.NoError(t, os.Remove(cfg.GetConfigFilePath()))

	rec = get()
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, rec.Body.String(), "failed to read config")
}

func TestSettingsConfig_OtherMethodsAreRefused(t *testing.T) {
	h, cfg := newSettingsServer(t, settingsYAML)
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/settings/config", nil))

	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, settingsYAML, configFile(t, cfg))
}

// Comms saves the talk group on its own, so it can happen at the same moment as
// a save of the Settings page. Neither may undo the other.
func TestSettingsConfig_PostWhileTheDaemonSaves(t *testing.T) {
	h, cfg := newSettingsServer(t, settingsYAML)

	for i := range 100 {
		debug := i%2 == 0
		group := i%32 + 1

		var (
			saves   sync.WaitGroup
			saveErr error
			rec     *httptest.ResponseRecorder
		)

		saves.Go(func() { saveErr = cfg.PersistCommsRoapiTalkgroup(group) })
		saves.Go(func() {
			body := `{"comms":{"debug":false}}`
			if debug {
				body = `{"comms":{"debug":true}}`
			}

			rec = postSettings(h, body)
		})
		saves.Wait()

		require.NoError(t, saveErr)
		require.Equal(t, http.StatusOK, rec.Code)

		v := viper.New()
		v.SetConfigFile(cfg.GetConfigFilePath())
		require.NoError(t, v.ReadInConfig())
		require.Equal(t, group, v.GetInt("comms.roapi.talkgroup"), "round %d: the page undid the talk group", i)
		require.Equal(t, debug, v.GetBool("comms.debug"), "round %d: the talk group undid the page", i)
	}
}
