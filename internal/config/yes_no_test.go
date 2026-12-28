package config

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// loadLogged loads a config file and returns what the loading logged.
func loadLogged(t *testing.T, yamlContent string) (*Config, *bytes.Buffer) {
	t.Helper()

	v := viper.New()
	v.SetConfigType("yaml")
	require.NoError(t, v.ReadConfig(strings.NewReader(yamlContent)))

	log := &bytes.Buffer{}

	return newWithoutWatch(v, zerolog.New(log)), log
}

// meaning is what a value of a setting that is yes or no says.
type meaning int

const (
	yes meaning = iota
	no
	unset
	unreadable
)

// yesNoValues are values as written in the file.
func yesNoValues() map[string]meaning {
	return map[string]meaning{
		"true": yes, "TRUE": yes, `"True"`: yes, "yes": yes, "YES": yes, "on": yes, "On": yes, "1": yes, `"1"`: yes,
		"false": no, "False": no, `"false"`: no, "no": no, "No": no, `"nO"`: no, "off": no, "OFF": no, "0": no, `"0"`: no,
		"": unset, "~": unset, "null": unset,
		`""`: unreadable, "2": unreadable, "-1": unreadable, "0.5": unreadable, "f": unreadable, "n": unreadable,
		"fasle": unreadable, "disabled": unreadable, `" no"`: unreadable, "[no]": unreadable, "{a: no}": unreadable,
	}
}

func TestYesNoSettings_Values(t *testing.T) {
	for key, setting := range map[string]struct {
		yaml string
		get  func(*Config) bool
		want map[meaning]bool
	}{
		"bluetooth.managed": {
			"bluetooth:\n  managed: %s\n", (*Config).GetBluetoothManaged,
			map[meaning]bool{yes: true, no: false, unset: true, unreadable: true},
		},
		// Whoever wrote the key wanted a lock, so a typing mistake must not leave the node open.
		"comms.roapi.requireToken": {
			"comms:\n  roapi:\n    requireToken: %s\n", (*Config).GetCommsRoapiRequireToken,
			map[meaning]bool{yes: true, no: false, unset: false, unreadable: true},
		},
	} {
		for value, means := range yesNoValues() {
			t.Run(key+": "+value, func(t *testing.T) {
				c, log := loadLogged(t, fmt.Sprintf(setting.yaml, value))

				assert.Equal(t, setting.want[means], setting.get(c))

				if means != unreadable {
					assert.Empty(t, log.String())

					return
				}

				assert.Equal(t, 1, strings.Count(log.String(), "\n"), log.String())
				assert.Contains(t, log.String(), `"level":"warn"`)
				assert.Contains(t, log.String(), `"key":"`+key+`"`)
				assert.Contains(t, log.String(), "true is used")
			})
		}
	}
}

// Each setting has its own memory of what it warned about.
func TestYesNoSettings_WarnEachOnItsOwn(t *testing.T) {
	c, log := loadLogged(t, "bluetooth:\n  managed: maybe\ncomms:\n  roapi:\n    requireToken: maybe\n")
	assert.Equal(t, 1, strings.Count(log.String(), `"key":"bluetooth.managed"`), log.String())
	assert.Equal(t, 1, strings.Count(log.String(), `"key":"comms.roapi.requireToken"`), log.String())

	c.mu.Lock()
	warn := c.reload()
	c.mu.Unlock()
	warn()
	assert.Equal(t, 2, strings.Count(log.String(), "\n"), "nothing new to warn about")
}
