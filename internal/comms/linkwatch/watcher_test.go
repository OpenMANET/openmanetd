package linkwatch_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
)

func defaultSettings() *linkwatch.Settings {
	return &linkwatch.Settings{
		NoPeersBlock:  true,
		RestoredTone:  true,
		RestoredAfter: 3 * time.Minute,
	}
}

func fixture(t *testing.T) (*linkwatch.Watcher, *fakeProbe, *fakeClock, *recorder) {
	t.Helper()

	p, c, r := &fakeProbe{}, newFakeClock(), &recorder{}

	return newWatcher(t, p, c, r, defaultSettings()), p, c, r
}

func TestWatcher_UnknownBeforeFirstStep(t *testing.T) {
	w, _, _, _ := fixture(t)

	assert.Equal(t, linkwatch.StateUnknown, w.State())

	var s linkwatch.Snapshot

	w.Snapshot(&s)
	assert.Equal(t, "unknown", s.State)
}

func TestWatcher_BootIsolatedThenRestoredAfterThreshold(t *testing.T) {
	w, p, c, r := fixture(t)

	c.Advance(2 * time.Second)
	p.set(linkwatch.Counts{}, nil)
	w.Step()
	assert.Equal(t, linkwatch.StateIsolated, w.State())
	assert.True(t, w.Status().IsolatedSince.Equal(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)))

	c.Advance(2*time.Minute + 58*time.Second)
	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 3}, nil)
	w.Step()

	assert.Equal(t, linkwatch.StateConnected, w.State())
	assert.Equal(t, 1, r.getRestored())
	assert.Equal(t, uint32(1), w.RestoredCues())

	st := w.Status()
	assert.Equal(t, 3*time.Minute, st.LastOutage)
	assert.Equal(t, 3, st.Reachable)
	assert.True(t, st.IsolatedSince.IsZero())
}

func TestWatcher_ShortOutageSilent(t *testing.T) {
	w, p, c, r := fixture(t)

	p.set(linkwatch.Counts{Neighbors: 2, Reachable: 2}, nil)
	w.Step()
	require.Equal(t, linkwatch.StateConnected, w.State())

	c.Advance(time.Minute)
	isolatedAt := c.Now()

	p.set(linkwatch.Counts{}, nil)
	w.Step()
	require.Equal(t, linkwatch.StateIsolated, w.State())
	assert.True(t, w.Status().IsolatedSince.Equal(isolatedAt))

	c.Advance(40 * time.Second)
	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)
	w.Step()

	assert.Equal(t, linkwatch.StateConnected, w.State())
	assert.Equal(t, 0, r.getRestored())
	assert.Equal(t, 40*time.Second, w.Status().LastOutage)
}

// TestWatcher_StatusIsolatedFor pins the elapsed isolation reported for the
// API: measured from the watcher's own clock readings (startedAt and the
// outage start, which carry the monotonic reading in production), growing
// between Steps, and zero unless isolated.
func TestWatcher_StatusIsolatedFor(t *testing.T) {
	w, p, c, _ := fixture(t)

	assert.Zero(t, w.Status().IsolatedFor, "unknown: zero")

	c.Advance(2 * time.Second)
	p.set(linkwatch.Counts{}, nil)
	w.Step()
	assert.Equal(t, 2*time.Second, w.Status().IsolatedFor, "boot isolation is backdated to start")

	c.Advance(40 * time.Second)
	assert.Equal(t, 42*time.Second, w.Status().IsolatedFor, "elapsed grows between Steps")

	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)
	w.Step()
	assert.Zero(t, w.Status().IsolatedFor, "connected: zero")

	c.Advance(time.Minute)
	p.set(linkwatch.Counts{}, nil)
	w.Step()
	c.Advance(5 * time.Second)
	assert.Equal(t, 5*time.Second, w.Status().IsolatedFor, "a later outage counts from its own start")
}

func TestWatcher_ProbeErrorHoldsStateAndClock(t *testing.T) {
	w, p, c, r := fixture(t)

	p.set(linkwatch.Counts{}, nil)
	w.Step()
	require.Equal(t, linkwatch.StateIsolated, w.State())

	p.set(linkwatch.Counts{Neighbors: 5}, errors.New("batctl failed"))

	for range 30 {
		c.Advance(2 * time.Second)
		w.Step()
	}

	var s linkwatch.Snapshot

	w.Snapshot(&s)
	assert.Equal(t, int64(30), s.ProbeErrors, "every failed Step counts once")
	assert.Equal(t, linkwatch.StateIsolated, w.State())

	c.Advance(2 * time.Minute)
	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)
	w.Step()

	assert.Equal(t, 1, r.getRestored())
	assert.Equal(t, 3*time.Minute, w.Status().LastOutage)
}

func TestWatcher_UnknownNeverStartsOutage(t *testing.T) {
	w, p, c, r := fixture(t)

	p.set(linkwatch.Counts{}, errors.New("no batctl"))

	for range 300 {
		c.Advance(2 * time.Second)
		w.Step()
	}

	require.Equal(t, linkwatch.StateUnknown, w.State())
	assert.False(t, w.IsolatedNow())

	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)
	w.Step()

	assert.Equal(t, 0, r.getRestored())
	assert.Equal(t, linkwatch.StateConnected, w.State())
}

func TestWatcher_ThresholdReadLive(t *testing.T) {
	w, p, c, r := fixture(t)

	p.set(linkwatch.Counts{}, nil)
	w.Step()
	c.Advance(2 * time.Minute)

	s := *defaultSettings()
	s.RestoredAfter = time.Minute
	r.setSettings(s)

	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)
	w.Step()

	assert.Equal(t, 1, r.getRestored())
}

func TestWatcher_RestoredToneOffSilent(t *testing.T) {
	w, p, c, r := fixture(t)

	s := *defaultSettings()
	s.RestoredTone = false
	r.setSettings(s)

	p.set(linkwatch.Counts{}, nil)
	w.Step()
	c.Advance(10 * time.Minute)
	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)
	w.Step()

	assert.Equal(t, 0, r.getRestored())
	assert.Equal(t, uint32(0), w.RestoredCues())
}

func TestWatcher_DefersWhileBusyThenPlays(t *testing.T) {
	w, p, c, r := fixture(t)

	p.set(linkwatch.Counts{}, nil)
	w.Step()
	c.Advance(5 * time.Minute)

	r.setBusy(true)
	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)
	w.Step()
	assert.Equal(t, 0, r.getRestored())

	c.Advance(10 * time.Second)
	w.Step()
	assert.Equal(t, 0, r.getRestored())

	r.setBusy(false)
	w.Step()
	assert.Equal(t, 1, r.getRestored())

	w.Step()
	assert.Equal(t, 1, r.getRestored(), "cue must play once")
}

func TestWatcher_DropsAfterMaxDefer(t *testing.T) {
	w, p, c, r := fixture(t)

	p.set(linkwatch.Counts{}, nil)
	w.Step()
	c.Advance(5 * time.Minute)

	r.setBusy(true)
	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)
	w.Step()

	for range 16 {
		c.Advance(2 * time.Second)
		w.Step()
	}

	r.setBusy(false)
	w.Step()

	var s linkwatch.Snapshot

	w.Snapshot(&s)
	assert.Equal(t, 0, r.getRestored())
	assert.Equal(t, int64(1), s.RestoredDropped)
	assert.Equal(t, int64(0), s.RestoredCues)
}

// deferCue drives a five-minute outage that ends while the node is busy, so
// one restored cue is left pending at the returned clock time.
func deferCue(t *testing.T, w *linkwatch.Watcher, p *fakeProbe, c *fakeClock, r *recorder) {
	t.Helper()

	p.set(linkwatch.Counts{}, nil)
	w.Step()
	c.Advance(5 * time.Minute)

	r.setBusy(true)
	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)
	w.Step()
	require.Equal(t, linkwatch.StateConnected, w.State())
	require.Equal(t, 0, r.getRestored(), "cue deferred while busy")
}

func TestWatcher_DeferredCueDroppedWhenIsolatedAgain(t *testing.T) {
	w, p, c, r := fixture(t)
	deferCue(t, w, p, c, r)

	c.Advance(2 * time.Second)
	p.set(linkwatch.Counts{}, nil)
	w.Step()
	require.Equal(t, linkwatch.StateIsolated, w.State())

	r.setBusy(false)
	c.Advance(2 * time.Second)
	w.Step()

	var s linkwatch.Snapshot

	w.Snapshot(&s)
	assert.Equal(t, 0, r.getRestored(), "a link that dropped again must not announce restored")
	assert.Equal(t, int64(1), s.RestoredDropped)
	assert.Equal(t, int64(0), s.RestoredCues)
}

func TestWatcher_DeferredCueDroppedWhenToneTurnedOff(t *testing.T) {
	w, p, c, r := fixture(t)
	deferCue(t, w, p, c, r)

	s := *defaultSettings()
	s.RestoredTone = false
	r.setSettings(s)

	r.setBusy(false)
	c.Advance(2 * time.Second)
	w.Step()

	var snap linkwatch.Snapshot

	w.Snapshot(&snap)
	assert.Equal(t, 0, r.getRestored(), "tone turned off during the deferral")
	assert.Equal(t, int64(1), snap.RestoredDropped)
	assert.Equal(t, int64(0), snap.RestoredCues)
}

func TestWatcher_DeferredCueKeptAtExactly30s(t *testing.T) {
	tests := []struct {
		name        string
		wait        time.Duration
		wantPlayed  int
		wantDropped int64
	}{
		{name: "exactly the max deferral still plays", wait: linkwatch.RestoredMaxDefer, wantPlayed: 1},
		{name: "past the max deferral is dropped even when idle", wait: linkwatch.RestoredMaxDefer + time.Millisecond, wantDropped: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w, p, c, r := fixture(t)
			deferCue(t, w, p, c, r)

			c.Advance(tc.wait)
			r.setBusy(false)
			w.Step()

			var s linkwatch.Snapshot

			w.Snapshot(&s)
			assert.Equal(t, tc.wantPlayed, r.getRestored())
			assert.Equal(t, int64(tc.wantPlayed), s.RestoredCues)
			assert.Equal(t, tc.wantDropped, s.RestoredDropped)
		})
	}
}

func TestWatcher_IsolatedNow(t *testing.T) {
	tests := []struct {
		name          string
		rxAgo         time.Duration // 0 = never
		counts        linkwatch.Counts
		err           error
		want          bool
		wantProbes    int
		wantRefreshes int
	}{
		{name: "recent rtp overrides probe", rxAgo: 9 * time.Second, want: false, wantProbes: 0},
		{name: "rtp exactly at the peer timeout is fresh", rxAgo: linkwatch.DefaultPeerTimeout, want: false, wantProbes: 0},
		{name: "stale rtp and zero neighbours", rxAgo: 11 * time.Second, want: true, wantProbes: 1, wantRefreshes: 1},
		{name: "probe error fails open", err: errors.New("boom"), want: false, wantProbes: 1},
		{name: "one neighbour", counts: linkwatch.Counts{Neighbors: 1}, want: false, wantProbes: 1},
		{name: "zero neighbours never heard", want: true, wantProbes: 1, wantRefreshes: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, c, r := &fakeProbe{}, newFakeClock(), &recorder{}
			w := newWatcher(t, p, c, r, defaultSettings())

			if tc.rxAgo > 0 {
				r.setLastRx(c.Now().Add(-tc.rxAgo))
			}

			p.set(tc.counts, tc.err)

			assert.Equal(t, tc.want, w.IsolatedNow())
			assert.Equal(t, tc.wantProbes, p.getCalls())
			assert.Equal(t, tc.wantRefreshes, r.getRefreshes())
		})
	}
}

func TestWatcher_IsolatedNowRecoversAfterRefresh(t *testing.T) {
	w, p, _, r := fixture(t)

	p.set(linkwatch.Counts{}, nil)
	assert.True(t, w.IsolatedNow())
	assert.Equal(t, 1, r.getRefreshes())

	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)
	assert.False(t, w.IsolatedNow())
}

func TestWatcher_ProbeUsesPeerTimeout(t *testing.T) {
	w, p, _, r := fixture(t)

	p.set(linkwatch.Counts{Neighbors: 1}, nil)
	w.Step()
	assert.Equal(t, 10*time.Second, p.getLastMaxAge())

	s := *defaultSettings()
	s.PeerTimeout = 15 * time.Second
	r.setSettings(s)

	w.Step()
	assert.Equal(t, 15*time.Second, p.getLastMaxAge())

	w.IsolatedNow()
	assert.Equal(t, 15*time.Second, p.getLastMaxAge())
}

func TestWatcher_NegativePeerTimeoutUsesDefault(t *testing.T) {
	w, p, _, r := fixture(t)

	s := *defaultSettings()
	s.PeerTimeout = -time.Second
	r.setSettings(s)

	w.IsolatedNow()
	assert.Equal(t, 1, p.getCalls())
	assert.Equal(t, 10*time.Second, p.getLastMaxAge())
}

func TestWatcher_NewNilSettingsReturnsNil(t *testing.T) {
	p := &fakeProbe{}

	assert.Nil(t, linkwatch.New(zerolog.Nop(), linkwatch.Deps{Probe: p.probe}))
}

func TestWatcher_NewNilProbeReturnsNil(t *testing.T) {
	assert.Nil(t, linkwatch.New(zerolog.Nop(), linkwatch.Deps{
		Settings: func() linkwatch.Settings { return linkwatch.Settings{} },
	}))
}

func TestWatcher_NilReceiverSafe(t *testing.T) {
	var w *linkwatch.Watcher

	assert.NotPanics(t, func() {
		w.Run(context.Background())
		w.Step()
		w.NotePTTBlocked()
		assert.False(t, w.IsolatedNow())
		assert.Equal(t, linkwatch.StateUnknown, w.State())
		assert.Equal(t, linkwatch.Status{}, w.Status())
		assert.Equal(t, uint32(0), w.RestoredCues())

		s := linkwatch.Snapshot{State: "x", Transitions: 4}
		w.Snapshot(&s)
		assert.Equal(t, linkwatch.Snapshot{State: "unknown"}, s)
	})
}

func TestWatcher_RunStopsOnCancel(t *testing.T) {
	p, c, r := &fakeProbe{}, newFakeClock(), &recorder{}
	r.setSettings(*defaultSettings())
	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)

	w := linkwatch.New(zerolog.Nop(), linkwatch.Deps{
		Probe:    p.probe,
		Settings: r.getSettings,
		Now:      c.Now,
		Interval: time.Millisecond,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		w.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	require.Eventually(t, func() bool { return w.State() == linkwatch.StateConnected }, 5*time.Second, time.Millisecond)

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

func TestWatcher_StepAndSnapshotZeroAlloc(t *testing.T) {
	w, p, c, r := fixture(t)
	r.setLastRx(c.Now().Add(-time.Hour))
	p.set(linkwatch.Counts{Neighbors: 1, Reachable: 2}, nil)
	w.Step()

	var s linkwatch.Snapshot

	assert.Zero(t, testing.AllocsPerRun(100, w.Step), "Step")
	assert.Zero(t, testing.AllocsPerRun(100, func() { w.IsolatedNow() }), "IsolatedNow connected")
	assert.Zero(t, testing.AllocsPerRun(100, func() { w.Snapshot(&s) }), "Snapshot")
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = w.Status() }), "Status")

	p.set(linkwatch.Counts{}, nil)
	assert.Zero(t, testing.AllocsPerRun(100, w.Step), "Step isolated")
	assert.Zero(t, testing.AllocsPerRun(100, func() { w.IsolatedNow() }), "IsolatedNow isolated")
	assert.Zero(t, testing.AllocsPerRun(100, func() { _ = w.Status() }), "Status isolated")
}

func TestWatcher_ConcurrentAccess(t *testing.T) {
	w, p, c, _ := fixture(t)

	stop := make(chan struct{})

	var wg sync.WaitGroup

	for range 4 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			var s linkwatch.Snapshot

			for {
				select {
				case <-stop:
					return
				default:
				}

				w.IsolatedNow()
				w.Status()
				w.Snapshot(&s)
				w.NotePTTBlocked()
			}
		}()
	}

	t.Cleanup(func() {
		close(stop)
		wg.Wait()
	})

	for i := range 500 {
		if i%2 == 0 {
			p.set(linkwatch.Counts{}, nil)
		} else {
			p.set(linkwatch.Counts{Neighbors: 1, Reachable: 1}, nil)
		}

		c.Advance(time.Minute)
		w.Step()
	}

	var s linkwatch.Snapshot

	w.Snapshot(&s)
	assert.Positive(t, s.Transitions)
}

// Isolated answers the same question as IsolatedNow without asking the cache to
// refresh, for callers that ask once per audio frame.
func TestWatcher_IsolatedDoesNotRequestRefresh(t *testing.T) {
	w, p, _, r := fixture(t)

	p.set(linkwatch.Counts{}, nil)
	assert.True(t, w.Isolated())
	assert.Equal(t, 0, r.getRefreshes())

	p.set(linkwatch.Counts{Neighbors: 1}, nil)
	assert.False(t, w.Isolated())
}
