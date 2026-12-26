package roapi

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSource is a talk group on which someone never stops talking.
type fakeSource struct{ frames int }

func (s *fakeSource) Talkgroup() int { return 1 }

func (s *fakeSource) Next([]int16) FrameKind {
	s.frames++

	return FrameVoice
}

func (s *fakeSource) Discard() {}

// serve returns a loop with an activated session and source as its only talk group.
// Nothing runs: the test calls tick itself.
func serve(t *testing.T, source Source) *loop {
	t.Helper()

	l := newLoop(New(Deps{Mesh: []Source{source}, Connected: func(bool) {}, MaxTalk: time.Minute}))
	t.Cleanup(l.stop)

	s, err := l.engine.Connect(Device{Name: "dev"})
	require.NoError(t, err)
	s.Activate()
	l.follow()

	return l
}

// TestDownlink_LimitUsesTheTimeOfTheTick: a tick that is worked off late judges by
// the time at which it began.
func TestDownlink_LimitUsesTheTimeOfTheTick(t *testing.T) {
	l := serve(t, &fakeSource{})
	begin := time.Now().Add(-time.Hour) // so that the clock of the test is far past any limit

	l.downlink.asked = begin
	l.tick(begin.Add(frameInterval))
	require.NotNil(t, l.downlink.talking)

	l.tick(begin.Add(frameInterval + time.Minute - time.Millisecond))
	assert.NotNil(t, l.downlink.talking)

	l.tick(begin.Add(frameInterval + time.Minute))
	assert.Nil(t, l.downlink.talking)
	assert.EqualValues(t, 1, l.engine.counters.timeLimits.Load())
}

// TestDownlink_TickFromBeforeTheSession: Run reads the clock and then finds that a new
// session has begun, which can take long. That tick is older than the session.
func TestDownlink_TickFromBeforeTheSession(t *testing.T) {
	source := &fakeSource{}
	l := serve(t, source)
	begin := l.downlink.asked

	l.tick(begin.Add(-time.Second))
	assert.Zero(t, source.frames)

	l.tick(begin.Add(frameInterval))
	assert.Equal(t, 1, source.frames, "nothing to catch up on")
}

// TestDownlink_TickAfterTheSession: the tick was due, and then the session turned out
// to be over.
func TestDownlink_TickAfterTheSession(t *testing.T) {
	source := &fakeSource{}
	l := serve(t, source)
	l.session.Close()
	l.follow()

	l.tick(time.Now().Add(time.Second))
	assert.Zero(t, source.frames)
	assert.Zero(t, l.engine.counters.framesToDevice.Load())
}

// TestDownlink_ZeroAllocPerFrame: a talk is 50 frames a second on small boards. The
// messages are taken out again and the heartbeats answered, as a device that keeps up does.
func TestDownlink_ZeroAllocPerFrame(t *testing.T) {
	source := &fakeSource{}
	l := serve(t, source)
	now := l.downlink.asked

	assert.Zero(t, testing.AllocsPerRun(1000, func() {
		now = now.Add(frameInterval)
		l.tick(now)

		for {
			m, ok := l.session.out.pop()
			if !ok {
				break
			}

			l.beats.answer(m.HeartbeatID)
			m.Release()
		}
	}))
	assert.Equal(t, 1001, source.frames, "AllocsPerRun runs once more than asked, to warm up")
	assert.EqualValues(t, 1001, l.engine.counters.framesToDevice.Load())
}
