package config

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBluetoothManaged_WarningNamesTheValue(t *testing.T) {
	_, log := loadLogged(t, "bluetooth:\n  managed: fasle\n")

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
