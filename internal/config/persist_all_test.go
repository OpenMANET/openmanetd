package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// persistCase is one call of a Persist function: what it changes in savedYAML
// and how it names itself in an error.
type persistCase struct {
	name string
	what string
	save func(*Config) error
	edit *strings.Replacer
}

// persistCases holds one call of each Persist function.
func persistCases() []persistCase {
	var (
		off           = false
		on            = true
		speaker, mic  = 70, 80
		restoredAfter = 90 * time.Second
	)

	return []persistCase{
		{
			"BLOS", "blos.enable",
			func(c *Config) error { return c.PersistBLOSConfig(false) },
			strings.NewReplacer("# overlay\n    enable: true", "# overlay\n    enable: false"),
		},
		{
			"comms", "comms config",
			func(c *Config) error {
				return c.PersistCommsConfig(false, "nanoptt", &RoapiSettings{Enable: &off, RequireToken: &off})
			},
			strings.NewReplacer("comms:\n    enable: true", "comms:\n    enable: false",
				"controlSource: web", "controlSource: nanoptt",
				"roapi:\n        enable: true", "roapi:\n        enable: false", "requireToken: true", "requireToken: false"),
		},
		{
			"comms without ROAPI", "comms config",
			func(c *Config) error { return c.PersistCommsConfig(false, "nanoptt", nil) },
			strings.NewReplacer("comms:\n    enable: true", "comms:\n    enable: false",
				"controlSource: web", "controlSource: nanoptt"),
		},
		{
			"talk group", "comms.roapi config",
			func(c *Config) error { return c.PersistCommsRoapiTalkgroup(3) },
			strings.NewReplacer("talkgroup: 2", "talkgroup: 3"),
		},
		{
			"audio", "comms.audio config",
			func(c *Config) error { return c.PersistCommsAudio(&speaker, &mic, &off) },
			strings.NewReplacer("speakerVolume: 40", "speakerVolume: 70", "micVolume: 30", "micVolume: 80",
				"agc: true", "agc: false"),
		},
		{
			"audio, nothing given", "comms.audio config",
			func(c *Config) error { return c.PersistCommsAudio(nil, nil, nil) },
			strings.NewReplacer(),
		},
		{
			"link alerts", "comms.linkAlerts config",
			func(c *Config) error { return c.PersistCommsLinkAlerts(&on, &on, &restoredAfter) },
			strings.NewReplacer("noPeersBlock: false", "noPeersBlock: true", "restoredTone: false", "restoredTone: true",
				"restoredAfterSeconds: 60", "restoredAfterSeconds: 90"),
		},
		{
			"link alerts, nothing given", "comms.linkAlerts config",
			func(c *Config) error { return c.PersistCommsLinkAlerts(nil, nil, nil) },
			strings.NewReplacer(),
		},
		{
			"GNSS", "gnss config",
			func(c *Config) error { return c.PersistGNSSConfig(false, false, false, "node-2", "internal") },
			strings.NewReplacer("gnss:\n    enable: true", "gnss:\n    enable: false", "source: external", "source: internal",
				"sendAsNMEA: true", "sendAsNMEA: false", "sendAsCoT: true", "sendAsCoT: false", "node-1", "node-2"),
		},
		{
			"setup and auth", "setup/auth config",
			func(c *Config) error { return c.PersistSetupAndAuth(false, false) },
			strings.NewReplacer("complete: true", "complete: false", "enable: true # keep", "enable: false # keep"),
		},
		{
			"any keys", "config",
			func(c *Config) error {
				return c.PersistChanges(map[string]any{
					"meshNetInterface": "mesh-2",
					"comms": map[string]any{
						"controlSource": "nanoptt",
						"audio":         map[string]any{"micVolume": 80.0, "agc": false}, // JSON has no integers
					},
				})
			},
			strings.NewReplacer("mesh-test", "mesh-2", "controlSource: web", "controlSource: nanoptt",
				"micVolume: 30", "micVolume: 80", "agc: true", "agc: false"),
		},
		{
			"any keys, nothing given", "config",
			func(c *Config) error { return c.PersistChanges(nil) },
			strings.NewReplacer(),
		},
	}
}

// A save changes its own values and nothing else in the file, and the settings
// in memory are what a restart would read.
func TestPersist_ChangesOnlyItsOwnValues(t *testing.T) {
	for _, tt := range persistCases() {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, savedYAML)

			require.NoError(t, tt.save(c))

			data, err := os.ReadFile(c.GetConfigFilePath())
			require.NoError(t, err)
			assert.Equal(t, tt.edit.Replace(savedYAML), string(data))
			assert.Equal(t, settings(rereadConfig(t, c)), settings(c))
		})
	}
}

func TestPersist_Errors(t *testing.T) {
	for _, tt := range persistCases() {
		t.Run(tt.name, func(t *testing.T) {
			require.EqualError(t, tt.save(NewWithoutWatch(viper.New())), "no config file path configured")

			v := viper.New()
			v.SetConfigFile(filepath.Join(t.TempDir(), "absent.yml"))
			err := tt.save(NewWithoutWatch(v))
			require.ErrorContains(t, err, "reading config file: ")
			require.ErrorIs(t, err, os.ErrNotExist)

			for content, want := range map[string]string{
				"blos: [":  "parsing config file: ",
				"":         "updating " + tt.what + ": unexpected YAML structure: expected document node",
				"- blos\n": "updating " + tt.what + ": unexpected YAML structure: expected mapping node at root",
			} {
				c := setupTestConfigFromYAML(t, savedYAML)
				before := settings(c)

				require.NoError(t, os.WriteFile(c.GetConfigFilePath(), []byte(content), 0o600))
				require.ErrorContains(t, tt.save(c), want)

				data, err := os.ReadFile(c.GetConfigFilePath())
				require.NoError(t, err)
				assert.Equal(t, content, string(data), "the file changed")
				assert.Equal(t, before, settings(c), "the settings changed")
			}
		})
	}
}
