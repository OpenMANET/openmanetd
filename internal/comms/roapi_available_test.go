package comms_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/openmanet/openmanetd/internal/comms"
)

func TestRoapiAvailable(t *testing.T) {
	for _, src := range []string{"openvlm", "nanoptt", "none", " NONE ", "", "typo"} {
		assert.True(t, comms.RoapiAvailable(src, false), src)
		assert.False(t, comms.RoapiAvailable(src, true), src)
	}

	for _, src := range []string{"web", "roip", "bs22", "bluealsa_xevent"} {
		assert.False(t, comms.RoapiAvailable(src, false), src)
	}
}
