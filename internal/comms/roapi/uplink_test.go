package roapi_test

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// What the node answers to a device's talk.

func granted(id uint32) roapi.NodeMessage {
	return roapi.NodeMessage{Kind: roapi.KindTalkResult, TalkID: id, Granted: true}
}

func refused(id uint32, why roapi.Reason) roapi.NodeMessage {
	return roapi.NodeMessage{Kind: roapi.KindTalkResult, TalkID: id, Reason: why}
}

func stopped(id uint32, why roapi.Reason) roapi.NodeMessage {
	return roapi.NodeMessage{Kind: roapi.KindTalkStopped, TalkID: id, Reason: why}
}

func TestUplink_GrantedTalk(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 50)
		assert.True(t, n.deviceTransmits())
		assert.Equal(t, roapi.TalkerDevice, e.Status().Talker)
		d.talkEnd(1)
		got := d.take()
		require.Len(t, got, 1)
		assert.Equal(t, roapi.KindTalkResult, got[0].Kind)
		assert.True(t, got[0].Granted)
		assert.Equal(t, 50, n.sentFrames())
		assert.Equal(t, 50, n.speakerFrames())
		assert.False(t, n.deviceTransmits())

		assert.Equal(t, granted(1), got[0])
		assert.Equal(t, each(1), n.talkTotals())
		assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)
		assert.EqualValues(t, 1, snapshot(e).DeviceTalks)
		assert.EqualValues(t, 50, snapshot(e).FramesFromDevice)
	})
}

func TestUplink_AudioRightAfterStart(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		d.burst(1, 5, roapi.FrameBytes)
		synctest.Wait()

		assert.Equal(t, 5, n.sentFrames())
	})
}

func TestUplink_AudioContent(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		pcm := make([]byte, roapi.FrameBytes)
		copy(pcm, []byte{0x34, 0x12, 0xfe, 0xff})
		copy(pcm[roapi.FrameBytes-2:], []byte{0x00, 0x80})

		want := make([]int16, roapi.FrameSamples)
		want[0], want[1], want[roapi.FrameSamples-1] = 0x1234, -2, -32768

		d := dial(t, e)
		d.talkStart(1)
		d.deliver(roapi.DeviceMessage{Kind: roapi.KindAudio, TalkID: 1, PCM: pcm})
		synctest.Wait()

		sent, spoken := n.lastFrames()
		assert.Equal(t, want, sent)
		assert.Equal(t, want, spoken)
	})
}

func TestUplink_Busy(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		n.setBusy(true)

		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 10)

		assert.Equal(t, []roapi.NodeMessage{refused(1, roapi.ReasonBusy)}, d.answers())
		assert.Zero(t, n.claimAttempts())
		assert.Zero(t, n.sentFrames())
		assert.Zero(t, n.speakerFrames())
		assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)
		assert.EqualValues(t, 1, snapshot(e).RefusedBusy)
		assert.EqualValues(t, 10, snapshot(e).DroppedNotGranted)
		assert.EqualValues(t, 10, snapshot(e).FramesFromDevice)
		assert.Zero(t, snapshot(e).DeviceTalks)

		n.setBusy(false)
		d.talkStart(2)
		assert.Equal(t, []roapi.NodeMessage{granted(2)}, d.answers())
	})
}

func TestUplink_HeadsetTalking(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		n.setHeadsetTransmits(true)

		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 5)
		d.talkEnd(1)

		assert.Equal(t, []roapi.NodeMessage{refused(1, roapi.ReasonBusy)}, d.answers())
		assert.True(t, n.headsetTransmits())
		assert.Equal(t, each(0), n.talkTotals())
		assert.EqualValues(t, 1, snapshot(e).RefusedBusy)
	})
}

func TestUplink_NotPermitted(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		n.setCanSend(false)
		n.setBusy(true) // not the reason that counts: it would pass, the other does not

		d := dial(t, e)
		d.talkStart(1)

		assert.Equal(t, []roapi.NodeMessage{refused(1, roapi.ReasonNotPermitted)}, d.answers())
		assert.Zero(t, n.claimAttempts())
		assert.EqualValues(t, 1, snapshot(e).RefusedNotPermitted)
		assert.Zero(t, snapshot(e).RefusedBusy)
	})
}

// TestUplink_GoesOnOnceGranted: a busy mesh refuses a new talk, but does not end this one.
func TestUplink_GoesOnOnceGranted(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 5)

		n.setBusy(true)
		d.audio(1, 50)
		d.talkStart(2)
		d.audio(2, 50)

		assert.Equal(t, []roapi.NodeMessage{granted(1), granted(2)}, d.answers())
		assert.True(t, n.deviceTransmits())
		assert.Equal(t, 105, n.sentFrames())
	})
}

// TestUplink_SendingTurnedOff: from now on nobody hears the device, and it learns that
// with the next tick.
func TestUplink_SendingTurnedOff(t *testing.T) {
	t.Run("just before a tick", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			d := dial(t, e).between()
			d.talkStart(1)
			d.audio(1, 5)
			time.Sleep(9 * time.Millisecond)

			n.setCanSend(false)
			synctest.Wait()
			assert.True(t, n.deviceTransmits())
			assert.Equal(t, []roapi.NodeMessage{granted(1)}, d.answers())

			time.Sleep(time.Millisecond)
			assert.Equal(t, []roapi.NodeMessage{stopped(1, roapi.ReasonNotPermitted)}, d.answers())
			assert.False(t, n.deviceTransmits())
			assert.Equal(t, each(1), n.talkTotals())
			assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)
			assert.Zero(t, snapshot(e).RefusedNotPermitted, "nothing was refused")

			d.talkStart(2)
			assert.Equal(t, []roapi.NodeMessage{refused(2, roapi.ReasonNotPermitted)}, d.answers())

			n.setCanSend(true)
			d.audio(1, 1)
			assert.Equal(t, 5, n.sentFrames(), "the stopped talk stays stopped")

			d.talkStart(3) // no TalkEnd in between
			assert.Equal(t, []roapi.NodeMessage{granted(3)}, d.answers())
		})
	})

	t.Run("just after a tick", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			d := dial(t, e).between()
			d.talkStart(1)
			d.audio(1, 5)
			time.Sleep(11 * time.Millisecond)

			n.setCanSend(false)
			time.Sleep(18 * time.Millisecond)
			synctest.Wait()
			assert.True(t, n.deviceTransmits(), "18 ms")

			time.Sleep(time.Millisecond)
			assert.Equal(t, []roapi.NodeMessage{granted(1), stopped(1, roapi.ReasonNotPermitted)}, d.answers())
		})
	})

	// The time limit also blocks the next talk, so nothing may hide it. That the audio
	// stopped is the lesser reason: the device cannot help the other one.
	for name, tc := range map[string]struct {
		talk func(d *fakeDevice) // ends 10 ms before the tick that finds both
		want roapi.Reason
	}{
		"at the time limit":    {talk: func(d *fakeDevice) { d.audio(1, 3000) }, want: roapi.ReasonTimeLimit},
		"when the audio stops": {talk: func(*fakeDevice) { time.Sleep(500 * time.Millisecond) }, want: roapi.ReasonNotPermitted},
	} {
		t.Run(name, func(t *testing.T) {
			runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
				d := dial(t, e).between()
				d.talkStart(1)
				tc.talk(d)
				synctest.Wait()
				require.True(t, n.deviceTransmits())

				n.setCanSend(false)
				time.Sleep(tick)
				assert.Equal(t, []roapi.NodeMessage{granted(1), stopped(1, tc.want)}, d.answers())
			})
		})
	}
}

func TestUplink_AudioStops(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 10) // returns 20 ms after the last frame

		time.Sleep(470 * time.Millisecond)
		assert.True(t, n.deviceTransmits(), "490 ms without audio")
		assert.Equal(t, []roapi.NodeMessage{granted(1)}, d.answers())

		time.Sleep(20 * time.Millisecond)
		assert.Equal(t, []roapi.NodeMessage{stopped(1, roapi.ReasonAudioStopped)}, d.answers())
		assert.False(t, n.deviceTransmits())
		assert.Equal(t, each(1), n.talkTotals())
		assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)
		assert.Zero(t, snapshot(e).TimeLimits)

		d.audio(1, 1)
		assert.Equal(t, 10, n.sentFrames(), "the stopped talk stays stopped")

		d.talkStart(2) // no TalkEnd in between
		assert.Equal(t, []roapi.NodeMessage{granted(2)}, d.answers())

		time.Sleep(520 * time.Millisecond)
		assert.Equal(t, []roapi.NodeMessage{stopped(2, roapi.ReasonAudioStopped)}, d.answers(), "no audio at all")
	})
}

// TestUplink_WhatCountsAsAudio: in each case the talk is granted at 0 ms and must
// have gone on or stopped by the given time.
func TestUplink_WhatCountsAsAudio(t *testing.T) {
	tests := map[string]struct {
		send func(d *fakeDevice) // takes 400 ms
		goes bool                // whether the talk is still on at 700 ms
	}{
		"nothing":     {send: func(*fakeDevice) { time.Sleep(400 * time.Millisecond) }},
		"good frames": {send: func(d *fakeDevice) { d.audio(1, 20) }, goes: true},
		"frames of a wrong size": {send: func(d *fakeDevice) {
			for range 20 {
				d.frame(1, roapi.FrameBytes-1)
				time.Sleep(20 * time.Millisecond)
			}
		}},
		"frames of another talk": {send: func(d *fakeDevice) { d.audio(7, 20) }},
		"heartbeats": {send: func(d *fakeDevice) {
			d.heartbeat()
			time.Sleep(400 * time.Millisecond)
			d.heartbeat()
		}},
		"a new start": {send: func(d *fakeDevice) {
			time.Sleep(400 * time.Millisecond)
			d.talkStart(2)
		}},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
				d := dial(t, e)
				d.talkStart(1)
				tc.send(d)
				time.Sleep(300 * time.Millisecond)
				synctest.Wait()

				assert.Equal(t, tc.goes, n.deviceTransmits())
			})
		})
	}
}

// TestUplink_RateLimitedAudioCounts: the device is talking, only too fast.
func TestUplink_RateLimitedAudioCounts(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		d.burst(1, 25, roapi.FrameBytes)

		time.Sleep(10 * time.Millisecond)
		d.frame(1, roapi.FrameBytes)
		synctest.Wait()
		require.EqualValues(t, 1, snapshot(e).DroppedRate)

		time.Sleep(495 * time.Millisecond)
		assert.True(t, n.deviceTransmits(), "505 ms after the last good frame, 495 ms after the dropped one")

		time.Sleep(20 * time.Millisecond)
		synctest.Wait()
		assert.False(t, n.deviceTransmits())
	})
}

// TestUplink_StallIsNotSilence: carrying one frame takes more than 500 ms while the
// device keeps talking. Afterwards the engine may look at the clock or at the waiting
// audio first, and the frame itself may have been one that it took before it looked
// at the clock, hence the rounds.
func TestUplink_StallIsNotSilence(t *testing.T) {
	for name, before := range map[string]int{"first frame": 0, "in the middle of the talk": 5} {
		t.Run(name, func(t *testing.T) {
			for range 50 {
				runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
					d := dial(t, e)
					d.talkStart(1)
					d.audio(1, before)
					n.stallSend(600 * time.Millisecond)
					d.audio(1, 40)

					assert.Equal(t, []roapi.NodeMessage{granted(1)}, d.answers())
					assert.True(t, n.deviceTransmits())
				})
			}
		})
	}
}

func TestUplink_TimeLimit(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 2999)
		assert.Equal(t, []roapi.NodeMessage{granted(1)}, d.answers())
		assert.True(t, n.deviceTransmits(), "59.98 s")
		assert.Equal(t, 2999, n.sentFrames(), "50 frames a second never hit the rate limit")

		d.audio(1, 1)
		assert.Equal(t, []roapi.NodeMessage{stopped(1, roapi.ReasonTimeLimit)}, d.answers())
		assert.False(t, n.deviceTransmits(), "60 s")
		assert.Equal(t, each(1), n.talkTotals())
		assert.EqualValues(t, 1, snapshot(e).TimeLimits)

		sent := n.sentFrames()

		d.audio(1, 5)
		d.talkStart(2)
		d.audio(2, 5)
		assert.Equal(t, []roapi.NodeMessage{refused(2, roapi.ReasonTimeLimit)}, d.answers())

		d.idle(10 * time.Second)
		n.setCanSend(false) // the time limit is what the device must hear about first
		d.talkStart(3)
		assert.Equal(t, []roapi.NodeMessage{refused(3, roapi.ReasonTimeLimit)}, d.answers())
		assert.Equal(t, sent, n.sentFrames())
		assert.EqualValues(t, 2, snapshot(e).RefusedTimeLimit)

		n.setCanSend(true)
		d.talkEnd(99) // which talk it names does not matter: the radio went quiet
		d.talkStart(4)
		assert.Equal(t, []roapi.NodeMessage{granted(4)}, d.answers())
		assert.EqualValues(t, 2, snapshot(e).DeviceTalks)
	})
}

func TestUplink_TimeLimitLiftedByReconnect(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, _ *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 3001)
		require.Equal(t, []roapi.NodeMessage{granted(1), stopped(1, roapi.ReasonTimeLimit)}, d.answers())
		d.session.Close()

		d = dial(t, e)
		d.talkStart(1)
		assert.Equal(t, []roapi.NodeMessage{granted(1)}, d.answers())
	})
}

func TestUplink_RestartDoesNotExtendLimit(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)

		for id := uint32(1); id <= 5; id++ {
			d.talkStart(id)
			d.audio(id, 500)
			assert.Equal(t, []roapi.NodeMessage{granted(id)}, d.answers())
		}

		d.talkStart(6)
		d.audio(6, 499)
		assert.Equal(t, []roapi.NodeMessage{granted(6)}, d.answers(), "59.98 s after the first start")

		d.audio(6, 2)
		assert.Equal(t, []roapi.NodeMessage{stopped(6, roapi.ReasonTimeLimit)}, d.answers(), "60.02 s")
		assert.Equal(t, each(1), n.talkTotals(), "one transmission from beginning to end")
		assert.EqualValues(t, 1, snapshot(e).DeviceTalks)
	})
}

// TestUplink_RestartChangesTheID: from then on only the new id belongs to the talk.
func TestUplink_RestartChangesTheID(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 5)
		d.talkStart(2)
		d.audio(1, 3)
		d.audio(2, 4)
		d.talkEnd(1)
		assert.Equal(t, []roapi.NodeMessage{granted(1), granted(2)}, d.answers())
		assert.True(t, n.deviceTransmits(), "the end of the old id leaves the talk alone")
		assert.Equal(t, 9, n.sentFrames())
		assert.EqualValues(t, 3, snapshot(e).DroppedNotGranted)

		d.talkEnd(2)
		assert.Empty(t, d.answers())
		assert.False(t, n.deviceTransmits())
	})
}

func TestUplink_RateLimit(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		d.burst(1, 100, roapi.FrameBytes)
		synctest.Wait()
		assert.Equal(t, 25, n.sentFrames())
		assert.Equal(t, 25, n.speakerFrames())
		assert.EqualValues(t, 75, snapshot(e).DroppedRate)
		assert.EqualValues(t, 100, snapshot(e).FramesFromDevice)

		time.Sleep(time.Second) // which ends talk 1 as well, for want of audio
		d.talkStart(2)
		d.burst(2, 25, roapi.FrameBytes)
		synctest.Wait()
		assert.Equal(t, 50, n.sentFrames())
		assert.EqualValues(t, 75, snapshot(e).DroppedRate)

		d.talkEnd(2)
		d.talkStart(3)
		d.burst(3, 1, roapi.FrameBytes)
		synctest.Wait()
		assert.Equal(t, 50, n.sentFrames(), "a new talk brings no new allowance")
		assert.EqualValues(t, 76, snapshot(e).DroppedRate)

		time.Sleep(100 * time.Millisecond)
		d.burst(3, 6, roapi.FrameBytes)
		synctest.Wait()
		assert.Equal(t, 55, n.sentFrames(), "100 ms are worth 5 frames")
		assert.EqualValues(t, 77, snapshot(e).DroppedRate)
	})
}

func TestUplink_BadFrameSize(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)

		for _, size := range []int{0, roapi.FrameBytes - 1, roapi.FrameBytes + 1} {
			d.frame(1, size)
		}

		assert.False(t, ended(d.session))
		assert.Zero(t, n.sentFrames())
		assert.Zero(t, n.speakerFrames())
		assert.EqualValues(t, 3, snapshot(e).DroppedSize)
		assert.EqualValues(t, 3, snapshot(e).FramesFromDevice)

		d.burst(1, 25, roapi.FrameBytes)
		synctest.Wait()
		assert.Equal(t, 25, n.sentFrames(), "they did not count for the rate limit")
	})
}

func TestUplink_EncodeError(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		n.failSend(errors.New("encoder broke"))
		d.audio(1, 40)
		assert.EqualValues(t, 40, snapshot(e).EncodeErrors)
		assert.Equal(t, 40, n.speakerFrames(), "the headset does not depend on the mesh")

		n.failSend(nil)
		d.audio(1, 2)
		assert.Equal(t, 2, n.sentFrames())
		assert.EqualValues(t, 40, snapshot(e).EncodeErrors)
		assert.Equal(t, []roapi.NodeMessage{granted(1)}, d.answers(), "the talk goes on")
	})
}

func TestUplink_SpeakerFull(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		n.fillSpeaker()

		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 20)

		assert.EqualValues(t, 20, snapshot(e).DroppedHeadset)
		assert.Equal(t, 20, n.sentFrames())
	})
}

// TestUplink_WithoutHeadset: a gateway may have no sound card at all.
func TestUplink_WithoutHeadset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode()
		deps := n.deps()
		deps.Headset = nil
		deps.Speaker = nil
		e := roapi.New(deps)
		n.start(t, e)

		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 20)
		d.talkEnd(1)
		assert.Equal(t, []roapi.NodeMessage{granted(1)}, d.answers())
		assert.Equal(t, 20, n.sentFrames())
		assert.Zero(t, snapshot(e).DroppedHeadset)
		assert.Equal(t, talkTotals{claimed: 1, released: 1}, n.talkTotals())
	})
}

// TestUplink_KindsThatAreNoTalk: they are no request to transmit and get no answer.
func TestUplink_KindsThatAreNoTalk(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)

		for _, kind := range []roapi.Kind{0, roapi.KindHeartbeat, roapi.KindTalkResult, roapi.KindTalkStopped, 200} {
			d.deliver(roapi.DeviceMessage{Kind: kind, TalkID: 1, PCM: make([]byte, roapi.FrameBytes)})
		}

		assert.Empty(t, d.take())
		assert.False(t, ended(d.session))
		assert.Zero(t, n.claimAttempts())
		assert.Zero(t, snapshot(e).FramesFromDevice)
	})
}

func TestUplink_SessionLost(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 5)
		require.True(t, n.deviceTransmits())

		d.session.Close()
		time.Sleep(20 * time.Millisecond)
		assert.False(t, n.deviceTransmits())
		assert.Equal(t, each(1), n.talkTotals())
	})
}

func TestUplink_EngineStops(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e)
		d.talkStart(1)
		d.audio(1, 5)
		require.True(t, n.deviceTransmits())

		n.stop()
		assert.False(t, n.deviceTransmits())
		assert.Equal(t, each(1), n.talkTotals())
	})
}

func TestUplink_NewDeviceAfterCrash(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		old := dial(t, e)
		old.talkStart(1)
		old.audio(1, 1500)
		require.True(t, n.deviceTransmits())
		old.session.Close()

		d := dial(t, e)
		assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)

		d.talkStart(1)
		d.audio(1, 2999)
		assert.Equal(t, []roapi.NodeMessage{granted(1)}, d.answers())
		assert.True(t, n.deviceTransmits(), "59.98 s, however long the old talk was")
		assert.Equal(t, talkTotals{claimed: 2, released: 1, finished: 1}, n.talkTotals())

		d.audio(1, 2)
		assert.Equal(t, []roapi.NodeMessage{stopped(1, roapi.ReasonTimeLimit)}, d.answers())
	})
}
