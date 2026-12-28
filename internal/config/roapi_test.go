package config

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCommsRoapi_Load(t *testing.T) {
	tests := []struct {
		name, yaml string
		enable     bool
		tg         int
		maxTalk    time.Duration
	}{
		{"unset", "comms:\n  enable: true\n", false, 0, 60 * time.Second},
		{"set", "comms:\n  roapi:\n    enable: true\n    talkgroup: 3\n    maxTalkSeconds: 120\n", true, 3, 120 * time.Second},
		{"range limits", "comms:\n  roapi:\n    talkgroup: 32\n    maxTalkSeconds: 600\n", false, 32, 600 * time.Second},
		{"below range", "comms:\n  roapi:\n    talkgroup: -1\n    maxTalkSeconds: 1\n", false, 0, 10 * time.Second},
		{"above range", "comms:\n  roapi:\n    talkgroup: 33\n    maxTalkSeconds: 9999\n", false, 0, 600 * time.Second},
		{"text", "comms:\n  roapi:\n    enable: maybe\n    talkgroup: abc\n    maxTalkSeconds: soon\n", false, 0, 60 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, tt.yaml)
			assert.Equal(t, tt.enable, c.GetCommsRoapiEnable())
			assert.Equal(t, tt.tg, c.GetCommsRoapiTalkgroup())
			assert.Equal(t, tt.maxTalk, c.GetCommsRoapiMaxTalk())
		})
	}
}

func TestPersistCommsRoapiTalkgroup(t *testing.T) {
	c := setupTestConfigFromYAML(t, "# keep me\ncomms:\n  controlSource: openvlm\n")

	require.NoError(t, c.PersistCommsRoapiTalkgroup(3))

	assert.Equal(t, 3, c.GetCommsRoapiTalkgroup())
	assert.Equal(t, "openvlm", c.GetCommsControlSource())

	data, err := os.ReadFile(c.GetConfigFilePath())
	require.NoError(t, err)
	assert.Contains(t, string(data), "# keep me")
	assert.Contains(t, string(data), "talkgroup: 3")
	assert.Contains(t, string(data), "controlSource: openvlm")

	// Overwrite the saved value and read the file back on its own, without
	// the in-memory override.
	require.NoError(t, c.PersistCommsRoapiTalkgroup(5))
	assert.Equal(t, 5, c.GetCommsRoapiTalkgroup())
	assert.Equal(t, 5, rereadConfig(t, c).GetCommsRoapiTalkgroup())
}

func TestPersistCommsConfig_Roapi(t *testing.T) {
	read := func(t *testing.T, c *Config) string {
		t.Helper()

		data, err := os.ReadFile(c.GetConfigFilePath())
		require.NoError(t, err)

		return string(data)
	}

	t.Run("nil writes no key", func(t *testing.T) {
		c := setupTestConfigFromYAML(t, "comms:\n  enable: false\n")

		require.NoError(t, c.PersistCommsConfig(true, "openvlm", nil))

		assert.NotContains(t, read(t, c), "roapi")
	})

	t.Run("nil keeps a saved value", func(t *testing.T) {
		c := setupTestConfigFromYAML(t, "comms:\n  roapi:\n    enable: true\n")

		require.NoError(t, c.PersistCommsConfig(false, "openvlm", nil))

		assert.True(t, c.GetCommsRoapiEnable())
		assert.Contains(t, read(t, c), "roapi:\n        enable: true")
	})

	t.Run("true and false are written", func(t *testing.T) {
		c := setupTestConfigFromYAML(t, "comms:\n  enable: false\n")

		for _, want := range []bool{true, false} {
			require.NoError(t, c.PersistCommsConfig(true, "openvlm", &RoapiSettings{Enable: &want}))
			assert.Equal(t, want, c.GetCommsRoapiEnable())

			assert.Equal(t, want, rereadConfig(t, c).GetCommsRoapiEnable())
		}
	})
}

func TestPersistCommsConfig_RoapiRequireToken(t *testing.T) {
	on, off := true, false

	const saved = "comms:\n    enable: true\n    controlSource: openvlm\n"

	for name, tt := range map[string]struct {
		before, want string // what follows controlSource
		roapi        RoapiSettings
	}{
		"nothing given":                 {"", "", RoapiSettings{}},
		"nothing given, keeps the lock": {"    roapi:\n        requireToken: true\n", "    roapi:\n        requireToken: true\n", RoapiSettings{}},
		"on":                            {"", "    roapi:\n        requireToken: true\n", RoapiSettings{RequireToken: &on}},
		"off": {
			"    roapi:\n        requireToken: yes # shared network\n",
			"    roapi:\n        requireToken: false # shared network\n", RoapiSettings{RequireToken: &off},
		},
		"instead of a typing mistake": {
			"    roapi:\n        requireToken: ture\n", "    roapi:\n        requireToken: true\n", RoapiSettings{RequireToken: &on},
		},
		"leaves ROAPI as it is": {
			"    roapi:\n        enable: true\n        talkgroup: 3\n",
			"    roapi:\n        enable: true\n        talkgroup: 3\n        requireToken: true\n", RoapiSettings{RequireToken: &on},
		},
		"ROAPI leaves it as it is": {
			"    roapi:\n        requireToken: true\n", "    roapi:\n        requireToken: true\n        enable: false\n",
			RoapiSettings{Enable: &off},
		},
		"both": {"", "    roapi:\n        enable: true\n        requireToken: true\n", RoapiSettings{Enable: &on, RequireToken: &on}},
	} {
		t.Run(name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, saved+tt.before)

			require.NoError(t, c.PersistCommsConfig(true, "openvlm", &tt.roapi))

			data, err := os.ReadFile(c.GetConfigFilePath())
			require.NoError(t, err)
			assert.Equal(t, saved+tt.want, string(data))

			again := rereadConfig(t, c)
			assert.Equal(t, again.GetCommsRoapiRequireToken(), c.GetCommsRoapiRequireToken(), "as after a restart")
			assert.Equal(t, again.GetCommsRoapiEnable(), c.GetCommsRoapiEnable(), "as after a restart")

			if tt.roapi.RequireToken != nil {
				assert.Equal(t, *tt.roapi.RequireToken, c.GetCommsRoapiRequireToken())
			}
		})
	}
}

// rereadConfig loads the saved file into a fresh Config, so that nothing comes
// from the in-memory override.
func rereadConfig(t *testing.T, c *Config) *Config {
	t.Helper()

	data, err := os.ReadFile(c.GetConfigFilePath())
	require.NoError(t, err)

	return setupTestConfigFromYAML(t, string(data))
}

// A key written with no value, such as "roapi:" with every child commented
// out, must still take a save.
func TestPersist_KeyWithoutValue(t *testing.T) {
	on, volume := true, 40

	tests := []struct {
		name, yaml string
		save       func(*Config) error
		check      func(*testing.T, *Config)
	}{
		{
			"roapi enable", "comms:\n  roapi:\n",
			func(c *Config) error { return c.PersistCommsConfig(true, "openvlm", &RoapiSettings{Enable: &on}) },
			func(t *testing.T, c *Config) { assert.True(t, c.GetCommsRoapiEnable()) },
		},
		{
			"roapi talkgroup", "comms:\n  roapi:\n",
			func(c *Config) error { return c.PersistCommsRoapiTalkgroup(3) },
			func(t *testing.T, c *Config) { assert.Equal(t, 3, c.GetCommsRoapiTalkgroup()) },
		},
		{
			"comms", "comms:\n",
			func(c *Config) error { return c.PersistCommsRoapiTalkgroup(3) },
			func(t *testing.T, c *Config) { assert.Equal(t, 3, c.GetCommsRoapiTalkgroup()) },
		},
		{
			"audio", "comms:\n  audio: null\n",
			func(c *Config) error { return c.PersistCommsAudio(&volume, nil, nil) },
			func(t *testing.T, c *Config) { assert.Equal(t, 40, c.GetCommsAudioSpeakerVolume()) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, tt.yaml)

			require.NoError(t, tt.save(c))

			tt.check(t, rereadConfig(t, c))
		})
	}
}

func TestPersist_KeyWithoutValueKeepsComments(t *testing.T) {
	c := setupTestConfigFromYAML(t,
		"comms:\n  # above roapi\n  roapi: # beside roapi\n  # enable: false\n  controlSource: openvlm\n")

	require.NoError(t, c.PersistCommsRoapiTalkgroup(3))

	data, err := os.ReadFile(c.GetConfigFilePath())
	require.NoError(t, err)

	for _, comment := range []string{"# above roapi", "# beside roapi", "# enable: false"} {
		assert.Contains(t, string(data), comment)
	}

	reread := rereadConfig(t, c)
	assert.Equal(t, 3, reread.GetCommsRoapiTalkgroup())
	assert.Equal(t, "openvlm", reread.GetCommsControlSource())
}

// A section that holds a value or a list is left as it is and the save fails.
func TestPersist_KeyHoldsData(t *testing.T) {
	on := true

	tests := []struct {
		name, yaml, key string
		save            func(*Config) error
	}{
		{
			"roapi scalar", "comms:\n  roapi: yes please\n", "roapi",
			func(c *Config) error { return c.PersistCommsConfig(true, "openvlm", &RoapiSettings{Enable: &on}) },
		},
		{
			"roapi list", "comms:\n  roapi:\n    - 3\n", "roapi",
			func(c *Config) error { return c.PersistCommsRoapiTalkgroup(3) },
		},
		{
			"comms scalar", "comms: off\n", "comms",
			func(c *Config) error { return c.PersistCommsRoapiTalkgroup(3) },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, tt.yaml)

			require.ErrorContains(t, tt.save(c), `"`+tt.key+`"`)

			data, err := os.ReadFile(c.GetConfigFilePath())
			require.NoError(t, err)
			assert.Equal(t, tt.yaml, string(data))
		})
	}
}

func TestBluetoothManaged(t *testing.T) {
	assert.True(t, setupTestConfigFromYAML(t, "comms:\n  enable: true\n").GetBluetoothManaged())
	assert.False(t, setupTestConfigFromYAML(t, "bluetooth:\n  managed: false\n").GetBluetoothManaged())
}

// Every save refuses every section on its way that is no mapping.
func TestPersist_SectionIsNoMapping(t *testing.T) {
	on := true
	volume := 50
	after := 30 * time.Second

	blos := func(c *Config) error { return c.PersistBLOSConfig(true) }
	comms := func(c *Config) error { return c.PersistCommsConfig(true, "openvlm", &RoapiSettings{Enable: &on}) }
	talkgroup := func(c *Config) error { return c.PersistCommsRoapiTalkgroup(3) }
	audio := func(c *Config) error { return c.PersistCommsAudio(&volume, &volume, &on) }
	alerts := func(c *Config) error { return c.PersistCommsLinkAlerts(&on, &on, &after) }
	setup := func(c *Config) error { return c.PersistSetupAndAuth(true, true) }
	gnss := func(c *Config) error { return c.PersistGNSSConfig(true, true, true, "uid", "internal") }

	tests := []struct {
		name, yaml, key string
		save            func(*Config) error
	}{
		{"blos", "blos: 5\n", "blos", blos},
		{"comms of the comms settings", "comms: 5\n", "comms", comms},
		{"comms of the talk group", "comms: 5\n", "comms", talkgroup},
		{"comms.roapi of the comms settings", "comms:\n  roapi: 5\n", "roapi", comms},
		{"comms.roapi of the talk group", "comms:\n  roapi: 5\n", "roapi", talkgroup},
		{"comms of the audio settings", "comms: 5\n", "comms", audio},
		{"comms.audio", "comms:\n  audio: 5\n", "audio", audio},
		{"comms of the link alerts", "comms: 5\n", "comms", alerts},
		{"comms.linkAlerts", "comms:\n  linkAlerts: 5\n", "linkAlerts", alerts},
		{"setup", "setup: 5\n", "setup", setup},
		{"auth", "auth: 5\n", "auth", setup},
		{"gnss", "gnss: 5\n", "gnss", gnss},
		{"gnss.sendAsExternalGNSSSource", "gnss:\n  sendAsExternalGNSSSource: 5\n", "sendAsExternalGNSSSource", gnss},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, tt.yaml)

			require.ErrorContains(t, tt.save(c), `config key "`+tt.key+`" is not a mapping`)

			data, err := os.ReadFile(c.GetConfigFilePath())
			require.NoError(t, err)
			assert.Equal(t, tt.yaml, string(data))
		})
	}
}
