package roapi

import (
	"encoding/binary"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// popAll empties the queue.
func popAll(o *outbox) []NodeMessage {
	var got []NodeMessage

	for {
		m, ok := o.pop()
		if !ok {
			return got
		}

		got = append(got, m)
	}
}

// TestOutbox_KeepsTheNewestAudio: a slow reader loses old audio and nothing else,
// and the order stays.
func TestOutbox_KeepsTheNewestAudio(t *testing.T) {
	o := newOutbox()
	dropped := 0

	require.True(t, o.push(NodeMessage{Kind: KindTalkStart, TalkID: 1}))

	for i := range 50 {
		var pcm [FrameSamples]int16

		pcm[0], pcm[FrameSamples-1] = int16(i), -2

		if o.pushAudio(1, uint32(i), &pcm) {
			dropped++
		}
	}

	require.True(t, o.push(NodeMessage{Kind: KindTalkEnd, TalkID: 1}))
	assert.Equal(t, 40, dropped)

	got := popAll(o)
	require.Len(t, got, QueueFrames+2)
	assert.Equal(t, KindTalkStart, got[0].Kind)
	assert.Equal(t, KindTalkEnd, got[QueueFrames+1].Kind)

	for i, m := range got[1 : QueueFrames+1] {
		assert.Equal(t, KindAudio, m.Kind)
		assert.EqualValues(t, 1, m.TalkID)
		assert.EqualValues(t, 40+i, m.Sequence)
		require.Len(t, m.PCM, FrameBytes)
		assert.EqualValues(t, 40+i, binary.LittleEndian.Uint16(m.PCM))
		assert.Equal(t, []byte{0xfe, 0xff}, m.PCM[FrameBytes-2:], "little-endian, signed")
		m.Release()
	}
}

// TestOutbox_LimitsOtherMessages: audio does not use up the room for the rest.
func TestOutbox_LimitsOtherMessages(t *testing.T) {
	o := newOutbox()

	var pcm [FrameSamples]int16

	for range QueueFrames {
		require.False(t, o.pushAudio(1, 0, &pcm))
	}

	for range maxControls {
		require.True(t, o.push(NodeMessage{Kind: KindTalkResult}))
	}

	assert.False(t, o.push(NodeMessage{Kind: KindTalkResult}))
	assert.True(t, o.pushAudio(1, 0, &pcm), "audio replaces the oldest audio")

	for range QueueFrames + 1 {
		_, ok := o.pop()
		require.True(t, ok)
	}

	assert.True(t, o.push(NodeMessage{Kind: KindTalkResult}), "reading makes room again")
	assert.Len(t, popAll(o), maxControls)
}

// TestOutbox_QuietFor: both queueing and handing out a message restart the wait
// for the next heartbeat.
func TestOutbox_QuietFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := newOutbox()

		time.Sleep(3 * time.Second)
		assert.Equal(t, 3*time.Second, o.quietFor())

		o.push(NodeMessage{Kind: KindTalkEnd})
		assert.Zero(t, o.quietFor())

		time.Sleep(time.Second)
		assert.Equal(t, time.Second, o.quietFor())

		_, ok := o.pop()
		require.True(t, ok)
		assert.Zero(t, o.quietFor())

		time.Sleep(time.Second)

		_, ok = o.pop()
		require.False(t, ok)
		assert.Equal(t, time.Second, o.quietFor(), "an empty queue hands nothing out")
	})
}
