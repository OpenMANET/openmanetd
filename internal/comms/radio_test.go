package comms

import (
	"fmt"
	"math"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	pionrtp "github.com/pion/rtp"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmanet/openmanetd/internal/comms/audio"
	"github.com/openmanet/openmanetd/internal/comms/audiopool"
	"github.com/openmanet/openmanetd/internal/comms/codec"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/openmanet/openmanetd/internal/comms/rtp"
	"github.com/openmanet/openmanetd/internal/comms/talkgroup"
	"github.com/openmanet/openmanetd/internal/config"
)

// ─── helpers ─────────────────────────────────────────────────────────────────

const (
	none      = roapi.FrameNone
	voice     = roapi.FrameVoice
	concealed = roapi.FrameConcealed
)

// newRadioNode returns a node with ROAPI's audio paths over the first talk groups, group
// 1 active. The jitter buffers and decoders are real. The playback streams run, but only
// the test reads them. A device is connected, and the headset is there.
func newRadioNode(t *testing.T, groups int) (*CommsConfig, *CommsRuntime) {
	t.Helper()

	cfg := quickComms()
	rt := &CommsRuntime{
		Encoder:         newOpusEncoder(t),
		BeepBufferStart: flatFrame(-1),
		BeepBufferStop:  flatFrame(-2),
	}

	for _, tg := range config.GetMulticastTalkGroups()[:groups] {
		pc := &PortChannel{
			cfg:            McastPortConfig{Address: tg.Address, Port: tg.Port, Send: true, Receive: true},
			RTPSess:        &mockRTPSender{},
			Receiver:       rtp.NewSwappableReceiver(newFakeChanReader()),
			Jitter:         rtp.NewJitterBuffer(rtp.PrebufferPackets, rtp.MaxDepth),
			PlaybackBuffer: make(chan []int16, beepChannelDepth),
		}
		pc.SendEnabled.Store(true)
		pc.ReceiveEnabled.Store(true)
		pc.setPlaybackStream(&fakeAudioStream{})
		pc.markPlaybackRunning()

		rt.Ports = append(rt.Ports, pc)
	}

	require.NoError(t, buildPortDecoders(rt.Ports))
	rt.ActiveChannel.Store(1)

	radio, err := cfg.newRadioPath(rt)
	require.NoError(t, err)

	rt.radio = radio
	rt.setDeviceOn(true)
	rt.setHeadsetOn(true)

	return cfg, rt
}

// flatFrame returns one frame that holds v everywhere.
func flatFrame(v int16) []int16 {
	frame := make([]int16, audiopool.FrameSize)
	for i := range frame {
		frame[i] = v
	}

	return frame
}

// flatValue returns the sample that a frame holds everywhere, and fails on any other frame.
func flatValue(t *testing.T, frame []int16) int16 {
	t.Helper()
	require.Equal(t, flatFrame(frame[0]), frame)

	return frame[0]
}

// play is one playback callback of the port at index i.
func play(cfg *CommsConfig, rt *CommsRuntime, i int) []int16 {
	return driveOneFrame(cfg, rt.Ports[i], rt, rt.Ports[i].Jitter)
}

// hear plays n frames on the port at index i and returns the sample of each.
func hear(t *testing.T, cfg *CommsConfig, rt *CommsRuntime, i, n int) []int16 {
	t.Helper()

	heard := make([]int16, 0, n)
	for range n {
		heard = append(heard, flatValue(t, play(cfg, rt, i)))
	}

	return heard
}

// Two kinds of sound that can still be told apart after the codec.
const (
	loud  = 12000 // the amplitude of a tone
	quiet = 0
)

func isLoud(pcm []int16) bool {
	peak := 0
	for _, v := range pcm {
		peak = max(peak, int(v), -int(v))
	}

	return peak > loud/4
}

// meshTalker is another node. What it says arrives through the real receive loop of one
// port, coded by a real encoder.
type meshTalker struct {
	t       *testing.T
	enc     codec.AudioEncoder
	reader  *fakeChanReader
	samples int
	seq     uint16
}

// startMeshTalker runs the receive loop of the port at index i until the test ends. Only
// for use in a synctest bubble.
func startMeshTalker(t *testing.T, cfg *CommsConfig, rt *CommsRuntime, i int) *meshTalker {
	t.Helper()

	m := &meshTalker{t: t, enc: newOpusEncoder(t), reader: newFakeChanReader(), seq: 65500}
	pc := rt.Ports[i]
	pc.Receiver = rtp.NewSwappableReceiver(m.reader)

	var loop sync.WaitGroup

	loop.Go(func() { cfg.receiveLoop(t.Context(), pc, rt) })
	t.Cleanup(func() { // t.Context is done by then
		assert.NoError(t, m.reader.Close())
		loop.Wait()
	})

	return m
}

// say sends one frame of a tone and waits until the node has taken it in.
func (m *meshTalker) say(amplitude float64) {
	m.t.Helper()

	pcm := make([]int16, audiopool.FrameSize)
	for i := range pcm {
		pcm[i] = int16(amplitude * math.Sin(2*math.Pi*440*float64(m.samples)/float64(audiopool.SampleRate)))
		m.samples++
	}

	coded := make([]byte, audiopool.EncBufSize)
	n, err := m.enc.EncodeS16(pcm, coded)
	require.NoError(m.t, err)

	m.sendPayload(coded[:n])
}

// sendPayload sends one packet with the next number.
func (m *meshTalker) sendPayload(payload []byte) {
	m.t.Helper()
	m.sendAs(7, payload)
}

// sendAs is sendPayload for a talker with the given SSRC.
func (m *meshTalker) sendAs(ssrc uint32, payload []byte) {
	m.t.Helper()

	data, err := (&pionrtp.Packet{
		Header:  pionrtp.Header{Version: 2, SequenceNumber: m.seq, SSRC: ssrc},
		Payload: payload,
	}).Marshal()
	require.NoError(m.t, err)

	m.seq++
	m.reader.packets <- mockPacket{data: data, src: netip.MustParseAddrPort("192.0.2.1:5004")}

	synctest.Wait()
}

// burst sends n frames at once.
func (m *meshTalker) burst(n int, amplitude float64) {
	m.t.Helper()

	for range n {
		m.say(amplitude)
	}
}

// lose skips n numbers, as if those packets got lost on the way.
func (m *meshTalker) lose(n uint16) { m.seq += n }

// next asks the source for n frames and returns their kinds.
func next(src roapi.Source, n int) []roapi.FrameKind {
	pcm := make([]int16, audiopool.FrameSize)
	kinds := make([]roapi.FrameKind, 0, n)

	for range n {
		kinds = append(kinds, src.Next(pcm))
	}

	return kinds
}

func repeat(kind roapi.FrameKind, n int) []roapi.FrameKind {
	kinds := make([]roapi.FrameKind, n)
	for i := range kinds {
		kinds[i] = kind
	}

	return kinds
}

// openHeadset opens the sound card with a real encoder behind the hooks that
// startHardwareAudio installs. Every Start of the returned microphone captures a frame.
func openHeadset(t *testing.T, cfg *CommsConfig, rt *CommsRuntime) (*audio.BroadcastEncoder, audio.Deps) {
	t.Helper()

	var (
		mic  *audio.BroadcastEncoder
		deps audio.Deps
	)

	cfg.startStreamsFn = func(in *audio.Init, _ []audio.PortSlot) (*audio.BroadcastEncoder, func(), error) {
		be, err := audio.NewBroadcastEncoder(in.Deps, openFakeMic)
		mic, deps = be, in.Deps

		return be, func() { assert.NoError(t, be.Close()) }, err
	}

	cleanup, err := cfg.startHardwareAudio(rt)
	require.NoError(t, err)
	t.Cleanup(cleanup)

	return mic, deps
}

// ─── What is built ───────────────────────────────────────────────────────────

func TestNewRadioPath(t *testing.T) {
	cfg, rt := newRadioNode(t, 3)

	// Built again, with one port that cannot receive.
	for _, pc := range rt.Ports {
		pc.radioJitter, pc.radioDecoder = nil, nil
	}

	rt.Ports[1].Receiver = nil

	radio, err := cfg.newRadioPath(rt)
	require.NoError(t, err)

	assert.False(t, radio.deviceOn.Load())
	assert.False(t, radio.headsetOn.Load())

	assert.Nil(t, rt.Ports[1].radioJitter)
	assert.Nil(t, rt.Ports[1].radioDecoder)

	// A decoder and a jitter buffer belong to one stream and one reader.
	for _, i := range []int{0, 2} {
		assert.NotNil(t, rt.Ports[i].radioJitter)
		assert.NotNil(t, rt.Ports[i].radioDecoder)
		assert.NotSame(t, rt.Ports[i].Jitter, rt.Ports[i].radioJitter)
		assert.NotSame(t, rt.Ports[i].Decoder, rt.Ports[i].radioDecoder)
	}

	assert.NotSame(t, rt.Ports[0].radioJitter, rt.Ports[2].radioJitter)
	assert.NotSame(t, rt.Ports[0].radioDecoder, rt.Ports[2].radioDecoder)

	// The microphone's queue plays at once, the speaker's from three frames on.
	pcm := make([]int16, audiopool.FrameSize)

	radio.mic.Put(flatFrame(1))
	assert.True(t, radio.mic.Get(pcm))

	radio.speaker.Put(flatFrame(1))
	radio.speaker.Put(flatFrame(1))
	assert.False(t, radio.speaker.Get(pcm))
	radio.speaker.Put(flatFrame(1))
	assert.True(t, radio.speaker.Get(pcm))

	sources := cfg.meshSources(rt)
	require.Len(t, sources, 2, "one for each group that can receive")
	assert.Equal(t, 1, sources[0].Talkgroup())
	assert.Equal(t, 3, sources[1].Talkgroup())
}

// The engine leaves out what is nil, and a nil pointer in an interface is not nil.
func TestHeadsetParts_NilWithoutHeadset(t *testing.T) {
	cfg, rt := newRadioNode(t, 1)

	assert.False(t, cfg.headsetSource(rt) == nil)  // NotNil also accepts a nil pointer in the interface
	assert.False(t, cfg.headsetSpeaker(rt) == nil) // the same

	cfg.ControlSource = controlSourceNone

	assert.True(t, cfg.headsetSource(rt) == nil, "none")  // the same
	assert.True(t, cfg.headsetSpeaker(rt) == nil, "none") // the same

	cfg.ControlSource = ""
	rt.radio = nil

	assert.True(t, cfg.headsetSource(rt) == nil, "ROAPI off")  // the same
	assert.True(t, cfg.headsetSpeaker(rt) == nil, "ROAPI off") // the same
}

// The hooks in the encoder exist for ROAPI only.
func TestStartHardwareAudio_HooksOnlyForRadio(t *testing.T) {
	cfg, rt := newRadioNode(t, 1)

	_, deps := openHeadset(t, cfg, rt)
	assert.Equal(t, headsetGate{rt: rt}, deps.Gate)
	assert.NotNil(t, deps.OnFrame)

	rt.radio = nil

	_, deps = openHeadset(t, cfg, rt)
	assert.True(t, deps.Gate == nil) // Nil also accepts a nil pointer in the interface
	assert.Nil(t, deps.OnFrame)
}

func TestCanSend(t *testing.T) {
	for _, tt := range []struct {
		change func(*CommsConfig, *CommsRuntime)
		name   string
		want   bool
	}{
		{name: "all on", change: func(*CommsConfig, *CommsRuntime) {}, want: true},
		{name: "one on", want: true, change: func(_ *CommsConfig, rt *CommsRuntime) { rt.Ports[0].SendEnabled.Store(false) }},
		{name: "none on", want: false, change: func(_ *CommsConfig, rt *CommsRuntime) {
			rt.Ports[0].SendEnabled.Store(false)
			rt.Ports[1].SendEnabled.Store(false)
		}},
		{name: "on without a session", want: false, change: func(_ *CommsConfig, rt *CommsRuntime) {
			rt.Ports[0].SendEnabled.Store(false)
			rt.Ports[1].RTPSess = nil
		}},
		{name: "not allowed to transmit", want: false, change: func(cfg *CommsConfig, _ *CommsRuntime) {
			cfg.ControlSource = controlSourceBS22
			cfg.BluetoothSession = &fakeBluetoothSession{}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, rt := newRadioNode(t, 2)
			tt.change(cfg, rt)
			assert.Equal(t, tt.want, cfg.canSend(rt))
		})
	}
}

// ─── Mesh to radio ───────────────────────────────────────────────────────────

func TestRadioSource_Next(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, rt := newRadioNode(t, 2)
		mesh := startMeshTalker(t, cfg, rt, 1)
		src := cfg.meshSources(rt)[1]

		assert.Equal(t, 2, src.Talkgroup())
		assert.Equal(t, repeat(none, 3), next(src, 3), "nothing yet")

		mesh.burst(rtp.PrebufferPackets-1, loud)
		assert.Equal(t, repeat(none, 1), next(src, 1), "the buffer fills first")
		mesh.say(loud)

		pcm := make([]int16, audiopool.FrameSize)

		for i := range 20 {
			require.Equal(t, voice, src.Next(pcm), "frame %d", i)
			require.True(t, i == 0 || isLoud(pcm), "frame %d", i)
			time.Sleep(frameDuration)
			mesh.say(loud)
		}

		// Two packets get lost, 100 ms before their turn.
		kinds := make([]roapi.FrameKind, 0, 10)

		for i := range 10 {
			time.Sleep(frameDuration)

			if i < 2 {
				mesh.lose(1)
			} else {
				mesh.say(loud)
			}

			kinds = append(kinds, src.Next(pcm))
			require.True(t, i == 6 || isLoud(pcm), "frame %d: concealment goes on with the sound before it, and fades", i)
		}

		want := repeat(voice, 10)
		want[5], want[6] = concealed, concealed
		require.Equal(t, want, kinds)

		// The talk ends, with five packets that still wait.
		for after := time.Duration(0); after <= 400*time.Millisecond; after += frameDuration {
			want := none

			switch {
			case after < rtp.PrebufferPackets*frameDuration:
				want = voice
			case after <= concealRecentWindow:
				want = concealed
			}

			require.Equal(t, want, src.Next(pcm), "%v after the last packet", after)
			time.Sleep(frameDuration)
		}

		// The other group had nothing to do with it.
		assert.Equal(t, repeat(none, 1), next(cfg.meshSources(rt)[0], 1))
	})
}

func TestRadioSource_ReceiveOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, rt := newRadioNode(t, 1)
		mesh := startMeshTalker(t, cfg, rt, 0)
		src := cfg.meshSources(rt)[0]

		mesh.burst(10, loud)
		rt.Ports[0].ReceiveEnabled.Store(false)
		assert.Equal(t, repeat(none, 3), next(src, 3))

		// The numbers go on, as nothing told the talker.
		mesh.burst(20, loud)
		rt.Ports[0].ReceiveEnabled.Store(true)
		assert.Equal(t, repeat(none, 1), next(src, 1), "what waited is gone")

		mesh.burst(6, loud)
		assert.Equal(t, repeat(voice, 6), next(src, 6))
	})
}

// Whatever cannot be decoded is not voice: it must neither open a talk nor keep one open.
func TestRadioSource_DamagedPackets(t *testing.T) {
	for name, payload := range map[string][]byte{
		"empty":   {},
		"garbage": {0xFF, 0xFF, 0xFF}, // says that it has 63 frames, which no packet may
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, rt := newRadioNode(t, 1)
				mesh := startMeshTalker(t, cfg, rt, 0)
				src := cfg.meshSources(rt)[0]

				mesh.burst(5, loud)
				mesh.sendPayload(payload)
				mesh.burst(3, loud)

				want := repeat(voice, 9)
				want[5] = concealed
				assert.Equal(t, want, next(src, 9))
				assert.Zero(t, rt.Ports[0].PlaybackUnderruns.Load(), "that is the speaker's counter")
			})
		})
	}
}

// The device connects while someone has been talking for 5 s, and gets what is said from
// then on. The same for a headset that comes back.
func TestRadioSource_ConnectMidTalk(t *testing.T) {
	for _, tt := range []struct {
		turn func(*CommsRuntime, bool)
		read func(cfg *CommsConfig, rt *CommsRuntime, src roapi.Source) []int16
		name string
	}{
		{
			name: "device",
			turn: (*CommsRuntime).setDeviceOn,
			read: func(_ *CommsConfig, _ *CommsRuntime, src roapi.Source) []int16 {
				pcm := make([]int16, audiopool.FrameSize)
				if src.Next(pcm) != voice {
					return nil
				}

				return pcm
			},
		},
		{
			name: "headset",
			turn: (*CommsRuntime).setHeadsetOn,
			read: func(cfg *CommsConfig, rt *CommsRuntime, _ roapi.Source) []int16 { return play(cfg, rt, 0) },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, rt := newRadioNode(t, 1)
				mesh := startMeshTalker(t, cfg, rt, 0)
				src := cfg.meshSources(rt)[0]

				tt.turn(rt, false)

				for range 250 {
					mesh.say(quiet)
					time.Sleep(frameDuration)
				}

				tt.turn(rt, true)

				// Loud now, so the first frame that sounds is one of these. If the old ones
				// were still there, they would come first.
				for range rtp.PrebufferPackets {
					mesh.say(loud)
				}

				tt.read(cfg, rt, src) // a decoder that starts needs a moment to get loud
				assert.True(t, isLoud(tt.read(cfg, rt, src)))
			})
		})
	}
}

func TestRadioSource_QuickReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const words = 20

		cfg, rt := newRadioNode(t, 1)
		mesh := startMeshTalker(t, cfg, rt, 0)
		src := cfg.meshSources(rt)[0]
		pcm := make([]int16, audiopool.FrameSize)

		// talk sends words frames and returns how many were heard, until 200 ms without voice.
		talk := func() (heard int) {
			for i, silent := 0, 0; silent < 10 && i < 100; i++ {
				if i < words {
					mesh.say(loud)
				}

				if kind := src.Next(pcm); kind == voice {
					heard++
					silent = 0
				} else if heard > 0 {
					silent++
				}

				time.Sleep(frameDuration)
			}

			return heard
		}

		require.Equal(t, words, talk())
		src.Discard()
		time.Sleep(time.Second)
		assert.Equal(t, words, talk(), "from the first frame on")
	})
}

// The source never drops what waits while its group talks, or the engine would take the
// silence after it for the end of the talk. Only a backlog that leads to an overflow is cut.
func TestRadioSource_Backlog(t *testing.T) {
	for _, tt := range []struct {
		name    string
		waiting int
		heard   int
	}{
		{name: "at the limit", waiting: 16, heard: 16},
		{name: "over the limit", waiting: 17, heard: 5},
		{name: "overflowed", waiting: 50, heard: 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, rt := newRadioNode(t, 1)
				mesh := startMeshTalker(t, cfg, rt, 0)
				src := cfg.meshSources(rt)[0]

				mesh.burst(tt.waiting-5, quiet)
				mesh.burst(5, loud) // the newest

				pcm := make([]int16, audiopool.FrameSize)

				for i := range tt.heard {
					require.Equal(t, voice, src.Next(pcm), "frame %d", i)

					// The decoder needs a moment to get loud.
					if newest := i - (tt.heard - 5); newest != 0 {
						require.Equal(t, newest > 0, isLoud(pcm), "frame %d", i)
					}
				}

				mesh.burst(3, loud)
				assert.Equal(t, repeat(voice, 3), next(src, 3), "the talk goes on without a gap")
			})
		})
	}
}

// In the tick after a stall the engine takes five frames, which is all that a cut leaves.
// From then on every packet comes just after its turn. The engine takes 200 ms without
// voice for the end of the talk, and it must not come to that.
func TestRadioSource_LatePacketsAfterBacklog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, rt := newRadioNode(t, 1)
		mesh := startMeshTalker(t, cfg, rt, 0)
		src := cfg.meshSources(rt)[0]

		mesh.burst(17, loud)
		require.Equal(t, repeat(voice, 5), next(src, 5))

		silent := 0
		for next(src, 1)[0] != voice {
			silent++
			require.Less(t, silent, 10)
			mesh.say(loud)
			time.Sleep(frameDuration)
		}

		for range 50 {
			mesh.say(loud)
			time.Sleep(frameDuration)
			require.Equal(t, repeat(voice, 1), next(src, 1))
		}
	})
}

// The last word of a talk comes after a gap. When the reader gets there, more than 200 ms
// have passed since the last packet, but it is there and is heard.
func TestRadioSource_LastWordBehindGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, rt := newRadioNode(t, 1)
		mesh := startMeshTalker(t, cfg, rt, 0)
		src := cfg.meshSources(rt)[0]

		mesh.burst(5, loud)
		mesh.lose(8)
		mesh.burst(2, loud)

		var heard []int

		for i := range 20 {
			if next(src, 1)[0] == voice {
				heard = append(heard, i)
			}

			time.Sleep(frameDuration)
		}

		assert.Equal(t, []int{0, 1, 2, 3, 4, 13, 14}, heard)
	})
}

// A pause between two talks is no loss on the link, whether the engine empties the source
// in it, as it does after 200 ms, or not.
func TestRadioSource_PauseIsNoLoss(t *testing.T) {
	for _, pause := range []time.Duration{60 * time.Millisecond, 300 * time.Millisecond, 1900 * time.Millisecond} {
		for _, discard := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, discard %t", pause, discard), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					cfg, rt := newRadioNode(t, 1)
					mesh := startMeshTalker(t, cfg, rt, 0)
					src := cfg.meshSources(rt)[0]
					heard := 0

					talk := func() {
						for range 30 {
							mesh.say(loud)

							if next(src, 1)[0] == voice {
								heard++
							}

							time.Sleep(frameDuration)
						}
					}

					talk()

					for range pause / frameDuration {
						next(src, 1)
						time.Sleep(frameDuration)
					}

					if discard {
						src.Discard()
					}

					talk() // the numbers go on
					require.Greater(t, heard, 40)

					var counters rtp.JitterBufferSnapshot

					rt.Ports[0].radioJitter.Snapshot(&counters)

					counters.IdleResets = 0 // the longest one can be over 2 s for the buffer
					assert.Zero(t, counters)
				})
			})
		}
	}
}

// ─── Headset to radio ────────────────────────────────────────────────────────

func TestHeadsetSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, rt := newRadioNode(t, 2)
		_, deps := openHeadset(t, cfg, rt)
		require.NotNil(t, deps.OnFrame)

		src := cfg.headsetSource(rt)
		pcm := make([]int16, audiopool.FrameSize)

		say := func(values ...int16) {
			for _, v := range values {
				deps.OnFrame(flatFrame(v))
			}
		}
		listen := func() (heard []int16) {
			for src.Next(pcm) == voice {
				heard = append(heard, flatValue(t, pcm))
			}

			return heard
		}

		rt.ActiveChannel.Store(2)
		assert.Equal(t, 2, src.Talkgroup(), "the active one")

		assert.Empty(t, listen())
		say(1, 2, 3)
		assert.Equal(t, []int16{1, 2, 3}, listen())

		say(4, 5)
		src.Discard()
		say(6)
		assert.Equal(t, []int16{6}, listen())

		// No talk group has sending on.
		rt.Ports[0].SendEnabled.Store(false)
		rt.Ports[1].SendEnabled.Store(false)
		say(7, 8)
		assert.Empty(t, listen())
		rt.Ports[1].SendEnabled.Store(true)
		assert.Empty(t, listen(), "nothing was held back")

		// No device.
		rt.setDeviceOn(false)
		say(9)
		assert.Equal(t, none, src.Next(pcm))
		rt.radio.deviceOn.Store(true) // without the Clear in setDeviceOn
		assert.Empty(t, listen(), "nothing was queued")

		say(10)
		rt.setDeviceOn(true)
		assert.Empty(t, listen(), "the next device does not get what waited for the last one")
	})
}

// The hook runs in the microphone's callback with txMu held. If it waited until the device
// has taken a frame, a slow device would hold up the headset's talk on the mesh.
func TestHeadsetSource_NobodyListens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, rt := newRadioNode(t, 1)
		_, deps := openHeadset(t, cfg, rt)
		src := cfg.headsetSource(rt)
		pcm := make([]int16, audiopool.FrameSize)

		for i := range int16(2*roapi.QueueFrames + 5) {
			done := make(chan struct{})

			go func() {
				defer close(done)

				deps.OnFrame(flatFrame(i))
			}()

			synctest.Wait()

			select {
			case <-done:
			default:
				src.Next(pcm) // makes room, so that the goroutine can end
				<-done
				t.Fatalf("frame %d had to wait", i)
			}
		}

		for i := range int16(roapi.QueueFrames) {
			require.Equal(t, voice, src.Next(pcm))
			assert.Equal(t, roapi.QueueFrames+5+i, flatValue(t, pcm), "the newest ones are kept")
		}

		assert.Equal(t, none, src.Next(pcm))
	})
}

// From the microphone to the radio with a real encoder: only while the button is down,
// after the gain, and the mesh gets the same frames.
func TestHeadsetSource_FromTheMicrophone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, rt := newRadioNode(t, 1)
		cfg.MicGain = 2
		mic, _ := openHeadset(t, cfg, rt)
		src := cfg.headsetSource(rt)
		pcm := make([]int16, audiopool.FrameSize)
		sender := rt.Ports[0].RTPSess.(*mockRTPSender)

		speak := func(frames int) {
			for range frames {
				require.NoError(t, mic.Start())
				synctest.Wait()
			}
		}

		speak(2)
		assert.Equal(t, none, src.Next(pcm))

		cfg.handlePTTEvent(rt, control.PTTDown)
		speak(2)
		assert.Equal(t, voice, src.Next(pcm))
		assert.Equal(t, int16(2*micSample), flatValue(t, pcm))
		assert.Equal(t, repeat(voice, 1), next(src, 1))
		assert.Equal(t, repeat(none, 1), next(src, 1))
		assert.Len(t, sender.Payloads, 2)

		cfg.handlePTTEvent(rt, control.PTTUp)
		speak(2)
		assert.Equal(t, none, src.Next(pcm))

		// While the device talks, not one frame of the headset gets into the encoder.
		require.True(t, rt.claimTx(talkerDevice))
		mic.SetTxEnabled(true)
		speak(2)
		assert.Equal(t, none, src.Next(pcm))
		assert.Len(t, sender.Payloads, 2)
	})
}

// ─── Radio to headset ────────────────────────────────────────────────────────

func TestPlayout_RadioInHeadset(t *testing.T) {
	const nowhere = -1

	for _, tt := range []struct {
		change func(*CommsRuntime)
		name   string
		active int32
		port   int
	}{
		{name: "active group", active: 2, port: 1, change: func(*CommsRuntime) {}},
		{name: "active group not running", active: 2, port: 0, change: func(rt *CommsRuntime) { require.NoError(t, rt.Ports[1].stopPlayback()) }},
		{name: "active group without a stream", active: 2, port: 0, change: func(rt *CommsRuntime) { rt.Ports[1].clearPlaybackStream() }},
		{name: "active group with receive off", active: 2, port: 0, change: func(rt *CommsRuntime) { rt.Ports[1].ReceiveEnabled.Store(false) }},
		{name: "first one not running either", active: 2, port: 2, change: func(rt *CommsRuntime) {
			rt.Ports[1].ReceiveEnabled.Store(false)
			require.NoError(t, rt.Ports[0].stopPlayback())
		}},
		{name: "no active group", active: 0, port: 0, change: func(*CommsRuntime) {}},
		{name: "active group that the node does not have", active: 9, port: 0, change: func(*CommsRuntime) {}},
		{name: "receive only", active: 2, port: 1, change: func(rt *CommsRuntime) { rt.Ports[1].SendEnabled.Store(false) }},
		// A stream may still run then, woken for a tone.
		{name: "receive off everywhere", active: 2, port: nowhere, change: func(rt *CommsRuntime) {
			for _, pc := range rt.Ports {
				pc.ReceiveEnabled.Store(false)
			}
		}},
		{name: "nothing running", active: 2, port: nowhere, change: func(rt *CommsRuntime) {
			for _, pc := range rt.Ports {
				require.NoError(t, pc.stopPlayback())
			}
		}},
	} {
		// The same during the talk and for what is left after it.
		for _, talking := range []bool{true, false} {
			t.Run(tt.name, func(t *testing.T) {
				cfg, rt := newRadioNode(t, 3)
				rt.ActiveChannel.Store(tt.active)
				tt.change(rt)

				require.True(t, rt.claimTx(talkerDevice))

				speaker := cfg.headsetSpeaker(rt)
				for v := range int16(3) {
					assert.Equal(t, tt.port == nowhere, speaker.Put(flatFrame(v+1)), "dropped")
				}

				if !talking {
					rt.releaseTx(talkerDevice)
					speaker.Finish()
				}

				for i := range rt.Ports {
					want := []int16{0, 0, 0, 0}
					if i == tt.port {
						want = []int16{1, 2, 3, 0}
					}

					assert.Equal(t, want, hear(t, cfg, rt, i, 4), "port %d", i)
				}
			})
		}
	}
}

func TestHeadsetSpeaker(t *testing.T) {
	cfg, rt := newRadioNode(t, 1)
	speaker := cfg.headsetSpeaker(rt)

	// Fewer than three frames only play once the talk is over.
	assert.False(t, speaker.Put(flatFrame(1)))
	assert.Equal(t, []int16{0}, hear(t, cfg, rt, 0, 1))
	speaker.Finish()
	assert.Equal(t, []int16{1, 0}, hear(t, cfg, rt, 0, 2))

	// Nobody plays them: at most 200 ms wait.
	for v := range int16(roapi.QueueFrames) {
		assert.False(t, speaker.Put(flatFrame(v)))
	}

	assert.True(t, speaker.Put(flatFrame(99)), "the oldest was dropped")
	assert.Equal(t, []int16{1, 2}, hear(t, cfg, rt, 0, 2))

	// Without a headset nothing is kept, and nothing counts as dropped.
	rt.setHeadsetOn(false)
	assert.False(t, speaker.Put(flatFrame(5)))
	rt.radio.headsetOn.Store(true) // without the Clear in setHeadsetOn
	speaker.Finish()
	assert.Equal(t, []int16{0}, hear(t, cfg, rt, 0, 1))
}

// Receive is turned off for every group and on again. What the headset did not play in
// between must not come out then.
func TestPlayout_RadioNotLateAfterReceiveOff(t *testing.T) {
	for _, tt := range []struct {
		name  string
		ended bool // the talk, before receive goes off
	}{
		{name: "talk goes on"},
		{name: "talk has ended", ended: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, rt := newRadioNode(t, 2)
			svc := &Service{Cfg: cfg, Rt: rt}
			speaker := cfg.headsetSpeaker(rt)

			require.True(t, rt.claimTx(talkerDevice))
			require.NoError(t, svc.EnableTalkGroupReceive(1, false))

			for v := range int16(5) {
				require.False(t, speaker.Put(flatFrame(v+1)))
			}

			if tt.ended {
				rt.releaseTx(talkerDevice)
				speaker.Finish()
			}

			require.NoError(t, svc.EnableTalkGroupReceive(0, false))

			if !tt.ended {
				assert.True(t, speaker.Put(flatFrame(50)))
				assert.True(t, speaker.Put(flatFrame(51)))
			}

			require.NoError(t, svc.EnableTalkGroupReceive(0, true))
			assert.Equal(t, []int16{0, 0}, hear(t, cfg, rt, 0, 2))

			// The rest of the talk, or the next one, is heard from its start.
			for v := range int16(3) {
				assert.False(t, speaker.Put(flatFrame(v+7)))
			}

			assert.Equal(t, []int16{7, 8, 9}, hear(t, cfg, rt, 0, 3))
		})
	}
}

// The same when receive goes off while the engine is in the middle of a Put. Whichever
// comes first, nothing stays in the queue.
func TestPlayout_RadioNotLateAfterRace(t *testing.T) {
	cfg, rt := newRadioNode(t, 1)
	svc := &Service{Cfg: cfg, Rt: rt}
	speaker := cfg.headsetSpeaker(rt)
	frame, pcm := deviceFrame(), make([]int16, audiopool.FrameSize)

	var (
		callbacks sync.WaitGroup
		done      atomic.Bool
		late      atomic.Bool
	)

	// The callbacks of other streams. One frame alone does not play yet, so they take
	// nothing, but they keep the queue's lock busy. That makes the Put wait for it, and
	// then receive can go off in the middle.
	for range 4 {
		callbacks.Go(func() {
			own := make([]int16, audiopool.FrameSize)
			for !done.Load() {
				if rt.radio.speaker.Get(own) {
					late.Store(true)
				}

				runtime.Gosched() // or the other goroutines wait very long on one or two processors
			}
		})
	}

	for range 3000 {
		require.NoError(t, svc.EnableTalkGroupReceive(0, true))

		var (
			wg    sync.WaitGroup
			ready atomic.Int32
		)

		for _, step := range []func(){
			func() { speaker.Put(frame) },
			func() { assert.NoError(t, svc.EnableTalkGroupReceive(0, false)) },
		} {
			wg.Go(func() {
				for ready.Add(1); ready.Load() < 2; {
					runtime.Gosched()
				}

				step()
			})
		}

		wg.Wait()
		speaker.Finish() // so that a single frame would play

		if rt.radio.speaker.Get(pcm) {
			late.Store(true)
		}

		if late.Load() {
			break
		}
	}

	done.Store(true)
	callbacks.Wait()
	assert.False(t, late.Load())
}

// Another talk group is chosen. The end of the device's talk plays on, in the new group's
// stream.
func TestPlayout_RadioFollowsTheTalkGroup(t *testing.T) {
	cfg, rt := newRadioNode(t, 3)
	svc := &Service{Cfg: cfg, Rt: rt}
	speaker := cfg.headsetSpeaker(rt)

	require.NoError(t, svc.SelectTalkGroup(1, talkgroup.SourceRPC))
	require.True(t, rt.claimTx(talkerDevice))

	for v := range int16(5) {
		require.False(t, speaker.Put(flatFrame(v+1)))
	}

	rt.releaseTx(talkerDevice)
	speaker.Finish()

	assert.Equal(t, []int16{1, 2}, hear(t, cfg, rt, 0, 2))
	require.NoError(t, svc.SelectTalkGroup(3, talkgroup.SourceRPC))
	assert.Equal(t, []int16{0}, hear(t, cfg, rt, 0, 1))
	assert.Equal(t, []int16{3, 4, 5, 0}, hear(t, cfg, rt, 2, 4))
}

// The same in the middle of the device's talk. Until the new group's stream runs, no stream
// plays the device. A frame that comes then is dropped, and what waited with it.
func TestPlayout_TalkGroupChangesDuringDeviceTalk(t *testing.T) {
	for _, tt := range []struct {
		name  string
		early int // frames that come while the stream starts
		want  []int16
	}{
		{name: "stream starts between two frames", want: []int16{3, 4, 5, 101, 102, 103, 0}},
		{name: "stream takes longer", early: 2, want: []int16{101, 102, 103, 0}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, rt := newRadioNode(t, 3)
			svc := &Service{Cfg: cfg, Rt: rt}
			speaker := cfg.headsetSpeaker(rt)

			require.NoError(t, svc.SelectTalkGroup(1, talkgroup.SourceRPC))
			rt.Ports[2].setPlaybackStream(&fakeCallbackStream{starting: func() {
				for range tt.early {
					assert.True(t, speaker.Put(flatFrame(50)))
				}
			}})
			require.True(t, rt.claimTx(talkerDevice))

			for v := range int16(5) {
				require.False(t, speaker.Put(flatFrame(v+1)))
			}

			require.Equal(t, []int16{1, 2}, hear(t, cfg, rt, 0, 2))
			require.NoError(t, svc.SelectTalkGroup(3, talkgroup.SourceRPC))

			for v := range int16(3) {
				require.False(t, speaker.Put(flatFrame(v+101)))
			}

			assert.Equal(t, []int16{0}, hear(t, cfg, rt, 0, 1))
			assert.Equal(t, tt.want, hear(t, cfg, rt, 2, len(tt.want)))
		})
	}
}

// ─── The speaker during a talk ───────────────────────────────────────────────

func TestPlayout_DrainsMeshDuringDeviceTalk(t *testing.T) {
	for _, tt := range []struct {
		name     string
		port     int // where the mesh talks; the device plays on port 0
		send     bool
		hearsAll bool // the mesh is heard during the device's talk as well
	}{
		{name: "on the stream that plays the device", port: 0, send: true},
		{name: "on that stream, receive only", port: 0, send: false},
		{name: "on another stream", port: 1, send: true},
		{name: "on another stream, receive only", port: 1, send: false, hearsAll: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg, rt := newRadioNode(t, 2)
				rt.Ports[tt.port].SendEnabled.Store(tt.send)
				mesh := startMeshTalker(t, cfg, rt, tt.port)
				speaker := cfg.headsetSpeaker(rt)

				require.True(t, rt.claimTx(talkerDevice))

				// 1 s in which both talk. The mesh is quiet in this part, so that late
				// frames show. With a constant for the device, its frames can be told too.
				device, others := 0, 0

				for range 50 {
					mesh.say(quiet)
					speaker.Put(flatFrame(deviceSample))

					for i := range rt.Ports {
						if out := play(cfg, rt, i); out[0] == deviceSample {
							require.Zero(t, i)

							device++
						} else if i == tt.port && !isAllZero(out) {
							others++
						}
					}

					time.Sleep(frameDuration)
				}

				assert.Equal(t, 48, device, "all but the two that still wait")

				if !tt.hearsAll {
					assert.False(t, rt.Ports[tt.port].Jitter.Flush(), "nothing waits")
					assert.Zero(t, others)
				}

				rt.releaseTx(talkerDevice)
				speaker.Finish()

				// The mesh talk goes on, loud from here. The two frames of the device play
				// first. Then the buffer fills, and from then on every frame is heard.
				heard := make([]bool, 0, 30)

				for range 30 {
					mesh.say(loud)

					out := play(cfg, rt, tt.port)
					if tt.port == 1 {
						play(cfg, rt, 0)
					}

					heard = append(heard, out[0] != deviceSample && isLoud(out))

					time.Sleep(frameDuration)
				}

				silent := 0
				for silent < len(heard) && !heard[silent] {
					silent++
				}

				assert.LessOrEqual(t, silent, 2+rtp.PrebufferPackets, "the rest of the talk starts at once")
				assert.NotContains(t, heard[silent:], false, "and has no gaps")

				// How much still waits is how late the talk is.
				waiting := 0

				for payload, _, _ := rt.Ports[tt.port].Jitter.PopReady(); payload != nil; payload, _, _ = rt.Ports[tt.port].Jitter.PopReady() {
					waiting++
				}

				assert.Equal(t, rtp.PrebufferPackets-1, waiting, "no later than any talk")
			})
		})
	}
}

// Everything that a port may play, for every talker. Broadcasting changes a moment after
// the holder, so either value must give the same.
func TestPlayout_WhoIsHeard(t *testing.T) {
	const mesh, radio, silence = "mesh", "radio", "silence"

	for _, tt := range []struct {
		name    string
		want    string
		holder  talker
		send    bool // on the port
		off     bool // receive, on the port; the stream may still run then, for a tone
		queued  bool // a frame of the device waits
		touched bool // the mesh frames that wait are gone afterwards
	}{
		{name: "nobody", holder: talkerNobody, send: true, want: mesh},
		{name: "nobody, end of the device's talk", holder: talkerNobody, send: true, queued: true, want: radio, touched: true},
		{name: "nobody, receive off", holder: talkerNobody, send: true, off: true, want: silence},
		{name: "device", holder: talkerDevice, send: true, queued: true, want: radio, touched: true},
		{name: "device, receive off", holder: talkerDevice, send: true, off: true, queued: true, want: silence, touched: true},
		{name: "device, nothing queued", holder: talkerDevice, send: true, want: silence, touched: true},
		{name: "device, receive only", holder: talkerDevice, queued: true, want: radio, touched: true},
		{name: "device, receive only, nothing queued", holder: talkerDevice, want: mesh},
		{name: "headset", holder: talkerHeadset, send: true, want: silence},
		{name: "headset, device's frames queued", holder: talkerHeadset, send: true, queued: true, want: silence},
		{name: "headset, receive only", holder: talkerHeadset, want: mesh},
		{name: "headset, receive only, device's frames queued", holder: talkerHeadset, queued: true, want: mesh},
	} {
		for _, broadcasting := range []bool{false, true} {
			t.Run(tt.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					cfg, rt := newRadioNode(t, 1)
					pc := rt.Ports[0]
					talker := startMeshTalker(t, cfg, rt, 0)

					pc.SendEnabled.Store(tt.send)

					talker.burst(10, loud)
					play(cfg, rt, 0) // a decoder that starts needs a moment to get loud

					if tt.queued {
						for range 3 {
							rt.radio.speaker.Put(flatFrame(deviceSample))
						}
					}

					pc.ReceiveEnabled.Store(!tt.off)
					rt.txHolder.Store(uint32(tt.holder))
					rt.Broadcasting.Store(broadcasting)

					heard := mesh
					if out := play(cfg, rt, 0); isAllZero(out) {
						heard = silence
					} else if out[0] == deviceSample {
						heard = radio
					}

					assert.Equal(t, tt.want, heard)

					left := 0

					for payload, _, _ := pc.Jitter.PopReady(); payload != nil; payload, _, _ = pc.Jitter.PopReady() {
						left++
					}

					want := 9
					if tt.touched {
						want = 0
					} else if tt.want == mesh {
						want--
					}

					assert.Equal(t, want, left)
				})
			})
		}
	}
}

// While the headset transmits, everything stays as it is without ROAPI.
func TestPlayout_HeadsetTalkKeepsToday(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg, rt := newRadioNode(t, 1)
		mesh := startMeshTalker(t, cfg, rt, 0)
		stream := &mockStream{}
		rt.SetBroadcast(stream)

		mesh.burst(8, loud)
		play(cfg, rt, 0)
		rt.RemoteRxActive.Store(false)

		cfg.beginTransmission(rt)
		require.True(t, stream.txEnabledLatest)

		for range 20 {
			require.True(t, isAllZero(play(cfg, rt, 0)))
		}

		cfg.endTransmission(rt)

		for i := range 7 {
			require.True(t, isLoud(play(cfg, rt, 0)), "frame %d was still there", i)
		}
	})
}

// ─── The headset starts to transmit ──────────────────────────────────────────

// The device has just stopped talking, and its last frames still wait, when the button
// goes down. None of them plays from then on, neither into the open microphone nor after
// the release. The last one that did play has left the speaker before the microphone opens.
func TestHeadsetPress_ClearsRadioFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const latency = 60 * time.Millisecond // of the sound card

		cfg, rt := newRadioNode(t, 1)
		cfg.PttStartDelayMs = 0
		rt.PlaybackOutputLatency = latency

		mic := &fakeBroadcastCapture{}
		rt.SetBroadcast(mic)

		// The sound card asks for a frame every 20 ms, and a tone goes first, as in the
		// real callback.
		type heard struct {
			at    time.Time
			value int16
		}

		var (
			mu     sync.Mutex // protects played
			played []heard
		)

		card := time.NewTicker(frameDuration)
		stop := make(chan struct{})

		var callback sync.WaitGroup

		callback.Go(func() {
			for {
				select {
				case <-stop:
					return
				case <-card.C:
				}

				var out []int16
				select {
				case out = <-rt.Ports[0].PlaybackBuffer:
				default:
					out = play(cfg, rt, 0)
				}

				mu.Lock()

				played = append(played, heard{at: time.Now(), value: out[0]})
				mu.Unlock()
			}
		})

		require.True(t, rt.claimTx(talkerDevice))

		speaker := cfg.headsetSpeaker(rt)
		for range roapi.QueueFrames {
			speaker.Put(flatFrame(deviceSample))
		}

		rt.releaseTx(talkerDevice)
		speaker.Finish()
		time.Sleep(3*frameDuration + frameDuration/2)

		pressed := time.Now()

		cfg.handlePTTEvent(rt, control.PTTDown)
		time.Sleep(50 * time.Millisecond)
		cfg.handlePTTEvent(rt, control.PTTUp)
		time.Sleep(200 * time.Millisecond) // less than it takes for the queue to give up on them
		close(stop)
		callback.Wait()

		var (
			last  time.Time
			tones []int16
		)

		for _, h := range played {
			switch h.value {
			case deviceSample:
				last = h.at
			case 0:
			default:
				tones = append(tones, h.value)
			}
		}

		require.False(t, last.IsZero(), "the end of the talk does play")
		assert.True(t, last.Before(pressed), "not after the press")
		assert.Equal(t, []int16{-1, -2}, tones, "the tones are not affected")

		opened := mic.openedAt()
		assert.GreaterOrEqual(t, opened.Sub(last), latency+frameDuration, "it is out of the speaker by then")
	})
}

// The device has just begun to talk when the button is pressed. The press is refused, and the
// headset hears all of the device's talk.
func TestHeadsetPress_RefusedKeepsRadioFrames(t *testing.T) {
	for _, broadcasting := range []bool{false, true} { // false for a moment, see transmitting
		cfg, rt := newRadioNode(t, 1)
		speaker := cfg.headsetSpeaker(rt)
		mic := &fakeBroadcastCapture{}
		rt.SetBroadcast(mic)

		require.True(t, rt.claimTx(talkerDevice))
		rt.Broadcasting.Store(broadcasting)

		for v := range int16(3) {
			require.False(t, speaker.Put(flatFrame(v+1)))
		}

		cfg.beginTransmission(rt)

		assert.Equal(t, talkerDevice, rt.transmitting())
		assert.False(t, mic.open.Load())
		assert.Equal(t, []int16{1, 2, 3, 0}, hear(t, cfg, rt, 0, 4))
	}
}

// fakeBroadcastCapture is a microphone that remembers when it was last opened for
// transmission.
type fakeBroadcastCapture struct {
	mockStream

	opened atomic.Int64
	open   atomic.Bool
}

func (f *fakeBroadcastCapture) SetTxEnabled(on bool) {
	f.open.Store(on)

	if on {
		f.opened.Store(time.Now().UnixNano())
	}
}

func (f *fakeBroadcastCapture) openedAt() time.Time { return time.Unix(0, f.opened.Load()) }

// ─── A device or a headset comes and goes ────────────────────────────────────

func TestSetDeviceOnAndHeadsetOn(t *testing.T) {
	for _, on := range []bool{true, false} {
		_, rt := newRadioNode(t, 2)
		pcm := make([]int16, audiopool.FrameSize)

		fill := func() {
			for _, pc := range rt.Ports {
				require.True(t, pc.Jitter.Push(1, []byte{1}))
				require.True(t, pc.radioJitter.Push(1, []byte{1}))
			}

			rt.radio.mic.Put(flatFrame(1))

			for range 3 {
				rt.radio.speaker.Put(flatFrame(1))
			}
		}

		fill()
		rt.setDeviceOn(on)
		assert.Equal(t, on, rt.radio.deviceOn.Load())
		assert.True(t, rt.radio.headsetOn.Load())
		assert.False(t, rt.radio.mic.Get(pcm))
		assert.True(t, rt.radio.speaker.Get(pcm), "the headset still plays")

		for _, pc := range rt.Ports {
			assert.False(t, pc.radioJitter.Flush())
			assert.True(t, pc.Jitter.Flush(), "the headset still plays")
		}

		rt.setDeviceOn(true)
		fill()
		rt.setHeadsetOn(on)
		assert.Equal(t, on, rt.radio.headsetOn.Load())
		assert.True(t, rt.radio.deviceOn.Load())
		assert.False(t, rt.radio.speaker.Get(pcm))
		assert.True(t, rt.radio.mic.Get(pcm), "the device still listens")

		for _, pc := range rt.Ports {
			assert.False(t, pc.Jitter.Flush())
			assert.True(t, pc.radioJitter.Flush(), "the device still listens")
		}
	}
}

// Whoever sees the switch on may deliver at once, and that must stay. If the switch came
// first, emptying the buffers after it would take it away.
func TestSetDeviceOnAndHeadsetOn_KeepsWhatComesNext(t *testing.T) {
	_, rt := newRadioNode(t, 3)
	last := rt.Ports[2] // the last one to be emptied
	frame, pcm := flatFrame(1), make([]int16, audiopool.FrameSize)

	for _, tt := range []struct {
		name   string
		set    func(on bool)
		on     *atomic.Bool
		jitter *rtp.JitterBuffer
		queue  *roapi.FrameQueue
	}{
		{name: "device", set: rt.setDeviceOn, on: &rt.radio.deviceOn, jitter: last.radioJitter, queue: rt.radio.mic},
		{name: "headset", set: rt.setHeadsetOn, on: &rt.radio.headsetOn, jitter: last.Jitter, queue: rt.radio.speaker},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				others sync.WaitGroup
				done   atomic.Bool
			)

			// They keep the queue's lock busy, so that emptying it takes long enough for a
			// frame to come in between. Finish takes nothing out.
			for range 4 {
				others.Go(func() {
					for !done.Load() {
						tt.queue.Finish()
						runtime.Gosched() // or the test takes minutes on one processor
					}
				})
			}

			defer others.Wait()
			defer done.Store(true)

			for round := range 1000 {
				tt.set(false)

				var (
					deliver sync.WaitGroup
					ready   atomic.Bool
				)

				deliver.Go(func() {
					for ready.Store(true); !tt.on.Load(); {
						runtime.Gosched()
					}

					tt.queue.Put(frame)
					tt.jitter.Push(1, []byte{1})
				})

				for !ready.Load() {
					runtime.Gosched()
				}

				tt.set(true)
				deliver.Wait()
				tt.queue.Finish()
				require.True(t, tt.queue.Get(pcm), "round %d", round)
				require.True(t, tt.jitter.Flush(), "round %d", round)
			}
		})
	}
}

// A port that can only send has none of the buffers.
func TestSetDeviceOnAndHeadsetOn_SendOnlyPort(t *testing.T) {
	cfg, rt := newRadioNode(t, 2)
	rt.Ports[0] = &PortChannel{RTPSess: &mockRTPSender{}}

	for _, on := range []bool{false, true} {
		rt.setDeviceOn(on)
		rt.setHeadsetOn(on)
	}

	assert.Len(t, cfg.meshSources(rt), 1)
}

// ─── The audio callback ──────────────────────────────────────────────────────

// fakeCallbackStream is a sound card. Like a real one it takes time to start, and waits in
// Stop until the callback that runs right then has returned.
type fakeCallbackStream struct {
	fakeAudioStream

	starting func() // runs meanwhile, when set
	stopping func()
}

func (f *fakeCallbackStream) Start() error {
	if f.starting != nil {
		f.starting()
	}

	return f.fakeAudioStream.Start()
}

func (f *fakeCallbackStream) Stop() error {
	if f.stopping != nil {
		f.stopping()
	}

	return f.fakeAudioStream.Stop()
}

// A callback must take no lock that is held while someone waits for the callback, and not
// txMu, which is held while a frame is encoded and sent.
func TestPlayout_WaitsForNobody(t *testing.T) {
	cfg, rt := newRadioNode(t, 2)
	pc := rt.Ports[0]

	callback := func() {
		done := make(chan struct{})

		go func() {
			defer close(done)

			play(cfg, rt, 0)
			play(cfg, rt, 1)
		}()

		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("the callback waits for a lock")
		}
	}

	pc.setPlaybackStream(&fakeCallbackStream{stopping: callback})
	pc.markPlaybackRunning()

	require.NoError(t, pc.stopPlayback())
	assert.False(t, pc.playbackIsRunning())

	require.True(t, rt.claimTx(talkerDevice))
	rt.txMu.Lock()
	callback()
	rt.txMu.Unlock()
}

// The callback for the device's voice, while a mesh packet arrives with every frame. During
// the headset's talk the packets replace each other, and otherwise they are dropped.
func TestPlayout_ZeroAlloc(t *testing.T) {
	cfg, rt := newRadioNode(t, 3)
	require.NoError(t, rt.Ports[2].stopPlayback())

	speaker := cfg.headsetSpeaker(rt)
	frame := deviceFrame()
	out := make([]int16, audiopool.FrameSize)
	packet := make([]byte, 100)
	seq := uint16(0)

	for _, tt := range []struct {
		name   string
		holder talker
		active int32
		want   int16
	}{
		{name: "device talks", holder: talkerDevice, active: 1, want: deviceSample},
		{name: "device talks, active group not running", holder: talkerDevice, active: 3, want: deviceSample},
		{name: "device talks, no active group", holder: talkerDevice, active: 0, want: deviceSample},
		{name: "end of its talk", holder: talkerNobody, active: 1, want: deviceSample},
		{name: "headset talks", holder: talkerHeadset, active: 1, want: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rt.ActiveChannel.Store(tt.active)
			rt.txHolder.Store(uint32(tt.holder))

			for range 3 {
				speaker.Put(frame)
			}

			assert.Zero(t, testing.AllocsPerRun(100, func() {
				speaker.Put(frame)
				require.True(t, rt.Ports[0].Jitter.Push(seq, packet))

				seq++

				for _, pc := range rt.Ports {
					cfg.playoutOneFrame(pc, rt, pc.Jitter, out)

					if pc == rt.Ports[0] && out[0] != tt.want {
						t.Errorf("played %d", out[0])
					}
				}
			}))
		})
	}
}

// Everything that runs 50 times a second for the device, while it hears nothing, a
// headset, or itself.
func TestRadioSources_ZeroAlloc(t *testing.T) {
	cfg, rt := newRadioNode(t, 2)
	headset, mesh, speaker := cfg.headsetSource(rt), cfg.meshSources(rt), cfg.headsetSpeaker(rt)
	frame, pcm := deviceFrame(), make([]int16, audiopool.FrameSize)

	assert.Zero(t, testing.AllocsPerRun(100, func() {
		rt.radio.hearMicrophone(frame)

		if headset.Next(pcm) != voice {
			t.Error("not heard")
		}

		headset.Discard()

		for _, src := range mesh {
			src.Next(pcm)
			src.Discard()
		}

		speaker.Put(frame)
		speaker.Finish()
	}))
}

// ─── With the engine ─────────────────────────────────────────────────────────

// fakeStallingSource holds the engine up for as long as stall says, once. While someone else
// talks, the engine calls Discard and not Next.
type fakeStallingSource struct{ stall atomic.Int64 }

func (s *fakeStallingSource) Talkgroup() int { return 0 }
func (s *fakeStallingSource) Discard()       { time.Sleep(time.Duration(s.stall.Swap(0))) }
func (s *fakeStallingSource) Next([]int16) roapi.FrameKind {
	s.Discard()

	return none
}

// radioClient is a connected device that keeps what it gets.
type radioClient struct {
	session *roapi.Session

	mu  sync.Mutex // protects log
	log []roapi.NodeMessage
}

// take returns what has come since the last call, without the heartbeats. PCM is not kept.
func (c *radioClient) take() []roapi.NodeMessage {
	synctest.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()

	log := c.log
	c.log = nil

	return log
}

func count(log []roapi.NodeMessage, kind roapi.Kind) (n int) {
	for _, m := range log {
		if m.Kind == kind {
			n++
		}
	}

	return n
}

// connectDevice runs an engine over the node's audio paths, wired as ROAPI will be, and
// connects a device to it. Only for use in a synctest bubble.
func connectDevice(t *testing.T, cfg *CommsConfig, rt *CommsRuntime, more ...roapi.Source) *radioClient {
	t.Helper()

	engine := roapi.New(roapi.Deps{
		Log:       zerolog.Nop(),
		Headset:   cfg.headsetSource(rt),
		Speaker:   cfg.headsetSpeaker(rt),
		Mesh:      append(cfg.meshSources(rt), more...),
		MeshBusy:  func() bool { return false },
		CanSend:   func() bool { return cfg.canSend(rt) },
		Claim:     func() bool { return rt.claimTx(talkerDevice) },
		Release:   func() { rt.releaseTx(talkerDevice) },
		Send:      func(pcm []int16) error { return cfg.sendDeviceFrame(rt, pcm) },
		Connected: rt.setDeviceOn,
		MaxTalk:   time.Minute,
	})

	var running sync.WaitGroup

	running.Go(func() { engine.Run(t.Context()) })

	session, err := engine.Connect(roapi.Device{Name: "test"})
	require.NoError(t, err)

	c := &radioClient{session: session}

	running.Go(func() {
		for {
			m, nextErr := session.Next(t.Context())
			if nextErr != nil {
				return
			}

			m.Release()
			m.PCM = nil

			if m.Kind != roapi.KindHeartbeat {
				c.mu.Lock()
				c.log = append(c.log, m)
				c.mu.Unlock()
			}
		}
	})
	t.Cleanup(running.Wait) // t.Context is done by then

	session.Activate()
	synctest.Wait()

	return c
}

func (c *radioClient) deliver(t *testing.T, m roapi.DeviceMessage) {
	t.Helper()
	require.NoError(t, c.session.Deliver(t.Context(), m))
}

// A slow node: the engine is held up again and again, more than a second altogether. The
// talk goes on, and the device does not hear it later and later.
func TestRadioSource_TalkSurvivesStalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const (
			stalls = 12
			stall  = 200 * time.Millisecond // of which the engine makes up for 100 ms
		)

		cfg, rt := newRadioNode(t, 1)
		mesh := startMeshTalker(t, cfg, rt, 0)
		slow := &fakeStallingSource{}
		device := connectDevice(t, cfg, rt, slow)

		for range stalls {
			slow.stall.Store(int64(stall))

			for range 25 {
				mesh.say(loud)
				time.Sleep(frameDuration)
			}
		}

		log := device.take()
		assert.Equal(t, 1, count(log, roapi.KindTalkStart))
		assert.Zero(t, count(log, roapi.KindTalkEnd))

		// Each stall costs the 5 frames that the engine does not make up for. The start of
		// the talk costs a prebuffer. So may every cut, and there is one for every three
		// stalls at most, because from 5 frames to more than 16 it takes three times 5.
		// The order of a packet and a tick at the same moment makes one frame more or less.
		asked := stalls * (25 - 5)
		silent := (1 + stalls/3) * (rtp.PrebufferPackets + 1)
		audio := count(log, roapi.KindAudio)
		assert.LessOrEqual(t, audio, asked+1)
		assert.GreaterOrEqual(t, audio, asked-silent)

		// The talk is over 200 ms after the voice that still waited, which is never more
		// than 16 frames.
		time.Sleep(16*frameDuration + concealRecentWindow + 2*frameDuration)

		log = device.take()
		assert.Equal(t, 1, count(log, roapi.KindTalkEnd))
		assert.Zero(t, count(log, roapi.KindTalkStart))

		// And a reply is heard from its start.
		time.Sleep(time.Second)

		for range 20 {
			mesh.say(loud)
			time.Sleep(frameDuration)
		}

		time.Sleep(time.Second)

		log = device.take()
		assert.Equal(t, 1, count(log, roapi.KindTalkStart))
		assert.GreaterOrEqual(t, count(log, roapi.KindAudio), 20)
	})
}

// A device's talk from its first frame to the last one in the headset.
func TestRadioPath_DeviceTalkInHeadset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const frames = 30

		cfg, rt := newRadioNode(t, 2)
		device := connectDevice(t, cfg, rt)

		device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindTalkStart, TalkID: 1})

		var heard []int16

		for i := range frames + 10 {
			switch {
			case i < frames:
				pcm := make([]byte, 0, roapi.FrameBytes)
				for range roapi.FrameSamples {
					pcm = append(pcm, byte(i+1), 0)
				}

				device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindAudio, TalkID: 1, Sequence: uint32(i), PCM: pcm})
			case i == frames:
				device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindTalkEnd, TalkID: 1})
			}

			synctest.Wait()

			if v := hear(t, cfg, rt, 0, 1)[0]; v != 0 {
				heard = append(heard, v)
			}

			require.Zero(t, hear(t, cfg, rt, 1, 1)[0], "one stream only")
			time.Sleep(frameDuration)
		}

		want := make([]int16, frames)
		for i := range want {
			want[i] = int16(i + 1)
		}

		assert.Equal(t, want, heard)
		assert.Len(t, rt.Ports[0].RTPSess.(*mockRTPSender).Payloads, frames)
		assert.Equal(t, talkerNobody, rt.transmitting())
	})
}

// All goroutines at once, for the race detector: receive loops, sound card, engine, button,
// FEC adapter, and an operator who switches groups while the headset comes and goes. The
// device's voice must never reach the open microphone.
func TestRadioPath_AllAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const length = 5 * time.Second

		cfg, rt := newRadioNode(t, 3)
		svc := &Service{Cfg: cfg, Rt: rt}
		mic := &fakeBroadcastCapture{}
		rt.SetBroadcast(mic)

		device := connectDevice(t, cfg, rt)
		adapter := NewFECAdapter(rt, &fakeAdapterEncoder{}, 20, zerolog.Nop())
		end := time.Now().Add(length)

		var (
			all              sync.WaitGroup
			heardRadio       atomic.Int64
			pressed, granted int
		)

		every := func(d time.Duration, f func(i int)) {
			all.Go(func() {
				for i := 0; time.Now().Before(end); i++ {
					f(i)
					time.Sleep(d)
				}
			})
		}

		for i := range rt.Ports {
			talker := startMeshTalker(t, cfg, rt, i)
			payload := make([]byte, audiopool.EncBufSize)
			n, err := talker.enc.EncodeS16(flatFrame(100), payload)
			require.NoError(t, err)

			data, err := (&pionrtp.Packet{Header: pionrtp.Header{Version: 2}, Payload: payload[:n]}).Marshal()
			require.NoError(t, err)

			every(frameDuration, func(seq int) { // sendPayload would wait for the others
				packet := append([]byte(nil), data...)

				packet[2], packet[3] = byte(seq>>8), byte(seq)

				// With pauses, or the device would never get a turn.
				if time.Until(end)%time.Second < 600*time.Millisecond {
					talker.reader.packets <- mockPacket{data: packet, src: netip.MustParseAddrPort("192.0.2.1:5004")}
				}
			})
			every(frameDuration, func(int) {
				// Closed before the frame is taken and after, so open at no time between, unless
				// it opened and closed again: a press lasts longer than a callback.
				before := mic.open.Load()

				if out := play(cfg, rt, i); out[0] == deviceSample {
					heardRadio.Add(1)

					if before && mic.open.Load() {
						t.Error("the device's voice plays into the open microphone")
					}
				}
			})
		}

		every(170*time.Millisecond, func(i int) {
			if i%2 == 0 {
				rt.RemoteRxActive.Store(false)
				cfg.handlePTTEvent(rt, control.PTTDown)

				if rt.transmitting() == talkerHeadset {
					pressed++
				}

				return
			}

			cfg.handlePTTEvent(rt, control.PTTUp)
		})
		every(230*time.Millisecond, func(i int) {
			device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindTalkStart, TalkID: uint32(i)})

			for range 8 {
				device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindAudio, TalkID: uint32(i), PCM: deviceBytes()})
				time.Sleep(frameDuration)
			}

			device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindTalkEnd, TalkID: uint32(i)})
		})
		every(90*time.Millisecond, func(i int) { assert.NoError(t, svc.SelectTalkGroup(1+i%3, talkgroup.SourceRPC)) })
		every(410*time.Millisecond, func(i int) { rt.setHeadsetOn(i%4 != 3) })
		every(100*time.Millisecond, func(int) { adapter.tick() })

		all.Wait()

		for _, m := range device.take() {
			if m.Granted {
				granted++
			}
		}

		// Otherwise the test shows nothing.
		assert.Positive(t, pressed)
		assert.Positive(t, granted)
		assert.Positive(t, heardRadio.Load())
	})
}

// deviceBytes returns one frame of deviceSample as the device sends it.
func deviceBytes() []byte {
	pcm := make([]byte, 0, roapi.FrameBytes)
	for range roapi.FrameSamples {
		pcm = append(pcm, byte(deviceSample&0xFF), byte(deviceSample>>8))
	}

	return pcm
}
