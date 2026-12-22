package comms

import (
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmanet/openmanetd/internal/comms/control"
)

// TestControlRegistry_KnownSourcesRegistered ensures every control source name
// supported by the legacy switch in buildEventSource has a corresponding
// registry entry installed by control_register.go's init().
func TestControlRegistry_KnownSourcesRegistered(t *testing.T) {
	for _, name := range []string{
		defaultCtrlSrc,
		controlSourceBS22,
		controlSourceBlueALSAXEvent,
		controlSourceROIP,
		controlSourceWeb,
		defaultControlSourceNanoPTT,
		controlSourceNone,
	} {
		name := name
		t.Run(name, func(t *testing.T) {
			f, ok := control.Lookup(name)
			assert.True(t, ok, "expected %q registered", name)
			assert.NotNil(t, f)
		})
	}
}

// TestCommsConfig_Validate exercises the Phase 2 Validate() method which
// gates the configured ControlSource against the registry.
func TestCommsConfig_Validate(t *testing.T) {
	t.Run("known", func(t *testing.T) {
		cfg := &CommsConfig{ControlSource: defaultCtrlSrc}
		assert.NoError(t, cfg.Validate())
	})

	t.Run("none", func(t *testing.T) {
		cfg := &CommsConfig{ControlSource: " None "}
		assert.NoError(t, cfg.Validate())
	})

	t.Run("unknown", func(t *testing.T) {
		cfg := &CommsConfig{ControlSource: "unsupported-source"}
		assert.Error(t, cfg.Validate())
	})
}

func TestNone_EventSourceIsIdle(t *testing.T) {
	cfg := &CommsConfig{Log: zerolog.Nop(), ControlSource: controlSourceNone}

	src, err := cfg.buildEventSource(&CommsRuntime{})

	require.NoError(t, err)
	assert.IsType(t, control.NewIdleSource(), src)
}
