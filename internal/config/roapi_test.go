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
			require.NoError(t, c.PersistCommsConfig(true, "openvlm", &want))
			assert.Equal(t, want, c.GetCommsRoapiEnable())

			assert.Equal(t, want, rereadConfig(t, c).GetCommsRoapiEnable())
		}
	})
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
			func(c *Config) error { return c.PersistCommsConfig(true, "openvlm", &on) },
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
			func(c *Config) error { return c.PersistCommsConfig(true, "openvlm", &on) },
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
