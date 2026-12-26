package roapi_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tick is how often the engine takes a frame from each source.
const tick = 20 * time.Millisecond

// heard tells what the device got since the last call, one line for each message but
// with the frames of one run of audio in one line:
//
//	start 1 group 2
//	audio 1 from 2: 0-49
//	end 1
//
// "from" is the number that a fakeSource puts in all samples of a frame. Heartbeats
// are left out.
func (d *fakeDevice) heard() []string {
	d.t.Helper()

	lines := []string{}
	run, first, last := "", uint32(0), uint32(0) // the run of audio in the newest line

	for _, m := range d.answers() {
		if m.Kind != roapi.KindAudio {
			lines, run = append(lines, line(m)), ""

			continue
		}

		if who := fmt.Sprintf("audio %d from %d", m.TalkID, d.sampleOf(m)); who != run || m.Sequence != last+1 {
			lines, run, first = append(lines, ""), who, m.Sequence
		}

		last = m.Sequence
		lines[len(lines)-1] = fmt.Sprintf("%s: %d-%d", run, first, last)
	}

	return lines
}

// line describes any message but audio. One that says more than its kind should is
// printed in full, and then matches nothing that a test expects.
func line(m roapi.NodeMessage) string {
	var (
		text string
		want roapi.NodeMessage
	)

	switch {
	case m.Kind == roapi.KindTalkStart:
		text = fmt.Sprintf("start %d group %d", m.TalkID, m.Talkgroup)
		want = roapi.NodeMessage{Kind: roapi.KindTalkStart, TalkID: m.TalkID, Talkgroup: m.Talkgroup}
	case m.Kind == roapi.KindTalkEnd:
		text = fmt.Sprintf("end %d", m.TalkID)
		want = roapi.NodeMessage{Kind: roapi.KindTalkEnd, TalkID: m.TalkID, Reason: m.Reason}
	case m.Kind == roapi.KindTalkResult && m.Granted:
		text, want = fmt.Sprintf("granted %d", m.TalkID), granted(m.TalkID)
	case m.Kind == roapi.KindTalkResult:
		text, want = fmt.Sprintf("refused %d", m.TalkID), refused(m.TalkID, m.Reason)
	}

	if text == "" || !assert.ObjectsAreEqual(want, m) {
		return fmt.Sprintf("%+v", m)
	}

	switch m.Reason {
	case roapi.ReasonNone:
		return text
	case roapi.ReasonBusy:
		return text + " busy"
	case roapi.ReasonTimeLimit:
		return text + " time limit"
	default:
		return fmt.Sprintf("%s reason %d", text, m.Reason)
	}
}

// sampleOf returns the value of every sample of a frame, which must have the right
// size and hold one value throughout.
func (d *fakeDevice) sampleOf(m roapi.NodeMessage) int16 {
	d.t.Helper()
	require.Len(d.t, m.PCM, roapi.FrameBytes)

	require.True(d.t, bytes.Equal(m.PCM, bytes.Repeat(m.PCM[:2], roapi.FrameSamples)), "one value throughout")

	return int16(binary.LittleEndian.Uint16(m.PCM))
}

func TestDownlink_Talk(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		carriesTalks(t, e, n.mesh[1], 2, roapi.TalkerMesh)

		assert.EqualValues(t, 2, snapshot(e).MeshTalks)
		assert.Zero(t, snapshot(e).HeadsetTalks)
	})
}

func TestDownlink_Headset(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		carriesTalks(t, e, n.headset, headsetGroup, roapi.TalkerHeadset)

		assert.EqualValues(t, 2, snapshot(e).HeadsetTalks)
		assert.Zero(t, snapshot(e).MeshTalks)
	})
}

// carriesTalks lets source talk twice and checks everything that the device gets.
func carriesTalks(t *testing.T, e *roapi.Engine, source *fakeSource, group int, talker roapi.Talker) {
	t.Helper()

	d := dial(t, e).between()
	d.live(time.Second, source)
	assert.Equal(t, talker, e.Status().Talker)

	time.Sleep(180 * time.Millisecond)

	got := d.take()
	require.Len(t, got, 51, "190 ms after the last voice the talk is still on")
	assert.Equal(t, roapi.NodeMessage{Kind: roapi.KindTalkStart, TalkID: 1, Talkgroup: group}, got[0])

	for i, m := range got[1:] {
		require.Len(t, m.PCM, 1920)
		assert.EqualValues(t, group, d.sampleOf(m))

		m.PCM = nil
		assert.Equal(t, roapi.NodeMessage{Kind: roapi.KindAudio, TalkID: 1, Sequence: uint32(i)}, m)
	}

	assert.Equal(t, talker, e.Status().Talker)

	time.Sleep(tick)
	assert.Equal(t, []roapi.NodeMessage{{Kind: roapi.KindTalkEnd, TalkID: 1, Reason: roapi.ReasonNone}}, d.take())
	assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)

	time.Sleep(time.Second)
	assert.Empty(t, d.take(), "one TalkEnd is enough")

	d.live(100*time.Millisecond, source)
	assert.Equal(t, []string{
		fmt.Sprintf("start 2 group %d", group), fmt.Sprintf("audio 2 from %d: 0-4", group),
	}, d.heard())
	assert.EqualValues(t, 55, snapshot(e).FramesToDevice)
	assert.Zero(t, snapshot(e).DroppedQueueFull)
	assert.Zero(t, snapshot(e).TimeLimits)
}

// TestDownlink_ShortPause: up to 180 ms without voice are part of the talk. Nothing is
// sent for them, and the numbers go on.
func TestDownlink_ShortPause(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()

		for range 3 {
			d.live(100*time.Millisecond, n.mesh[0])
			time.Sleep(180 * time.Millisecond)
		}

		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 0-14"}, d.heard())
	})
}

// TestDownlink_HeartbeatInATalk: the talk opens in the tick in which a heartbeat is due,
// 5 s after the activation, and that one and the next come all the same.
// TestSession_NodeHeartbeat has it without the talk.
func TestDownlink_HeartbeatInATalk(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()

		kinds := func() (all []roapi.Kind) {
			for _, m := range d.take() {
				all = append(all, m.Kind)
			}

			return all
		}

		time.Sleep(4980 * time.Millisecond)
		require.Empty(t, d.take())

		d.live(tick, n.mesh[0])
		assert.Equal(t, []roapi.Kind{roapi.KindTalkStart, roapi.KindAudio, roapi.KindHeartbeat}, kinds())

		d.live(4980*time.Millisecond, n.mesh[0])
		assert.NotContains(t, kinds(), roapi.KindHeartbeat)

		d.live(tick, n.mesh[0])
		assert.Equal(t, []roapi.Kind{roapi.KindAudio, roapi.KindHeartbeat}, kinds())
	})
}

func TestDownlink_HeadsetReplacesMesh(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(200*time.Millisecond, n.mesh[1])
		require.Equal(t, []string{"start 1 group 2", "audio 1 from 2: 0-9"}, d.heard())
		assert.Equal(t, 1, n.mesh[1].discards())

		d.live(200*time.Millisecond, n.mesh[1], n.headset)
		assert.Equal(t, []string{"end 1", "start 2 group 3", "audio 2 from 3: 0-9"}, d.heard())
		assert.Equal(t, roapi.TalkerHeadset, e.Status().Talker)
		assert.Equal(t, 1, n.mesh[1].discards(), "its talk goes on")
		assert.Zero(t, n.mesh[1].waiting(), "muted, but nothing old collects in it")

		d.live(time.Second, n.mesh[1])
		assert.Equal(t, []string{"end 2"}, d.heard(), "group 2 was cut off and does not come back in mid-sentence")

		time.Sleep(180 * time.Millisecond)
		d.live(100*time.Millisecond, n.mesh[1])
		assert.Empty(t, d.heard(), "180 ms are not quiet enough")
		assert.Equal(t, 1, n.mesh[1].discards())

		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, 2, n.mesh[1].discards(), "now it is over")
		d.live(100*time.Millisecond, n.mesh[1])
		assert.Equal(t, []string{"start 3 group 2", "audio 3 from 2: 0-4"}, d.heard())

		got := snapshot(e)
		assert.EqualValues(t, 2, got.MeshTalks)
		assert.EqualValues(t, 1, got.HeadsetTalks)
		assert.Zero(t, got.TimeLimits)
	})
}

// TestDownlink_MuteEndsDuringAnotherTalk: the group that was cut off goes quiet while the
// headset still talks, and may then open the next talk at once.
func TestDownlink_MuteEndsDuringAnotherTalk(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(100*time.Millisecond, n.mesh[1])
		d.live(200*time.Millisecond, n.headset)
		require.Equal(t, []string{
			"start 1 group 2", "audio 1 from 2: 0-4", "end 1", "start 2 group 3", "audio 2 from 3: 0-9",
		}, d.heard())

		// The headset's last voice was 10 ms ago. Its talk ends in the tenth tick from
		// here, and group 2, asked after it, is heard from that one on.
		d.live(400*time.Millisecond, n.mesh[1])
		assert.Equal(t, []string{"end 2", "start 3 group 2", "audio 3 from 2: 0-10"}, d.heard())
	})
}

// TestDownlink_QuietBeforeTheCutCounts: the group has stopped talking 100 ms before the
// headset takes over, so its talk is over 100 ms after that.
func TestDownlink_QuietBeforeTheCutCounts(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(100*time.Millisecond, n.mesh[1])
		time.Sleep(100 * time.Millisecond)
		d.live(80*time.Millisecond, n.headset)
		assert.Equal(t, []string{
			"start 1 group 2", "audio 1 from 2: 0-4", "end 1", "start 2 group 3", "audio 2 from 3: 0-3",
		}, d.heard())
		assert.Equal(t, 1, n.mesh[1].discards())

		d.live(tick, n.headset)
		assert.Equal(t, 2, n.mesh[1].discards())
	})
}

func TestDownlink_MeshNeverReplacesHeadset(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(200*time.Millisecond, n.headset)
		d.live(time.Second, n.headset, n.mesh[0])
		assert.Equal(t, []string{"start 1 group 3", "audio 1 from 3: 0-59"}, d.heard())
		assert.Zero(t, n.mesh[0].waiting())

		// It only waited, so it is not muted.
		d.live(400*time.Millisecond, n.mesh[0])
		assert.Equal(t, []string{"end 1", "start 2 group 1", "audio 2 from 1: 0-10"}, d.heard())
	})
}

func TestDownlink_ConcealedDoesNotOpenATalk(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()

		for _, s := range []*fakeSource{n.headset, n.mesh[0], n.mesh[1]} {
			s.say(roapi.FrameConcealed, 20)
		}

		time.Sleep(time.Second)
		assert.Empty(t, d.take())
		assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)
		assert.Zero(t, snapshot(e).FramesToDevice)

		for _, s := range []*fakeSource{n.headset, n.mesh[0], n.mesh[1]} {
			assert.Zero(t, s.waiting(), "each was asked all the time")
		}

		d.live(tick, n.mesh[0])
		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 0-0"}, d.heard(), "voice does")
	})
}

func TestDownlink_ConcealedIsForwardedMidTalk(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()

		n.mesh[0].say(roapi.FrameVoice, 1)
		n.mesh[0].say(roapi.FrameConcealed, 1)
		n.mesh[0].say(roapi.FrameVoice, 1)

		time.Sleep(3 * tick)
		assert.Equal(t, []string{
			"start 1 group 1", "audio 1 from 1: 0-0", "audio 1 from -1: 1-1", "audio 1 from 1: 2-2",
		}, d.heard())
		assert.EqualValues(t, 3, snapshot(e).FramesToDevice)
	})
}

func TestDownlink_ConcealedDoesNotProlongATalk(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()

		n.mesh[0].say(roapi.FrameVoice, 1)
		n.mesh[0].say(roapi.FrameConcealed, 50)

		time.Sleep(tick + 180*time.Millisecond)
		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 0-0", "audio 1 from -1: 1-9"}, d.heard())

		time.Sleep(tick)
		assert.Equal(t, []string{"end 1"}, d.heard())
	})
}

// TestDownlink_ConcealedEndsTheMute: a concealed frame is not voice there either.
func TestDownlink_ConcealedEndsTheMute(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(100*time.Millisecond, n.mesh[0])
		d.live(200*time.Millisecond, n.mesh[0], n.headset)
		d.live(300*time.Millisecond, n.mesh[0])
		require.Equal(t, []string{
			"start 1 group 1", "audio 1 from 1: 0-4", "end 1", "start 2 group 3", "audio 2 from 3: 0-9", "end 2",
		}, d.heard())

		d.loses(200*time.Millisecond, n.mesh[0])
		d.live(2*tick, n.mesh[0])
		assert.Equal(t, []string{"start 3 group 1", "audio 3 from 1: 0-1"}, d.heard())
	})
}

// TestDownlink_CutTalkStaysAway: group 1 is cut off and goes on talking, with a jitter
// buffer that takes 100 ms to have voice again after a Discard. Neither that gap nor
// packets lost before the cut nor several frames asked for at once make up a pause,
// and the rest of the sentence must not key the radio again.
func TestDownlink_CutTalkStaysAway(t *testing.T) {
	const lost = 100 * time.Millisecond

	tests := map[string]struct {
		cut  func(d *fakeDevice, n *fakeNode, one *fakeSource)
		want []string
	}{
		"time limit after lost packets": {
			cut: func(d *fakeDevice, _ *fakeNode, one *fakeSource) {
				d.live(maxTalk-lost, one)
				d.loses(lost, one)
				d.live(100*time.Millisecond, one)
			},
			want: []string{
				"start 1 group 1", "audio 1 from 1: 0-2994", "audio 1 from -1: 2995-2999", "end 1 time limit",
			},
		},
		"time limit in a late tick": {
			cut: func(d *fakeDevice, _ *fakeNode, one *fakeSource) {
				d.live(maxTalk-tick, one)
				one.stall(120 * time.Millisecond) // the limit is 100 ms away
				d.live(140*time.Millisecond, one)
				time.Sleep(tick) // the first packet after the cut is lost
				d.live(40*time.Millisecond, one)
			},
			want: []string{"start 1 group 1", "audio 1 from 1: 0-2995", "end 1 time limit"},
		},
		"headset after lost packets": {
			cut: func(d *fakeDevice, n *fakeNode, one *fakeSource) {
				d.live(300*time.Millisecond, one)
				d.loses(lost, one)
				d.live(80*time.Millisecond, one)
				d.live(200*time.Millisecond, one, n.headset)
			},
			want: []string{
				"start 1 group 1", "audio 1 from 1: 0-14", "audio 1 from -1: 15-19", "end 1",
				"start 2 group 3", "audio 2 from 3: 0-9",
			},
		},
		"headset in a late tick": {
			cut: func(d *fakeDevice, n *fakeNode, one *fakeSource) {
				d.live(300*time.Millisecond, one)
				one.stall(120 * time.Millisecond)
				d.live(tick, one)
				d.live(120*time.Millisecond, one, n.headset)
				d.live(tick, n.headset) // the first packet after the cut is lost
				d.live(60*time.Millisecond, one, n.headset)
			},
			want: []string{"start 1 group 1", "audio 1 from 1: 0-11", "end 1", "start 2 group 3", "audio 2 from 3: 0-8"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
				one := n.mesh[0]
				one.likeJitterBuffer()

				d := dial(t, e).between()
				tc.cut(d, n, one)
				require.Equal(t, tc.want, d.heard())

				d.live(time.Second, one)
				assert.NotContains(t, d.heard(), "start 2 group 1")
				assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)
			})
		})
	}
}

func TestDownlink_FirstGroupKeepsTheRadio(t *testing.T) {
	tests := map[string]struct {
		first, second int // index in n.mesh
		frames        int // of the second talk
	}{
		// Group 2 is asked after group 1, so it takes over in the tick that ends the talk.
		"group 1, then 2": {first: 0, second: 1, frames: 11},
		"group 2, then 1": {first: 1, second: 0, frames: 10},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
				first, second := n.mesh[tc.first], n.mesh[tc.second]

				d := dial(t, e).between()
				d.live(100*time.Millisecond, first)

				second.say(roapi.FrameVoice, 20) // more than one frame may wait in a source
				d.live(200*time.Millisecond, first, second)
				assert.Zero(t, second.waiting(), "discarded")

				d.live(400*time.Millisecond, second)
				assert.Equal(t, []string{
					fmt.Sprintf("start 1 group %d", tc.first+1),
					fmt.Sprintf("audio 1 from %d: 0-14", tc.first+1),
					"end 1",
					fmt.Sprintf("start 2 group %d", tc.second+1),
					fmt.Sprintf("audio 2 from %d: 0-%d", tc.second+1, tc.frames-1),
				}, d.heard())
			})
		})
	}
}

// TestDownlink_StartTogether: the headset is asked first, then the groups in order.
func TestDownlink_StartTogether(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(tick, n.mesh[1], n.mesh[0])
		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 0-0"}, d.heard())

		time.Sleep(200 * time.Millisecond)
		d.live(tick, n.mesh[1], n.mesh[0], n.headset)
		assert.Equal(t, []string{"end 1", "start 2 group 3", "audio 2 from 3: 0-0"}, d.heard())
	})
}

func TestDownlink_ResetWhenTalkEnds(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()

		for _, s := range []*fakeSource{n.mesh[0], n.headset} {
			d.live(100*time.Millisecond, s)

			time.Sleep(180 * time.Millisecond)
			assert.Equal(t, 1, s.discards(), "only the one at activation")

			time.Sleep(tick)
			assert.Equal(t, 2, s.discards())

			time.Sleep(time.Second)
			assert.Equal(t, 2, s.discards())
		}
	})
}

func TestDownlink_TimeLimit(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		one, two := n.mesh[0], n.mesh[1]

		d := dial(t, e).between()
		d.live(maxTalk, one)
		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 0-2999"}, d.heard(), "59.98 s")
		assert.Zero(t, snapshot(e).TimeLimits)

		d.live(tick, one)
		assert.Equal(t, []string{"end 1 time limit"}, d.heard(), "60 s")
		assert.EqualValues(t, 1, snapshot(e).TimeLimits)
		assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)
		assert.Equal(t, 1, one.discards(), "the talk goes on")

		d.live(10*time.Second, one)
		assert.Empty(t, d.heard())
		assert.Zero(t, one.waiting(), "muted, but nothing old collects in it")

		d.live(200*time.Millisecond, one, two)
		assert.Equal(t, []string{"start 2 group 2", "audio 2 from 2: 0-9"}, d.heard())
		assert.Zero(t, one.waiting())

		d.live(time.Second, one)
		assert.Equal(t, []string{"end 2"}, d.heard())

		time.Sleep(180 * time.Millisecond)
		d.live(100*time.Millisecond, one)
		assert.Empty(t, d.heard(), "180 ms are not quiet enough")
		assert.Equal(t, 1, one.discards())

		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, 2, one.discards(), "now it is over")
		d.live(100*time.Millisecond, one)
		assert.Equal(t, []string{"start 3 group 1", "audio 3 from 1: 0-4"}, d.heard())
		assert.EqualValues(t, 1, snapshot(e).TimeLimits)
	})
}

// TestDownlink_ReplacementHasItsOwnTimeLimit: the headset does not take over the time
// that the group before it had used up.
func TestDownlink_ReplacementHasItsOwnTimeLimit(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(40*time.Second, n.mesh[0])
		d.live(maxTalk, n.headset)
		assert.Equal(t, []string{
			"start 1 group 1", "audio 1 from 1: 0-1999", "end 1", "start 2 group 3", "audio 2 from 3: 0-2999",
		}, d.heard())

		d.live(tick, n.headset)
		assert.Equal(t, []string{"end 2 time limit"}, d.heard())
	})
}

// TestDownlink_TwoMutes: the time limit cuts off group 1, and the headset group 2. The
// second cut does not end the first mute.
func TestDownlink_TwoMutes(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		one, two := n.mesh[0], n.mesh[1]

		d := dial(t, e).between()
		d.live(maxTalk+tick, one)
		d.live(200*time.Millisecond, one, two)
		d.live(200*time.Millisecond, one, two, n.headset)
		d.live(time.Second, one, two)
		assert.Equal(t, []string{
			"start 1 group 1", "audio 1 from 1: 0-2999", "end 1 time limit",
			"start 2 group 2", "audio 2 from 2: 0-9", "end 2",
			"start 3 group 3", "audio 3 from 3: 0-9", "end 3",
		}, d.heard())

		// Each ends by itself.
		d.live(200*time.Millisecond, one)
		d.live(200*time.Millisecond, one, two)
		assert.Equal(t, []string{"start 4 group 2", "audio 4 from 2: 0-9"}, d.heard())
	})
}

// TestDownlink_HeadsetTimeLimit: a press that someone forgot to end shuts the mesh out
// for 60 s at most, and does not come back over the next talk either.
func TestDownlink_HeadsetTimeLimit(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(maxTalk+tick, n.headset)
		assert.Equal(t, []string{"start 1 group 3", "audio 1 from 3: 0-2999", "end 1 time limit"}, d.heard())
		assert.EqualValues(t, 1, snapshot(e).TimeLimits)

		d.live(200*time.Millisecond, n.headset, n.mesh[0])
		assert.Equal(t, []string{"start 2 group 1", "audio 2 from 1: 0-9"}, d.heard())
		assert.Zero(t, n.headset.waiting())

		d.live(200*time.Millisecond, n.mesh[0]) // 200 ms of quiet from the headset
		d.live(100*time.Millisecond, n.mesh[0], n.headset)
		assert.Equal(t, []string{
			"audio 2 from 1: 10-19", "end 2", "start 3 group 3", "audio 3 from 3: 0-4",
		}, d.heard())
	})
}

func TestDownlink_DiscardedWhileDeviceTalks(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		all := []*fakeSource{n.headset, n.mesh[0], n.mesh[1]}

		d := dial(t, e).between()
		d.talkStart(1)

		for range 50 {
			d.frame(1, roapi.FrameBytes)
			d.live(tick, all...)

			for _, s := range all {
				assert.Zero(t, s.waiting())
			}
		}

		assert.Equal(t, roapi.TalkerDevice, e.Status().Talker)

		// The talk ends between two ticks. What came since the last one is from
		// during the talk as well.
		for _, s := range all {
			s.say(roapi.FrameVoice, 3)
		}

		d.talkEnd(1)
		time.Sleep(time.Second)
		assert.Equal(t, []string{"granted 1"}, d.heard())
		assert.Zero(t, snapshot(e).FramesToDevice)

		d.live(100*time.Millisecond, n.mesh[0])
		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 0-4"}, d.heard())
	})
}

// TestDownlink_ShortDeviceTalk: the device's talk begins and ends between two ticks.
func TestDownlink_ShortDeviceTalk(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.talkStart(1)
		n.mesh[0].say(roapi.FrameVoice, 3)
		d.talkEnd(1)

		time.Sleep(time.Second)
		assert.Equal(t, []string{"granted 1"}, d.heard())
	})
}

// TestDownlink_MuteDuringDeviceTalk: the engine goes on listening to a muted group while
// the device talks, so it knows whether the talk that it has cut off is over.
func TestDownlink_MuteDuringDeviceTalk(t *testing.T) {
	// cut returns a device, and group 1 with its talk cut off and going on.
	cut := func(t *testing.T, e *roapi.Engine, n *fakeNode) (*fakeDevice, *fakeSource) {
		t.Helper()

		one := n.mesh[0]
		one.likeJitterBuffer()

		d := dial(t, e).between()
		d.live(200*time.Millisecond, one)
		d.live(200*time.Millisecond, one, n.headset)
		d.live(200*time.Millisecond, one)
		require.Equal(t, []string{
			"start 1 group 1", "audio 1 from 1: 0-5", "end 1", "start 2 group 3", "audio 2 from 3: 0-9", "end 2",
		}, d.heard())

		return d, one
	}

	t.Run("quiet", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			d, one := cut(t, e, n)
			before := one.discards()

			d.talkStart(1)
			time.Sleep(80*time.Millisecond + 180*time.Millisecond) // what the buffer holds, and then nothing
			assert.Equal(t, before, one.discards())

			time.Sleep(tick)
			assert.Equal(t, before+1, one.discards(), "the talk is over")

			d.live(100*time.Millisecond, one)
			assert.Zero(t, one.waiting(), "from now on it waits like the others")
			d.talkEnd(1)
			synctest.Wait() // the end of the device's talk drops what waits

			d.live(200*time.Millisecond, one)
			assert.Equal(t, []string{"granted 1", "start 3 group 1", "audio 3 from 1: 0-5"}, d.heard())
		})
	})

	// Packets are lost while the device talks, and one more after it. If the group had
	// to fill its buffer again as well, it would have no voice for 200 ms.
	t.Run("goes on", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			d, one := cut(t, e, n)

			d.talkStart(1)
			d.live(300*time.Millisecond, one)
			d.loses(100*time.Millisecond, one)
			d.live(80*time.Millisecond, one)
			d.talkEnd(1)

			time.Sleep(tick)
			d.live(time.Second, one)
			assert.Equal(t, []string{"granted 1"}, d.heard())
		})
	})
}

func TestDownlink_NothingFromBeforeConnect(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		for _, s := range []*fakeSource{n.headset, n.mesh[0], n.mesh[1]} {
			s.say(roapi.FrameVoice, 50)
		}

		d := dial(t, e).between()

		time.Sleep(time.Second)
		assert.Empty(t, d.take())

		d.live(100*time.Millisecond, n.mesh[0])
		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 0-4"}, d.heard())
	})
}

// TestDownlink_GroupChangedMidTalk: the node's talk group moves on, and the source has
// nothing more from the old one. The next talk then names the new group.
func TestDownlink_GroupChangedMidTalk(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(200*time.Millisecond, n.headset)
		n.headset.setTalkgroup(7)
		n.headset.say(roapi.FrameNone, 11)
		require.Equal(t, []string{"start 1 group 3", "audio 1 from 3: 0-9"}, d.heard())

		time.Sleep(210 * time.Millisecond) // 220 ms after the last voice
		assert.Equal(t, []string{"end 1"}, d.heard())

		time.Sleep(10 * time.Millisecond)
		d.live(100*time.Millisecond, n.headset)
		assert.Equal(t, []string{"start 2 group 7", "audio 2 from 7: 0-4"}, d.heard())
	})
}

func TestDownlink_DeviceStartIsRefused(t *testing.T) {
	for name, pick := range map[string]func(n *fakeNode) *fakeSource{
		"mesh":    func(n *fakeNode) *fakeSource { return n.mesh[0] },
		"headset": func(n *fakeNode) *fakeSource { return n.headset },
	} {
		t.Run(name, func(t *testing.T) {
			runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
				source := pick(n)

				d := dial(t, e).between()
				d.live(100*time.Millisecond, source)
				d.take()

				d.talkStart(1)
				d.audio(1, 5)
				assert.Equal(t, []string{"refused 1 busy"}, d.heard())

				time.Sleep(80 * time.Millisecond) // 190 ms after the last voice
				d.talkStart(2)
				assert.Equal(t, []string{"refused 2 busy"}, d.heard(), "the talk goes on until its TalkEnd")
				assert.Zero(t, n.claimAttempts())
				assert.Zero(t, n.sentFrames())
				assert.EqualValues(t, 2, snapshot(e).RefusedBusy)

				time.Sleep(tick)
				d.talkStart(3)
				assert.Equal(t, []string{"end 1", "granted 3"}, d.heard())
			})
		})
	}
}

func TestDownlink_SlowReader(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := unread(t, e).between()
		d.live(time.Second, n.mesh[0])
		time.Sleep(time.Second)

		assert.EqualValues(t, 40, snapshot(e).DroppedQueueFull)
		assert.EqualValues(t, 50, snapshot(e).FramesToDevice)

		d.read()
		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 40-49", "end 1"}, d.heard())
	})
}

// TestDownlink_NobodyReads: every talk leaves two messages that are never dropped, and a
// heartbeat and a refusal wait with them. The start of the last talk is one too many.
func TestDownlink_NobodyReads(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := unread(t, e).between()

		d.shortTalks(mostControls-1, n.mesh[0])
		d.refusal(n)
		require.False(t, ended(d.session))

		n.mesh[0].say(roapi.FrameVoice, 1)
		time.Sleep(2 * tick)
		assert.True(t, ended(d.session))
		require.ErrorIs(t, d.session.Err(), roapi.ErrDeviceStalled)
		assert.Equal(t, []bool{true, false}, n.connectedCalls())

		d = dial(t, e).between()
		d.live(100*time.Millisecond, n.mesh[0])
		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 0-4"}, d.heard())
	})
}

// TestDownlink_NothingAfterARefusedStart: the TalkStart of the last talk does not fit. Before
// that tick is over the device begins to read, so there is room again, but audio or a
// TalkEnd would be of a talk that it knows nothing about.
func TestDownlink_NothingAfterARefusedStart(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := unread(t, e).between()
		talks := d.shortTalks(mostControls-1, n.mesh[0])
		d.refusal(n)

		n.mesh[0].say(roapi.FrameVoice, 1)
		n.mesh[1].stall(15 * time.Millisecond) // it is asked after group 1
		time.Sleep(tick)
		require.ErrorIs(t, d.session.Err(), roapi.ErrDeviceStalled)
		require.Equal(t, []bool{true}, n.connectedCalls(), "the engine is still busy with the tick")

		sent := snapshot(e).FramesToDevice
		assert.EqualValues(t, talks, sent, "one for each talk that began")

		first, err := d.session.Next(t.Context())
		require.NoError(t, err)
		assert.Equal(t, roapi.KindTalkStart, first.Kind)

		time.Sleep(tick)
		require.Equal(t, []bool{true, false}, n.connectedCalls())

		d.read()
		<-d.finished

		got := d.heard()
		assert.Equal(t, []string{
			"start 31 group 1", "audio 31 from 1: 0-0", "end 31", "refused 1 busy",
		}, got[len(got)-4:])
	})
}

// TestDownlink_StopWithAFullQueue: the engine stops during a talk of the node, for a
// device that has not read anything. If not even the TalkEnd fits, that is why the
// session ended, and not the stop.
func TestDownlink_StopWithAFullQueue(t *testing.T) {
	tests := map[string]struct {
		refusals int // that wait together with the messages of the talks
		want     error
		last     string
	}{
		"room for the TalkEnd": {refusals: 1, want: roapi.ErrStopped, last: "end 31"},
		"no room":              {refusals: 2, want: roapi.ErrDeviceStalled, last: "refused 1 busy"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
				d := unread(t, e).between()
				d.shortTalks(mostControls-3, n.mesh[0])
				d.live(tick, n.mesh[0]) // the talk that goes on

				for range tc.refusals {
					d.talkStart(1)
				}

				synctest.Wait()
				require.NoError(t, d.session.Err())

				n.stop()
				require.ErrorIs(t, d.session.Err(), tc.want)

				d.read()
				<-d.finished

				got := d.heard()
				assert.Equal(t, tc.last, got[len(got)-1])
			})
		})
	}
}

func TestDownlink_StopSendsTalkEnd(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := unread(t, e).between()
		d.live(100*time.Millisecond, n.mesh[0])
		n.stop()
		assert.Equal(t, 2, n.mesh[0].discards())

		d.read()
		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 0-4", "end 1"}, d.heard())
		<-d.finished

		_, err := d.session.Next(t.Context())
		assert.ErrorIs(t, err, roapi.ErrStopped)
	})
}

// TestDownlink_StopReachesAReader: a device that reads all the time must get the
// TalkEnd as well. Ending the talk takes a moment here. If the session ended first, the
// device would be gone by the time the TalkEnd is queued.
func TestDownlink_StopReachesAReader(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(100*time.Millisecond, n.mesh[0])
		n.mesh[0].stall(time.Millisecond)
		n.stop()
		<-d.finished
		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 0-4", "end 1"}, d.heard())
	})
}

// TestDownlink_NextSessionStartsClean: the first device goes away in its third talk,
// while group 1 is muted.
func TestDownlink_NextSessionStartsClean(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(100*time.Millisecond, n.mesh[1])
		time.Sleep(200 * time.Millisecond)
		d.live(100*time.Millisecond, n.mesh[0])
		d.live(100*time.Millisecond, n.mesh[0], n.headset)
		require.Equal(t, []string{
			"start 1 group 2", "audio 1 from 2: 0-4", "end 1",
			"start 2 group 1", "audio 2 from 1: 0-4", "end 2",
			"start 3 group 3", "audio 3 from 3: 0-4",
		}, d.heard())

		d.session.Close()

		d = dial(t, e)
		assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)

		d.between()
		assert.Empty(t, d.heard())

		d.live(200*time.Millisecond, n.mesh[0]) // still the same talk on the mesh
		assert.Equal(t, []string{"start 1 group 1", "audio 1 from 1: 0-9"}, d.heard())
	})
}

func TestDownlink_WithoutHeadset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode()
		deps := n.deps()
		deps.Headset = nil
		deps.Speaker = nil
		e := roapi.New(deps)
		n.start(t, e)

		d := dial(t, e).between()
		d.live(100*time.Millisecond, n.mesh[1])
		time.Sleep(200 * time.Millisecond)
		assert.Equal(t, []string{"start 1 group 2", "audio 1 from 2: 0-4", "end 1"}, d.heard())
	})
}

// TestDownlink_CatchUp: one call takes long, and the ticker drops the ticks of that
// time. What is due afterwards follows the clock, up to 5 frames. Anything beyond is
// left out for good.
func TestDownlink_CatchUp(t *testing.T) {
	tests := map[string]struct {
		stall time.Duration
		due   int // frames in the first tick after it
	}{
		"no stall":  {stall: 0, due: 0},
		"one tick":  {stall: 20 * time.Millisecond, due: 1},
		"two":       {stall: 40 * time.Millisecond, due: 2},
		"five":      {stall: 100 * time.Millisecond, due: 5},
		"six":       {stall: 120 * time.Millisecond, due: 5},
		"a second":  {stall: time.Second, due: 5},
		"no debt":   {stall: 14 * time.Second, due: 5},
		"not whole": {stall: 50 * time.Millisecond, due: 2},
		"over five": {stall: 110 * time.Millisecond, due: 5}, // the 10 ms are not lost
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
				d := dial(t, e).between()

				n.mesh[0].say(roapi.FrameVoice, 200)

				time.Sleep(tick) // the first frame
				n.mesh[0].stall(tc.stall)
				time.Sleep(15*time.Millisecond + tc.stall) // the second took this long, and then came the rest

				frames := func() int { return int(snapshot(e).FramesToDevice) }

				synctest.Wait()
				require.Equal(t, 2+tc.due, frames())

				// The ticks keep to their grid. After a stall that was not a whole number
				// of them, the next comes a little earlier and has what is missing.
				d.heartbeat()
				time.Sleep(50 * tick)
				synctest.Wait()
				assert.Equal(t, 2+tc.due+50, frames(), "one per tick again")
				assert.Zero(t, snapshot(e).DroppedQueueFull)
			})
		})
	}
}

// TestDownlink_NothingDueFromDeviceTalk: no frames become due while the device talks.
func TestDownlink_NothingDueFromDeviceTalk(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.talkStart(1)
		d.audio(1, 50)
		d.talkEnd(1)
		synctest.Wait()

		n.mesh[0].say(roapi.FrameVoice, 50)
		time.Sleep(3 * tick)
		assert.Equal(t, []string{"granted 1", "start 1 group 1", "audio 1 from 1: 0-2"}, d.heard())
	})
}

// TestDownlink_StallIsNotQuiet: one call takes 600 ms, and of what waits after it the
// first 100 ms are no voice. The source has been without voice for 100 ms, not for 700.
func TestDownlink_StallIsNotQuiet(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		d := dial(t, e).between()
		d.live(200*time.Millisecond, n.mesh[0])

		n.mesh[0].stall(600 * time.Millisecond)
		n.mesh[0].say(roapi.FrameVoice, 1)
		n.mesh[0].say(roapi.FrameNone, 5)
		n.mesh[0].say(roapi.FrameVoice, 10)
		time.Sleep(800 * time.Millisecond)

		got := d.heard()
		require.Len(t, got, 2)
		assert.Equal(t, "start 1 group 1", got[0])
		assert.Equal(t, "audio 1 from 1: 0-19", got[1])
	})
}

// TestDownlink_LateVoiceIsNotQuiet: one call takes 100 ms, and the ticks of that time are
// dropped, so the next tick asks for five frames at once. The last voice is either what the
// slow call returned or the first of the five. Its 200 ms begin only then, by the clock,
// whether they end the talk or the mute of a group that was cut off. Either way the source
// is told to drop what it holds.
func TestDownlink_LateVoiceIsNotQuiet(t *testing.T) {
	tests := map[string]struct {
		frames int // of voice
		cut    bool
	}{
		"slow call, talk": {frames: 1},
		"slow call, mute": {frames: 1, cut: true},
		"late tick, talk": {frames: 2},
		"late tick, mute": {frames: 2, cut: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
				d := dial(t, e).between()
				d.live(200*time.Millisecond, n.mesh[0])

				if tc.cut {
					d.live(tick, n.mesh[0], n.headset)
				}

				before := n.mesh[0].discards()

				n.mesh[0].say(roapi.FrameVoice, tc.frames)
				n.mesh[0].stall(100 * time.Millisecond)
				time.Sleep(110 * time.Millisecond) // the next tick is in 10 ms
				synctest.Wait()
				require.Zero(t, n.mesh[0].waiting())

				time.Sleep(199 * time.Millisecond)
				synctest.Wait()
				assert.Equal(t, before, n.mesh[0].discards())

				time.Sleep(time.Millisecond)
				synctest.Wait()
				assert.Equal(t, before+1, n.mesh[0].discards())
			})
		})
	}
}

// TestDownlink_AnyMixOfTalks lets everyone talk at random for a while and checks the
// rules that hold whatever happens.
func TestDownlink_AnyMixOfTalks(t *testing.T) {
	for name, stalls := range map[string]bool{"in time": false, "with stalls": true} {
		t.Run(name, func(t *testing.T) {
			var total roapi.Snapshot

			for seed := range uint64(10) {
				synctest.Test(t, func(t *testing.T) {
					got := mixTalks(t, rand.New(rand.NewPCG(seed, 0)), stalls)

					total.DeviceTalks += got.DeviceTalks
					total.MeshTalks += got.MeshTalks
					total.HeadsetTalks += got.HeadsetTalks
					total.RefusedBusy += got.RefusedBusy
					total.TimeLimits += got.TimeLimits
				})
			}

			// Otherwise the runs showed less than they should.
			for what, count := range map[string]int64{
				"device talks": total.DeviceTalks, "mesh talks": total.MeshTalks, "headset talks": total.HeadsetTalks,
				"refusals": total.RefusedBusy, "time limits": total.TimeLimits,
			} {
				assert.Greater(t, count, int64(20), what)
			}
		})
	}
}

// mixTalks is one run of TestDownlink_AnyMixOfTalks, 30 s long. The time limit is short,
// so that it is reached. With stalls, some calls of a source take up to 400 ms, and the
// talk groups have jitter buffers.
func mixTalks(t *testing.T, random *rand.Rand, stalls bool) roapi.Snapshot {
	t.Helper()

	n := newFakeNode()
	deps := n.deps()
	deps.MaxTalk = time.Second
	e := roapi.New(deps)
	n.start(t, e)

	sources := []*fakeSource{n.headset, n.mesh[0], n.mesh[1]}
	talking := map[*fakeSource]bool{}
	d := dial(t, e).between()
	log := &talkLog{t: t, d: d, limit: deps.MaxTalk}

	if stalls {
		log.limit += 100 * time.Millisecond // the frames that a late tick catches up on

		n.mesh[0].likeJitterBuffer()
		n.mesh[1].likeJitterBuffer()
	}

	for range 1500 {
		if !log.deviceTalks && random.IntN(20) == 0 {
			log.deviceID++
			d.talkStart(log.deviceID)
		}

		log.check()

		if log.deviceTalks {
			d.frame(log.deviceID, roapi.FrameBytes)

			if random.IntN(20) == 0 {
				d.talkEnd(log.deviceID)
				log.check()
				log.deviceTalks, log.endedID = false, log.deviceID
			}
		}

		if stalls && random.IntN(40) == 0 {
			sources[random.IntN(len(sources))].stall(time.Duration(random.IntN(400)) * time.Millisecond)
		}

		for _, s := range sources {
			if random.IntN(30) == 0 {
				talking[s] = !talking[s]
			}

			if talking[s] {
				s.say([]roapi.FrameKind{roapi.FrameVoice, roapi.FrameVoice, roapi.FrameConcealed}[random.IntN(3)], 1)
			}
		}

		time.Sleep(tick)
		d.answerNew()

		for _, s := range sources {
			require.True(t, stalls || s.waiting() == 0, "nothing may wait for later")
		}
	}

	d.talkEnd(log.deviceID)
	d.live(5 * time.Second) // for what still waits after the stalls
	log.check()
	assert.Zero(t, log.group, "the last talk has ended as well")

	got := snapshot(e)
	assert.EqualValues(t, log.lastID, got.MeshTalks+got.HeadsetTalks)
	assert.EqualValues(t, log.frames, got.FramesToDevice)

	return got
}

// talkLog follows what the device gets and fails the test at the first message that
// breaks a rule.
type talkLog struct {
	t           *testing.T
	d           *fakeDevice
	limit       time.Duration
	deviceID    uint32 // the device's newest talk
	endedID     uint32 // the newest one that it has ended
	lastID      uint32 // the node's newest talk
	sequence    uint32 // the next frame of the node's talk
	frames      int
	group       int // of the node's talk, 0 without one
	deviceTalks bool
}

func (l *talkLog) check() {
	l.t.Helper()

	for _, m := range l.d.answers() {
		switch m.Kind {
		case roapi.KindTalkStart:
			require.Zero(l.t, l.group, "one talk at a time")
			require.False(l.t, l.deviceTalks, "nothing from the node while the device talks")
			require.Equal(l.t, l.lastID+1, m.TalkID)

			l.lastID, l.sequence, l.group = m.TalkID, 0, m.Talkgroup
		case roapi.KindAudio:
			require.NotZero(l.t, l.group)
			require.Equal(l.t, l.lastID, m.TalkID)
			require.Equal(l.t, l.sequence, m.Sequence)
			require.Less(l.t, time.Duration(m.Sequence)*tick, l.limit)

			from := int(l.d.sampleOf(m))
			require.Equal(l.t, l.group, max(from, -from), "only the one whose talk it is")
			require.False(l.t, m.Sequence == 0 && from < 0, "a talk begins with voice")

			l.sequence++
			l.frames++
		case roapi.KindTalkEnd:
			require.NotZero(l.t, l.group, "one end for each talk")
			require.Equal(l.t, l.lastID, m.TalkID)
			require.NotZero(l.t, l.sequence, "a talk has at least one frame")

			l.group = 0
		case roapi.KindTalkResult:
			if m.Reason != roapi.ReasonTimeLimit { // the TalkEnd after TalkStopped was late
				require.Equal(l.t, l.group == 0, m.Granted, "granted exactly when the node's talk is over")
			}

			l.deviceTalks = m.Granted && m.TalkID > l.endedID // the answer may be late
		case roapi.KindTalkStopped:
			require.Equal(l.t, roapi.ReasonTimeLimit, m.Reason)
			l.d.talkEnd(m.TalkID) // after a stall, the device may have begun the next one already

			l.deviceTalks = false
		default:
			require.Fail(l.t, "unexpected message", "%+v", m)
		}
	}
}
