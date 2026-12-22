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

// TestLoop_FallSilent: the 15 s have run out while messages may still wait. Only one
// from the session itself shows that its device is alive.
func TestLoop_FallSilent(t *testing.T) {
	heartbeat := DeviceMessage{Kind: KindHeartbeat}

	// begin returns a loop that serves a session whose 15 s are over, and the session.
	begin := func(t *testing.T) (*loop, *Session) {
		t.Helper()

		l := newLoop(New(Deps{Connected: func(bool) {}}))

		s, err := l.engine.Connect(Device{Name: "dev"})
		require.NoError(t, err)
		l.follow()
		time.Sleep(silentAfter)
		<-l.silence.C

		return l, s
	}

	t.Run("nothing waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l, s := begin(t)

			l.fallSilent()
			assert.ErrorIs(t, s.Err(), ErrDeviceSilent)
		})
	})

	t.Run("a message from the session waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l, s := begin(t)
			require.NoError(t, s.Deliver(t.Context(), heartbeat))

			l.fallSilent()
			require.NoError(t, s.Err())
			assert.Empty(t, l.engine.inbound)

			time.Sleep(silentAfter)
			<-l.silence.C // the wait began again
			l.fallSilent()
			assert.ErrorIs(t, s.Err(), ErrDeviceSilent)
		})
	})

	t.Run("a message from an earlier session waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l, s := begin(t)
			l.engine.inbound <- delivery{session: &Session{engine: l.engine}, message: heartbeat}

			l.fallSilent()
			assert.ErrorIs(t, s.Err(), ErrDeviceSilent)
		})
	})

	t.Run("a message from the next session waits", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			l, s := begin(t)
			s.Close()

			next, err := l.engine.Connect(Device{Name: "next"})
			require.NoError(t, err)
			require.NoError(t, next.Deliver(t.Context(), heartbeat))

			l.fallSilent()
			require.ErrorIs(t, s.Err(), errClosed)
			require.NoError(t, next.Err(), "the 15 s were not its own")
			assert.Same(t, next, l.session)
		})
	})
}
