package config

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// loadManaged loads a config file and returns what the loading logged.
func loadManaged(t *testing.T, yamlContent string) (*Config, *bytes.Buffer) {
	t.Helper()

	v := viper.New()
	v.SetConfigType("yaml")
	require.NoError(t, v.ReadConfig(strings.NewReader(yamlContent)))

	log := &bytes.Buffer{}

	return newWithoutWatch(v, zerolog.New(log)), log
}

func TestBluetoothManaged_Values(t *testing.T) {
	tests := []struct {
		value string // as written in the file
		want  bool
		warns bool
	}{
		{value: "true", want: true},
		{value: "TRUE", want: true},
		{value: `"True"`, want: true},
		{value: "false", want: false},
		{value: "False", want: false},
		{value: `"false"`, want: false},
		{value: "yes", want: true},
		{value: "YES", want: true},
		{value: "no", want: false},
		{value: "No", want: false},
		{value: `"nO"`, want: false},
		{value: "on", want: true},
		{value: "On", want: true},
		{value: "off", want: false},
		{value: "OFF", want: false},
		{value: "1", want: true},
		{value: "0", want: false},
		{value: `"1"`, want: true},
		{value: `"0"`, want: false},
		{value: "~", want: true},
		{value: "null", want: true},
		{value: "", want: true},
		{value: `""`, want: true, warns: true},
		{value: "2", want: true, warns: true},
		{value: "-1", want: true, warns: true},
		{value: "0.5", want: true, warns: true},
		{value: "f", want: true, warns: true},
		{value: "n", want: true, warns: true},
		{value: "fasle", want: true, warns: true},
		{value: "disabled", want: true, warns: true},
		{value: `" no"`, want: true, warns: true},
		{value: "[no]", want: true, warns: true},
		{value: "{a: no}", want: true, warns: true},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			c, log := loadManaged(t, "bluetooth:\n  managed: "+tt.value+"\n")

			assert.Equal(t, tt.want, c.GetBluetoothManaged())

			if !tt.warns {
				assert.Empty(t, log.String())

				return
			}

			assert.Equal(t, 1, strings.Count(log.String(), "\n"), log.String())
			assert.Contains(t, log.String(), `"level":"warn"`)
			assert.Contains(t, log.String(), `"key":"bluetooth.managed"`)
		})
	}
}

func TestBluetoothManaged_WarningNamesTheValue(t *testing.T) {
	_, log := loadManaged(t, "bluetooth:\n  managed: fasle\n")

	assert.Contains(t, log.String(), `"value":"fasle"`)
}

// Every save and every change of the file loads the settings again. A value
// that stays unreadable is warned about once, a new one once more.
func TestBluetoothManaged_WarnsOncePerValue(t *testing.T) {
	c := setupTestConfigFromYAML(t, "bluetooth:\n  managed: true\n")
	log := &bytes.Buffer{}
	c.log = zerolog.New(log)
	path := c.GetConfigFilePath()

	load := func(value string) int {
		require.NoError(t, os.WriteFile(path, []byte("bluetooth:\n  managed: "+value+"\n"), 0o600))
		require.NoError(t, c.reloadFile(path))

		return strings.Count(log.String(), "\n")
	}

	assert.Equal(t, 1, load("maybe"))
	assert.Equal(t, 1, load("maybe"))
	require.NoError(t, c.PersistCommsRoapiTalkgroup(3))
	assert.Equal(t, 1, strings.Count(log.String(), "\n"), "after a save")
	assert.Equal(t, 2, load("perhaps"))
	assert.Equal(t, 2, load("off"))
	assert.False(t, c.GetBluetoothManaged())
	assert.Equal(t, 3, load("perhaps"))
	assert.True(t, c.GetBluetoothManaged())
}

// A save loads the settings too, so it can be the first to see the value.
func TestBluetoothManaged_SaveWarns(t *testing.T) {
	c := setupTestConfigFromYAML(t, "comms:\n  enable: true\n")
	log := &bytes.Buffer{}
	c.log = zerolog.New(log)
	c.v.Set("bluetooth.managed", "maybe")

	require.NoError(t, c.PersistCommsRoapiTalkgroup(3))

	assert.Equal(t, 1, strings.Count(log.String(), "\n"), log.String())
}
