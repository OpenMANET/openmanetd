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

			// Read the file back on its own, without the in-memory override.
			reread := setupTestConfigFromYAML(t, read(t, c))
			assert.Equal(t, want, reread.GetCommsRoapiEnable())
		}
	})
}

func TestBluetoothManaged(t *testing.T) {
	assert.True(t, setupTestConfigFromYAML(t, "comms:\n  enable: true\n").GetBluetoothManaged())
	assert.False(t, setupTestConfigFromYAML(t, "bluetooth:\n  managed: false\n").GetBluetoothManaged())
}
