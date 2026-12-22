package roapi

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoop_TicksOnlyWhileActive: an idle node must not wake 50 times a second.
func TestLoop_TicksOnlyWhileActive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := New(Deps{Connected: func(bool) {}})
		l := newLoop(e)

		ticks := func() bool {
			l.follow()
			time.Sleep(time.Second)

			select {
			case <-l.ticker.C:
				return true
			default:
				return false
			}
		}

		assert.False(t, ticks(), "no device")

		s, err := e.Connect(Device{Name: "dev"})
		require.NoError(t, err)
		assert.False(t, ticks(), "connected, not activated")

		s.Activate()
		assert.True(t, ticks(), "active")

		s.Close()
		assert.False(t, ticks(), "the device left")
	})
}

// TestLoop_IgnoresAnEndedSession: a message of the old session that is still in
// the channel must not count for the new one.
func TestLoop_IgnoresAnEndedSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := New(Deps{Connected: func(bool) {}})
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		go e.Run(ctx)

		old, err := e.Connect(Device{Name: "old"})
		require.NoError(t, err)
		old.Close()

		current, err := e.Connect(Device{Name: "current"})
		require.NoError(t, err)

		time.Sleep(10 * time.Second)

		e.inbound <- delivery{session: old, message: DeviceMessage{Kind: KindHeartbeat}}

		time.Sleep(5100 * time.Millisecond)
		assert.ErrorIs(t, current.Err(), ErrDeviceSilent)
	})
}
