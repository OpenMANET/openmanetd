package config

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPersistChanges(t *testing.T) {
	tests := []struct {
		name    string
		file    string
		changes map[string]any
		want    string
	}{
		{
			"new keys go to the end of their section, in order",
			"comms:\n    enable: true\nblos:\n    enable: true\n",
			map[string]any{"comms": map[string]any{"trace": true, "debug": true}, "dbFile": "/tmp/a.db"},
			"comms:\n    enable: true\n    debug: true\n    trace: true\nblos:\n    enable: true\ndbFile: /tmp/a.db\n",
		},
		{
			"a missing section is made",
			"dbFile: a.db\n",
			map[string]any{"comms": map[string]any{"audio": map[string]any{"agc": true}}},
			"dbFile: a.db\ncomms:\n    audio:\n        agc: true\n",
		},
		{
			"a section without a value is filled",
			"comms: # audio\ndbFile: a.db\n",
			map[string]any{"comms": map[string]any{"debug": true}},
			"comms: # audio\n    debug: true\ndbFile: a.db\n",
		},
		{
			"comments stay with a replaced value",
			"# above\ndbFile: a.db # beside\nblos: {}\n",
			map[string]any{"dbFile": "b.db"},
			"# above\ndbFile: b.db # beside\nblos: {}\n",
		},
		{
			"a text that looks like another type stays a text",
			"dbFile: a.db\n",
			map[string]any{"dbFile": "true"},
			"dbFile: \"true\"\n",
		},
		{
			"a list is replaced as a whole",
			"alfred:\n    peers: [a, b]\n",
			map[string]any{"alfred": map[string]any{"peers": []any{"c"}}},
			"alfred:\n    peers:\n        - c\n",
		},
		{
			"a comment beside a list stays with its key",
			"alfred:\n    peers: [a, b] # by hand\n    mode: master\n",
			map[string]any{"alfred": map[string]any{"peers": []any{"c"}}},
			"alfred:\n    peers: # by hand\n        - c\n    mode: master\n",
		},
		{
			"a list becomes a single value",
			"alfred:\n    peers: # by hand\n        - a\n    mode: master\n",
			map[string]any{"alfred": map[string]any{"peers": "none"}},
			"alfred:\n    peers: none # by hand\n    mode: master\n",
		},
		{
			"a section in braces stays in braces",
			"comms: {enable: true, peers: [a]} # by hand\ndbFile: a.db\n",
			map[string]any{"comms": map[string]any{"debug": true, "enable": false, "peers": []any{"c"}}},
			"comms: {enable: false, peers: [c], debug: true} # by hand\ndbFile: a.db\n",
		},
		{
			"null empties a key",
			"dbFile: a.db\n",
			map[string]any{"dbFile": nil},
			"dbFile: null\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, tt.file)

			require.NoError(t, c.PersistChanges(tt.changes))

			data, err := os.ReadFile(c.GetConfigFilePath())
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(data))
		})
	}
}

// A value where the change has a section is somebody's data. Nothing is saved
// then, also not the part of the change that would fit.
func TestPersistChanges_ValueInPlaceOfASection(t *testing.T) {
	const file = "comms: 5\ndbFile: a.db\n"

	c := setupTestConfigFromYAML(t, file)

	err := c.PersistChanges(map[string]any{
		"alfredMode": "master",
		"comms":      map[string]any{"debug": true},
		"dbFile":     "b.db",
	})
	require.EqualError(t, err, `updating config: config key "comms" is not a mapping`)

	data, err := os.ReadFile(c.GetConfigFilePath())
	require.NoError(t, err)
	assert.Equal(t, file, string(data))
	assert.Equal(t, "a.db", c.GetDBFile())
}

// unsavable is a value that has no form in YAML.
type unsavable struct{}

func (unsavable) MarshalYAML() (any, error) { return nil, assert.AnError }

func TestPersistChanges_ValueWithoutAForm(t *testing.T) {
	c := setupTestConfigFromYAML(t, savedYAML)

	err := c.PersistChanges(map[string]any{"comms": map[string]any{"debug": unsavable{}}})
	require.ErrorIs(t, err, assert.AnError)
	require.ErrorContains(t, err, `updating config: config key "debug": `)

	data, err := os.ReadFile(c.GetConfigFilePath())
	require.NoError(t, err)
	assert.Equal(t, savedYAML, string(data))
}

// What an earlier save of this process has set must not hide the new value.
func TestPersistChanges_AfterAnotherSaveOfTheSameKey(t *testing.T) {
	c := setupTestConfigFromYAML(t, savedYAML)
	require.NoError(t, c.PersistCommsConfig(true, "openvlm", nil))

	require.NoError(t, c.PersistChanges(map[string]any{"comms": map[string]any{"controlSource": "nanoptt"}}))

	assert.Equal(t, "nanoptt", c.GetCommsControlSource())
}
