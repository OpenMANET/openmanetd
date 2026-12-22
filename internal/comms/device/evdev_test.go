package device

import (
	"os"
	"path/filepath"
	"testing"

	evdev "github.com/gvalkov/golang-evdev"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The search opens every input device of the machine, and only one is wanted.
func TestFindEvdev_ClosesTheOthers(t *testing.T) {
	tests := map[string]struct {
		names []string
		want  int // index of the device that is returned; -1 for none
	}{
		"first":     {[]string{"button", "mouse", "keyboard"}, 0},
		"last":      {[]string{"mouse", "keyboard", "button"}, 2},
		"two":       {[]string{"mouse", "button", "button"}, 1},
		"none":      {[]string{"mouse", "keyboard"}, -1},
		"no device": {nil, -1},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var devs []*evdev.InputDevice

			for _, name := range tc.names {
				f, err := os.Create(filepath.Join(t.TempDir(), "event"))
				require.NoError(t, err)

				devs = append(devs, &evdev.InputDevice{Name: name, File: f})
			}

			found := findEvdev(func(path ...string) ([]*evdev.InputDevice, error) {
				assert.Equal(t, []string{"/dev/input/event*"}, path)

				return devs, nil
			}, "/dev/input/event*", "button")

			if tc.want < 0 {
				assert.Nil(t, found)
			} else {
				assert.Same(t, devs[tc.want], found)
			}

			for i, d := range devs {
				err := d.File.Close()
				if i == tc.want {
					assert.NoError(t, err, "the device that was found is closed")
				} else {
					assert.ErrorIs(t, err, os.ErrClosed, "device %d is still open", i)
				}
			}
		})
	}
}

func TestFindEvdev_NoDevices(t *testing.T) {
	assert.Nil(t, FindEvdev(filepath.Join(t.TempDir(), "event*"), "button"))
}
