package announce

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmanet/openmanetd/internal/comms/audiopool"
)

// frameRecorder collects enqueued frames and lets a test wait for a count.
type frameRecorder struct {
	mu     sync.Mutex // protects the fields below
	frames [][]int16
	notify chan struct{}
}

func newFrameRecorder() *frameRecorder {
	return &frameRecorder{notify: make(chan struct{}, 1024)}
}

func (r *frameRecorder) enqueue(f []int16) bool {
	r.mu.Lock()
	r.frames = append(r.frames, f)
	r.mu.Unlock()

	select {
	case r.notify <- struct{}{}:
	default:
	}

	return true
}

// waitN blocks until n frames were recorded and returns the first n.
func (r *frameRecorder) waitN(t *testing.T, n int) [][]int16 {
	t.Helper()

	timeout := time.After(5 * time.Second)

	for {
		r.mu.Lock()
		if len(r.frames) >= n {
			out := append([][]int16(nil), r.frames[:n]...)
			r.mu.Unlock()

			return out
		}
		r.mu.Unlock()

		select {
		case <-r.notify:
		case <-timeout:
			t.Fatalf("timed out waiting for %d frames", n)
		}
	}
}

func newTestPlayer(t *testing.T, enqueue func([]int16) bool) *Player {
	t.Helper()

	p, err := New(zerolog.Nop(), enqueue)
	require.NoError(t, err)

	p.interval = time.Millisecond

	return p
}

func runPlayer(t *testing.T, p *Player) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() { p.Run(ctx); close(done) }()

	t.Cleanup(func() { cancel(); <-done })
}

func TestCueFrames_LengthsAndLevel(t *testing.T) {
	tests := []struct {
		cue    Cue
		frames int
	}{{CueNoPeers, 19}, {CueLinkRestored, 17}}
	for _, tt := range tests {
		f := CueFrames(tt.cue)
		require.Len(t, f, tt.frames)

		var peak int16

		for _, fr := range f {
			require.Len(t, fr, audiopool.FrameSize)

			for _, s := range fr {
				peak = max(peak, s, -s)
			}
		}

		assert.InDelta(t, 0.2*32767, float64(peak), 0.01*32767)
		assert.Zero(t, f[0][0], "first sample must start silent (no click)")

		last := f[len(f)-1]
		assert.Zero(t, last[len(last)-1], "tail must end silent")
	}
}

func TestCueFrames_UnknownIsNil(t *testing.T) { assert.Nil(t, CueFrames(Cue(99))) }

// TestCueFrames_GoldenSamples pins sample values inside and after the first
// ramp, in a later frame and in the last frame. The browser mirror
// (frontend/src/services/linkCues.js) asserts the same values within ±2 LSB,
// so a change here must be mirrored there. A phase carried across segments
// changes the last-frame value at index 0.
func TestCueFrames_GoldenSamples(t *testing.T) {
	type sample struct {
		frame, index int
		want         int16
	}

	tests := []struct {
		name    string
		samples []sample
		cue     Cue
	}{
		{name: "no peers", cue: CueNoPeers, samples: []sample{
			{0, 0, 0}, {0, 120, 1925}, {0, 239, 6105}, {0, 240, 6232},
			{0, 480, 3851}, {2, 500, 5986}, {18, 0, 6232}, {18, 959, 0},
		}},
		{name: "link restored", cue: CueLinkRestored, samples: []sample{
			{0, 0, 0}, {0, 120, 3065}, {0, 239, -3987}, {0, 240, -4333},
			{0, 480, 6501}, {2, 500, 4835}, {16, 0, 3157}, {16, 959, 0},
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := CueFrames(tt.cue)
			for _, s := range tt.samples {
				require.Greater(t, len(f), s.frame)
				assert.Equal(t, s.want, f[s.frame][s.index], "frame %d index %d", s.frame, s.index)
			}
		})
	}
}

func TestPlayer_CuePlaysAllFramesAndCounts(t *testing.T) {
	rec := newFrameRecorder()
	p := newTestPlayer(t, rec.enqueue)
	runPlayer(t, p)

	p.Cue(CueNoPeers)

	got := rec.waitN(t, 19)
	assert.Equal(t, CueFrames(CueNoPeers), got)

	var s Snapshot

	p.Snapshot(&s)
	assert.Equal(t, int64(1), s.CuePlays)
	assert.Zero(t, s.Plays, "a cue is not a clip play")
}

func TestPlayer_CueReplacesInFlightClip(t *testing.T) {
	rec := newFrameRecorder()
	p := newTestPlayer(t, rec.enqueue)
	runPlayer(t, p)

	p.Announce(1)
	rec.waitN(t, 2)
	p.Cue(CueNoPeers)

	want := CueFrames(CueNoPeers)
	// Frames already enqueued before the cue took effect are clip frames;
	// the cue's frames must appear as the contiguous tail.
	require.Eventually(t, func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()

		n := len(rec.frames)
		if n < len(want) {
			return false
		}

		return &rec.frames[n-1][0] == &want[len(want)-1][0]
	}, 5*time.Second, time.Millisecond)

	rec.mu.Lock()
	defer rec.mu.Unlock()

	tail := rec.frames[len(rec.frames)-len(want):]
	assert.Equal(t, want, tail)
}

// TestPlayer_CueZeroIsNoop pins that the zero Cue is not read as a request for
// clip 0, which would also evict a pending request from the latest-wins slot.
func TestPlayer_CueZeroIsNoop(t *testing.T) {
	p := newTestPlayer(t, func([]int16) bool { return true })

	// Run not started: the slot keeps whatever was requested.
	p.Cue(0)
	assert.Empty(t, p.req, "Cue(0) queues nothing")

	p.Announce(3)
	p.Cue(0)

	require.Len(t, p.req, 1)
	assert.Equal(t, 3, (<-p.req).clip, "Cue(0) must not replace the pending announcement")
}

func TestPlayer_UnknownCueIgnoredByRun(t *testing.T) {
	rec := newFrameRecorder()
	p := newTestPlayer(t, rec.enqueue)
	runPlayer(t, p)

	p.Cue(Cue(99))

	// Wait until Run takes it, so the next request cannot evict it first.
	require.Eventually(t, func() bool { return len(p.req) == 0 }, 5*time.Second, time.Millisecond)

	p.Cue(CueNoPeers)

	got := rec.waitN(t, 19)
	assert.Equal(t, CueFrames(CueNoPeers), got, "nothing plays for an unknown cue")

	var s Snapshot

	p.Snapshot(&s)
	assert.Equal(t, int64(1), s.CuePlays, "an unknown cue is not counted")
	assert.Zero(t, s.Plays)
}

// TestPlayer_CancelStopsInFlight pins that Cancel stops whatever is playing:
// once the frame already handed to enqueue returns, no further frame follows,
// and the player still serves the next request.
func TestPlayer_CancelStopsInFlight(t *testing.T) {
	tests := []struct {
		start func(p *Player)
		name  string
	}{
		{name: "cue", start: func(p *Player) { p.Cue(CueNoPeers) }},
		{name: "talk group clip", start: func(p *Player) { p.Announce(1) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gate := newFakeGatedEnqueue()
			p := newTestPlayer(t, gate.enqueue)
			// A tick is already due when the parked frame returns, so Run
			// must prefer the pending Cancel over the next frame.
			p.interval = time.Nanosecond

			runPlayer(t, p)
			t.Cleanup(gate.close) // runs first: unparks the player before the join

			tt.start(p)
			gate.wait(t) // the first frame is in flight
			p.Cancel()
			gate.releaseOne()
			gate.assertIdle(t)

			p.Cue(CueLinkRestored)
			assert.Equal(t, CueFrames(CueLinkRestored)[0], gate.wait(t), "the next request plays")
		})
	}
}

// TestPlayer_CancelSharesLatestWinsSlot pins that Cancel drops a request that
// has not started yet, and that a later request replaces a pending Cancel.
func TestPlayer_CancelSharesLatestWinsSlot(t *testing.T) {
	rec := newFrameRecorder()
	p := newTestPlayer(t, rec.enqueue)

	// Run not started yet: Cancel evicts the pending cue.
	p.Cue(CueNoPeers)
	p.Cancel()
	runPlayer(t, p)
	require.Eventually(t, func() bool { return len(p.req) == 0 }, 5*time.Second, time.Millisecond)

	p.Cue(CueLinkRestored)
	assert.Equal(t, CueFrames(CueLinkRestored)[0], rec.waitN(t, 1)[0], "the canceled cue never played")

	var s Snapshot

	p.Snapshot(&s)
	assert.Equal(t, int64(1), s.CuePlays)
	assert.Zero(t, s.FrameDrops)
}

// TestPlayer_UnplayableRequestKeepsPendingCancel pins that a request with
// nothing to play does not take the slot from a Cancel Run has not read yet,
// which would leave the canceled playback running.
func TestPlayer_UnplayableRequestKeepsPendingCancel(t *testing.T) {
	tests := []struct {
		request func(p *Player)
		name    string
	}{
		{name: "unknown cue", request: func(p *Player) { p.Cue(Cue(99)) }},
		{name: "channel without a clip", request: func(p *Player) { p.Announce(31) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gate := newFakeGatedEnqueue()
			p := newTestPlayer(t, gate.enqueue)
			p.interval = time.Nanosecond

			runPlayer(t, p)
			t.Cleanup(gate.close) // runs first: unparks the player before the join

			p.Cue(CueNoPeers)
			gate.wait(t) // the first frame is in flight
			p.Cancel()
			tt.request(p)
			gate.releaseOne()
			gate.assertIdle(t)
		})
	}
}

func TestPlayer_CueNilSafe(t *testing.T) {
	var p *Player

	assert.NotPanics(t, func() { p.Cue(CueNoPeers) })
	assert.NotPanics(t, p.Cancel)
}
