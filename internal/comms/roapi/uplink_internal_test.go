package roapi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUplink_ZeroAllocPerFrame: audio arrives 50 times a second on small boards.
func TestUplink_ZeroAllocPerFrame(t *testing.T) {
	yes := func() bool { return true }
	sent := 0
	l := newLoop(New(Deps{
		Speaker:   NewFrameQueue(3),
		MeshBusy:  func() bool { return false },
		CanSend:   yes,
		Claim:     yes,
		Release:   func() {},
		Connected: func(bool) {},
		Send: func([]int16) error {
			sent++

			return nil
		},
	}))

	s, err := l.engine.Connect(Device{Name: "dev"})
	require.NoError(t, err)
	s.Activate()
	l.follow()
	l.hear(delivery{session: s, message: DeviceMessage{Kind: KindTalkStart, TalkID: 1}})

	frame := delivery{session: s, message: DeviceMessage{Kind: KindAudio, TalkID: 1, PCM: make([]byte, FrameBytes)}}

	assert.Zero(t, testing.AllocsPerRun(100, func() {
		l.uplink.limit = rateLimit{} // or most of the frames would be dropped, which costs nothing
		l.hear(frame)
	}))
	assert.Equal(t, 101, sent, "AllocsPerRun runs once more than asked, to warm up")
}
