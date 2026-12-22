package config

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A save turns a key without a value into a mapping. The comment beside it
// stays on its line.
func TestPersist_CommentBesideAKeyWithoutValueStays(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{
			"tilde before another key",
			"comms:\n  roapi: ~ # beside\n  x: 1\n",
			"comms:\n    roapi: # beside\n        talkgroup: 3\n    x: 1\n",
		},
		{
			"null at the end",
			"comms:\n  roapi: null # beside\n",
			"comms:\n    roapi: # beside\n        talkgroup: 3\n",
		},
		{
			"no null written",
			"comms:\n  roapi: # beside\n",
			"comms:\n    roapi: # beside\n        talkgroup: 3\n",
		},
		{
			"section above",
			"comms: ~ # beside\nx: 1\n",
			"comms: # beside\n    roapi:\n        talkgroup: 3\nx: 1\n",
		},
		{
			"comments above and below",
			"comms:\n  # above\n  roapi: ~ # beside\n  # below\n\n  x: 1\n",
			"comms:\n    # above\n    roapi: # beside\n        talkgroup: 3\n    # below\n\n    x: 1\n",
		},
		{
			"beside the key and beside the null",
			"comms:\n  roapi: # key\n    ~ # value\n",
			"comms:\n    roapi: # key # value\n        talkgroup: 3\n",
		},
		{
			"in braces over two lines",
			"comms: {roapi: ~, # beside\n  x: 1}\n",
			"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := setupTestConfigFromYAML(t, tt.in)

			require.NoError(t, c.PersistCommsRoapiTalkgroup(3))

			data, err := os.ReadFile(c.GetConfigFilePath())
			require.NoError(t, err)
			assert.Equal(t, 3, rereadConfig(t, c).GetCommsRoapiTalkgroup())

			if tt.want == "" {
				assert.Contains(t, string(data), "# beside")

				return
			}

			assert.Equal(t, tt.want, string(data))
		})
	}
}
