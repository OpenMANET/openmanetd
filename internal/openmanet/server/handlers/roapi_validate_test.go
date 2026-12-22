package handlers_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	roapiv1 "github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1"
)

func TestRoapiValidate_Hello(t *testing.T) {
	t.Parallel()

	v := newValidator(t)

	tests := []struct {
		name   string
		change func(h *roapiv1.Hello)
		valid  bool
	}{
		{name: "unchanged", change: func(*roapiv1.Hello) {}, valid: true},
		{name: "name of 32 characters", change: func(h *roapiv1.Hello) { h.Name = strings.Repeat("a", 32) }, valid: true},
		{name: "version of 32 characters", change: func(h *roapiv1.Hello) { h.Version = strings.Repeat("1", 32) }, valid: true},
		{name: "talkgroup 0", change: func(h *roapiv1.Hello) { h.Talkgroup = 0 }, valid: true},
		{name: "talkgroup 32", change: func(h *roapiv1.Hello) { h.Talkgroup = 32 }, valid: true},
		{name: "name empty", change: func(h *roapiv1.Hello) { h.Name = "" }},
		{name: "name of 33 characters", change: func(h *roapiv1.Hello) { h.Name = strings.Repeat("a", 33) }},
		{name: "version of 33 characters", change: func(h *roapiv1.Hello) { h.Version = strings.Repeat("1", 33) }},
		{name: "talkgroup 33", change: func(h *roapiv1.Hello) { h.Talkgroup = 33 }},
		{name: "format unspecified", change: func(h *roapiv1.Hello) { h.Format = roapiv1.AudioFormat_AUDIO_FORMAT_UNSPECIFIED }},
		{name: "format unknown", change: func(h *roapiv1.Hello) { h.Format = roapiv1.AudioFormat(99) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			hello := &roapiv1.Hello{
				Name:   "gw",
				Format: roapiv1.AudioFormat_AUDIO_FORMAT_PCM_S16LE_48K_MONO_20MS,
			}
			tt.change(hello)

			err := v.Validate(hello)
			if tt.valid {
				require.NoError(t, err)

				return
			}

			assert.Error(t, err)
		})
	}
}

// A message this node does not know arrives as a request with no message set,
// which has to pass validation so that it can be ignored.
func TestRoapiValidate_EmptyStreamAudioRequest(t *testing.T) {
	t.Parallel()

	require.NoError(t, newValidator(t).Validate(&roapiv1.StreamAudioRequest{}))
}
