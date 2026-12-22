package comms

import (
	"encoding/binary"
	"errors"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmanet/openmanetd/internal/comms/announce"
	"github.com/openmanet/openmanetd/internal/comms/audio"
	"github.com/openmanet/openmanetd/internal/comms/audiopool"
	"github.com/openmanet/openmanetd/internal/comms/codec"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
	"github.com/openmanet/openmanetd/internal/comms/rtp"
	"github.com/openmanet/openmanetd/internal/comms/webaudio"
)

// deviceSample is every sample of a frame that the radio device sends. A frame from
// the headset holds micSample.
const deviceSample = 2000

// quickComms returns a silent config whose PTT presses skip the settle wait.
func quickComms() *CommsConfig {
	cfg := newSilentComms()
	cfg.PttStartDelayMs = -1

	return cfg
}

// deviceFrame returns one frame of deviceSample.
func deviceFrame() []int16 {
	frame := make([]int16, audiopool.FrameSize)
	for i := range frame {
		frame[i] = deviceSample
	}

	return frame
}

// sentMarks returns the first sample of every frame that port sent, in order, given
// that fakeMarkEncoder encoded them.
func sentMarks(t *testing.T, port *PortChannel) []int64 {
	t.Helper()

	sender, ok := port.RTPSess.(*mockRTPSender)
	require.True(t, ok)

	sender.mu.Lock()
	defer sender.mu.Unlock()

	marks := make([]int64, 0, len(sender.Payloads))

	for _, payload := range sender.Payloads {
		mark, n := binary.Varint(payload)
		require.Positive(t, n)

		marks = append(marks, mark)
	}

	return marks
}

// realHeadset installs a real broadcast encoder behind gate as the microphone of rt.
// Every Start of the returned encoder captures one frame.
func realHeadset(t *testing.T, cfg *CommsConfig, rt *CommsRuntime, gate audio.TxGate) *audio.BroadcastEncoder {
	t.Helper()

	be, err := audio.NewBroadcastEncoder(audio.Deps{
		Log:     zerolog.Nop(),
		Encoder: rt.Encoder,
		Send:    func(payload []byte) { cfg.sendToAllPorts(rt, payload) },
		Gate:    gate,
	}, openFakeMic)
	require.NoError(t, err)

	rt.SetBroadcast(be)

	return be
}

// assertTxLockFree fails when a frame, or whatever ran before, kept txMu.
func assertTxLockFree(t *testing.T, rt *CommsRuntime) {
	t.Helper()

	if assert.True(t, rt.txMu.TryLock(), "txMu is still held") {
		rt.txMu.Unlock()
	}
}

// ─── The record ──────────────────────────────────────────────────────────────

func TestClaimTx_OneWinner(t *testing.T) {
	for round := range 100 {
		rt := &CommsRuntime{}
		won := map[talker]*bool{talkerHeadset: new(bool), talkerDevice: new(bool)}

		var (
			wg    sync.WaitGroup
			ready atomic.Int32
		)

		for who, ok := range won {
			wg.Go(func() {
				// Waiting for each other in a loop brings the two claims closer together
				// than waking both up through a channel.
				for ready.Add(1); ready.Load() < 2; {
					runtime.Gosched()
				}

				*ok = rt.claimTx(who)
			})
		}

		wg.Wait()

		require.NotEqual(t, *won[talkerHeadset], *won[talkerDevice], "round %d: exactly one wins", round)
		require.True(t, *won[rt.transmitting()], "round %d: the record names the winner", round)
		require.True(t, rt.Broadcasting.Load(), "round %d", round)
	}
}

// Every combination of who holds the transmission and who asks. Tests elsewhere set
// Broadcasting without a holder, which must stay possible to end.
func TestClaimAndReleaseTx(t *testing.T) {
	const nobody, headset, device = talkerNobody, talkerHeadset, talkerDevice

	claim, release := (*CommsRuntime).claimTx, (*CommsRuntime).releaseTx

	for _, tt := range []struct {
		op           func(*CommsRuntime, talker) bool
		name         string
		holder       talker
		who          talker
		after        talker
		broadcasting bool // before
		ok           bool
		open         bool // Broadcasting after
	}{
		{name: "headset claims a free one", op: claim, holder: nobody, who: headset, ok: true, after: headset, open: true},
		{name: "device claims a free one", op: claim, holder: nobody, who: device, ok: true, after: device, open: true},
		{name: "headset claims the device's", op: claim, holder: device, broadcasting: true, who: headset, ok: false, after: device, open: true},
		{name: "device claims the headset's", op: claim, holder: headset, broadcasting: true, who: device, ok: false, after: headset, open: true},
		{name: "headset claims its own", op: claim, holder: headset, broadcasting: true, who: headset, ok: true, after: headset, open: true},
		{name: "device claims its own", op: claim, holder: device, broadcasting: true, who: device, ok: true, after: device, open: true},

		{name: "headset releases its own", op: release, holder: headset, broadcasting: true, who: headset, ok: true, after: nobody, open: false},
		{name: "device releases its own", op: release, holder: device, broadcasting: true, who: device, ok: true, after: nobody, open: false},
		{name: "headset releases the device's", op: release, holder: device, broadcasting: true, who: headset, ok: false, after: device, open: true},
		{name: "device releases the headset's", op: release, holder: headset, broadcasting: true, who: device, ok: false, after: headset, open: true},
		{name: "headset releases nothing", op: release, holder: nobody, who: headset, ok: false, after: nobody, open: false},
		{name: "device releases nothing", op: release, holder: nobody, who: device, ok: false, after: nobody, open: false},
		{name: "headset releases one without a holder", op: release, holder: nobody, broadcasting: true, who: headset, ok: true, after: nobody, open: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rt := &CommsRuntime{}
			if tt.holder != nobody {
				require.True(t, rt.claimTx(tt.holder))
			}

			rt.Broadcasting.Store(tt.broadcasting)

			assert.Equal(t, tt.ok, tt.op(rt, tt.who))
			assert.Equal(t, tt.after, rt.transmitting())
			assert.Equal(t, tt.open, rt.Broadcasting.Load())
			assertTxLockFree(t, rt)
		})
	}
}

// ─── Who may start and end a talk ────────────────────────────────────────────

// The design's table, for the cells that are decided here. That the device is refused
// while the mesh talks is the engine's part.
func TestOneTalkerAtATime(t *testing.T) {
	press := func(cfg *CommsConfig, rt *CommsRuntime) bool {
		cfg.handlePTTEvent(rt, control.PTTDown)

		return rt.transmitting() == talkerHeadset
	}
	talkStart := func(_ *CommsConfig, rt *CommsRuntime) bool { return rt.claimTx(talkerDevice) }

	meshTalks := func(sendOn bool) func(*testing.T, *CommsRuntime) {
		return func(_ *testing.T, rt *CommsRuntime) {
			rt.Ports[0].SendEnabled.Store(sendOn)
			rt.Ports[0].MarkRemoteRx(rt)
		}
	}
	claimed := func(who talker) func(*testing.T, *CommsRuntime) {
		return func(t *testing.T, rt *CommsRuntime) {
			t.Helper()
			require.True(t, rt.claimTx(who))
		}
	}

	for _, tt := range []struct {
		now  func(*testing.T, *CommsRuntime)
		try  func(*CommsConfig, *CommsRuntime) bool
		name string
		want bool
	}{
		{name: "nobody, headset PTT", now: func(*testing.T, *CommsRuntime) {}, try: press, want: true},
		{name: "nobody, device TalkStart", now: func(*testing.T, *CommsRuntime) {}, try: talkStart, want: true},
		{name: "mesh on a group with sending on, headset PTT", now: meshTalks(true), try: press, want: false},
		{name: "mesh on a receive-only group, headset PTT", now: meshTalks(false), try: press, want: true},
		{name: "device, headset PTT", now: claimed(talkerDevice), try: press, want: false},
		{name: "headset, device TalkStart", now: claimed(talkerHeadset), try: talkStart, want: false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rt := newTestRuntime(&mockStream{})
			tt.now(t, rt)

			assert.Equal(t, tt.want, tt.try(quickComms(), rt))
		})
	}
}

// While the device talks, whatever ends a headset's talk does nothing at all: also no
// tone, and what is waiting for the speaker and what is being announced goes on.
func TestHeadsetCannotEndDeviceTalk(t *testing.T) {
	event := func(ev control.PTTEvent) func(*CommsConfig, *CommsRuntime) {
		return func(cfg *CommsConfig, rt *CommsRuntime) { cfg.handlePTTEvent(rt, ev) }
	}

	for _, tt := range []struct {
		end  func(*CommsConfig, *CommsRuntime)
		name string
	}{
		{name: "endTransmission", end: (*CommsConfig).endTransmission},
		{name: "toggle", end: event(control.PTTToggle)},
		{name: "release", end: event(control.PTTUp)},
		{name: "quiet stop", end: (*CommsConfig).stopTransmissionQuietly},
		{name: "end in web mode", end: func(cfg *CommsConfig, rt *CommsRuntime) {
			rt.WebBridge = webaudio.NewBridge(zerolog.Nop(), func([]byte) {})
			cfg.endTransmission(rt)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream := &mockStream{}
				rt := newTestRuntime(stream)
				cfg := quickComms()

				var played atomic.Int64

				rt.Announcer = runAnnouncer(t, func([]int16) bool {
					played.Add(1)

					return true
				})
				rt.Announcer.Cue(announce.CueLinkRestored)
				time.Sleep(3 * frameDuration)

				waiting := []int16{1, 2, 3}
				rt.Ports[0].PlaybackBuffer <- waiting

				require.True(t, rt.claimTx(talkerDevice))

				tt.end(cfg, rt)

				assert.Equal(t, talkerDevice, rt.transmitting())
				assert.True(t, rt.Broadcasting.Load())
				assert.Equal(t, [][]int16{waiting}, bufferedFrames(rt), "no tone, and nothing drained")
				assert.Zero(t, stream.txEnableCalls)
				assert.Zero(t, stream.txDisableCalls)

				time.Sleep(time.Second)
				synctest.Wait()
				assert.Equal(t, len(announce.CueFrames(announce.CueLinkRestored)), int(played.Load()), "the cue plays to its end")
			})
		})
	}
}

func TestDeviceCannotEndHeadsetTalk(t *testing.T) {
	stream := &mockStream{}
	rt := newTestRuntime(stream)
	cfg := quickComms()

	cfg.beginTransmission(rt)
	require.Equal(t, talkerHeadset, rt.transmitting())

	assert.False(t, rt.releaseTx(talkerDevice))

	assert.Equal(t, talkerHeadset, rt.transmitting())
	assert.True(t, rt.Broadcasting.Load())
	assert.True(t, stream.txEnabledLatest)
	assert.Equal(t, [][]int16{rt.BeepBufferStart}, bufferedFrames(rt), "only the start tone")

	cfg.endTransmission(rt)
	assert.Equal(t, talkerNobody, rt.transmitting(), "the headset can still end it")
	assert.Equal(t, [][]int16{rt.BeepBufferStop}, bufferedFrames(rt))
	assert.False(t, stream.txEnabledLatest)
}

func TestHeadsetPressDuringDeviceTalk(t *testing.T) {
	// Without the settle wait a press that got as far as the wait would go unnoticed.
	longSettle := func(rt *CommsRuntime, settings func()) *CommsConfig {
		cfg := newSilentComms()
		cfg.PttStartDelayMs = int(time.Hour / time.Millisecond)
		cfg.LinkAlerts = func() linkwatch.Settings {
			settings()

			return linkwatch.Settings{}
		}

		return cfg
	}

	for _, tt := range []struct {
		before func(*testing.T, *CommsRuntime) // the press
		during func(*CommsRuntime)             // between its checks and its claim
		name   string
	}{
		{
			name: "device is talking",
			before: func(t *testing.T, rt *CommsRuntime) {
				t.Helper()
				require.True(t, rt.claimTx(talkerDevice))
			},
			during: func(*CommsRuntime) {},
		},
		{
			name:   "device wins the race",
			before: func(*testing.T, *CommsRuntime) {},
			during: func(rt *CommsRuntime) { rt.claimTx(talkerDevice) },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream := &mockStream{}
				rt := newTestRuntime(stream)
				tt.before(t, rt)

				waiting := []int16{1, 2, 3}
				rt.Ports[0].PlaybackBuffer <- waiting

				pressed := time.Now()

				longSettle(rt, func() { tt.during(rt) }).beginTransmission(rt)

				assert.Zero(t, time.Since(pressed), "an ignored press waits for nothing")
				assert.Equal(t, talkerDevice, rt.transmitting())
				assert.True(t, rt.Broadcasting.Load())
				assert.Zero(t, stream.txEnableCalls)
				assert.Equal(t, [][]int16{waiting}, bufferedFrames(rt), "no tone, and nothing drained")

				// The device stops, and only then the user lets go: still nothing.
				require.True(t, rt.releaseTx(talkerDevice))

				cfg := quickComms()
				cfg.handlePTTEvent(rt, control.PTTUp)
				assert.Equal(t, talkerNobody, rt.transmitting())
				assert.Zero(t, stream.txDisableCalls)
				assert.Empty(t, bufferedFrames(rt), "no stop tone for a press that was ignored")

				cfg.handlePTTEvent(rt, control.PTTDown)
				assert.Equal(t, talkerHeadset, rt.transmitting(), "a new press works")
				assert.Equal(t, 1, stream.txEnableCalls)
				assert.Equal(t, [][]int16{rt.BeepBufferStart}, bufferedFrames(rt))
			})
		})
	}
}

// The headset holds the transmission from the press on, so the device cannot start in
// the settle wait. It is refused at once, because nobody sleeps with txMu held.
func TestBeginTransmission_HoldsThroughTheSettleWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := &mockStream{}
		rt := newTestRuntime(stream)

		done := make(chan struct{})
		go func() {
			defer close(done)

			newSilentComms().beginTransmission(rt)
		}()

		synctest.Wait() // the press is waiting for its start tone to fade

		assertTxLockFree(t, rt)
		assert.False(t, rt.claimTx(talkerDevice))
		assert.Equal(t, talkerHeadset, rt.transmitting())
		assert.True(t, rt.Broadcasting.Load())

		<-done

		assert.Equal(t, 1, stream.txEnableCalls)
		assert.Equal(t, talkerHeadset, rt.transmitting())
	})
}

func TestBeginTransmission_FailureReleases(t *testing.T) {
	t.Run("no microphone", func(t *testing.T) {
		rt := newTestRuntime(nil)

		quickComms().beginTransmission(rt)

		assert.False(t, rt.Broadcasting.Load())
		assert.True(t, rt.claimTx(talkerDevice))
	})

	t.Run("consent lost in the settle wait", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			session := &fakeBluetoothSession{connected: true, active: true}
			cfg := newSilentComms()
			cfg.ControlSource = controlSourceBS22
			cfg.BluetoothSession = session
			stream := &mockStream{}
			rt := newTestRuntime(stream)

			done := make(chan struct{})
			go func() {
				defer close(done)

				cfg.beginTransmission(rt)
			}()

			synctest.Wait()
			assert.Equal(t, talkerHeadset, rt.transmitting())

			session.mu.Lock()
			session.active = false
			session.mu.Unlock()

			<-done

			assert.Zero(t, stream.txEnableCalls)
			assert.False(t, rt.Broadcasting.Load())
			assert.True(t, rt.claimTx(talkerDevice))
		})
	})
}

func TestStopTransmissionQuietly_EndsTheHeadsetsTalk(t *testing.T) {
	stream := &mockStream{}
	rt := newTestRuntime(stream)
	cfg := quickComms()

	cfg.stopTransmissionQuietly(rt)
	require.Zero(t, stream.txDisableCalls, "nothing to stop")

	cfg.beginTransmission(rt)
	require.Equal(t, [][]int16{rt.BeepBufferStart}, bufferedFrames(rt))

	cfg.stopTransmissionQuietly(rt)

	assert.Equal(t, 1, stream.txDisableCalls)
	assert.Empty(t, bufferedFrames(rt), "no tone")
	assert.False(t, rt.Broadcasting.Load())
	assert.True(t, rt.claimTx(talkerDevice))
}

func TestWebTalkCountsAsTheHeadsets(t *testing.T) {
	rt := newTestRuntime(nil)
	rt.WebBridge = webaudio.NewBridge(zerolog.Nop(), func([]byte) {})
	cfg := quickComms()

	cfg.beginTransmission(rt)
	assert.Equal(t, talkerHeadset, rt.transmitting())
	assert.False(t, rt.claimTx(talkerDevice))

	cfg.endTransmission(rt)
	assert.Equal(t, talkerNobody, rt.transmitting())
	assert.False(t, rt.Broadcasting.Load())
	assert.True(t, rt.claimTx(talkerDevice))
}

// A release that comes just as the device starts or stops must not be taken for the end
// of a headset talk. Broadcasting alone cannot tell the two apart.
func TestHeadsetRelease_WhileTheDeviceStartsAndStops(t *testing.T) {
	stream := &mockStream{}
	rt := newTestRuntime(stream)
	cfg := quickComms()

	var stopped atomic.Bool

	done := make(chan struct{})

	go func() {
		defer close(done)

		for !stopped.Load() {
			rt.claimTx(talkerDevice)
			rt.releaseTx(talkerDevice)
		}
	}()

	t.Cleanup(func() {
		stopped.Store(true)
		<-done
	})

	for range 20000 {
		cfg.endTransmission(rt)
		cfg.stopTransmissionQuietly(rt)

		require.Empty(t, bufferedFrames(rt), "a stop tone without a headset talk")
		require.Zero(t, stream.txDisableCalls)
	}
}

// Status, link watching and half-duplex go by Broadcasting, whoever talks.
func TestDeviceTalkCountsAsBroadcasting(t *testing.T) {
	cfg, rt, probe, clock := watchedRuntime(t, linkAlertsOn(), false)
	port := rt.Ports[0]
	port.setPlaybackStream(&fakeAudioStream{})
	port.markPlaybackRunning()
	port.Jitter = rtp.NewJitterBuffer(1, 32)
	port.Decoder = &mockDecoder{fillValue: 7}

	svc := &Service{Cfg: cfg, Rt: rt}
	frame := make([]int16, audiopool.FrameSize)

	playMesh := func() int16 {
		frame[0] = -1
		cfg.playoutOneFrame(port, rt, port.Jitter, frame)

		return frame[0]
	}

	for seq := range uint16(20) {
		port.Jitter.Push(seq, []byte{1})
	}

	var snap CommsSnapshot

	rt.Link.Step() // no peers for three minutes, and then one
	clock.advance(3 * time.Minute)
	probe.setNeighbors(1)

	require.True(t, rt.claimTx(talkerDevice))

	rt.Link.Step()
	assert.Zero(t, rt.Link.RestoredCues(), "the link watcher waits")
	svc.Snapshot(&snap)
	assert.True(t, snap.Broadcasting)
	assert.True(t, svc.IsBroadcasting())
	assert.False(t, cfg.queueLocalAudioFrame(rt, frame), "no announcement")
	cfg.playCue(rt, announce.CueLinkRestored)
	assert.Empty(t, bufferedFrames(rt), "no cue")
	assert.Zero(t, playMesh(), "a send-enabled group is silent")

	require.True(t, rt.releaseTx(talkerDevice))

	clock.advance(linkwatch.DefaultInterval)
	rt.Link.Step()
	assert.Equal(t, uint32(1), rt.Link.RestoredCues())
	assert.Len(t, bufferedFrames(rt), 1)
	svc.Snapshot(&snap)
	assert.False(t, snap.Broadcasting)
	assert.False(t, svc.IsBroadcasting())
	assert.Equal(t, int16(7), playMesh())
	assert.True(t, cfg.queueLocalAudioFrame(rt, frame))
	assert.Len(t, bufferedFrames(rt), 1)
	cfg.playCue(rt, announce.CueLinkRestored)
	assert.Len(t, bufferedFrames(rt), 1)
}

// ─── The device's frames ─────────────────────────────────────────────────────

func newOpusEncoder(t *testing.T) codec.AudioEncoder {
	t.Helper()

	enc, err := newSilentComms().buildEncoder()
	require.NoError(t, err)

	return enc
}

func TestSendDeviceFrame(t *testing.T) {
	tone := make([]int16, audiopool.FrameSize)
	for i := range tone {
		tone[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/float64(audiopool.SampleRate)))
	}

	// send returns what a node with this microphone gain sends for the tone on each of
	// three ports, of which the middle one has sending turned off.
	send := func(t *testing.T, gain float32) [3][][]byte {
		t.Helper()

		cfg := newSilentComms()
		cfg.MicGain = gain
		rt := &CommsRuntime{Encoder: newOpusEncoder(t)}

		var senders [3]*mockRTPSender

		for i := range senders {
			senders[i] = &mockRTPSender{}
			port := &PortChannel{RTPSess: senders[i]}
			port.SendEnabled.Store(i != 1)
			rt.Ports = append(rt.Ports, port)
		}

		sent := func() (all [3][][]byte) {
			for i, s := range senders {
				all[i] = s.Payloads
			}

			return all
		}
		frame := slices.Clone(tone)

		require.ErrorIs(t, cfg.sendDeviceFrame(rt, frame), errNotTransmitting, "nobody transmits")
		require.True(t, rt.claimTx(talkerHeadset))
		require.ErrorIs(t, cfg.sendDeviceFrame(rt, frame), errNotTransmitting, "the headset transmits")
		require.True(t, rt.releaseTx(talkerHeadset))
		require.Equal(t, [3][][]byte{}, sent(), "a refused frame is not sent")

		require.True(t, rt.claimTx(talkerDevice))
		require.NoError(t, cfg.sendDeviceFrame(rt, frame))
		assert.Equal(t, tone, frame, "the frame still has to play in the headset")

		require.True(t, rt.releaseTx(talkerDevice))
		require.ErrorIs(t, cfg.sendDeviceFrame(rt, frame), errNotTransmitting, "the talk is over")

		return sent()
	}

	plain := send(t, 0)
	require.Len(t, plain[0], 1, "one packet for one frame")
	assert.Empty(t, plain[1], "sending is off")
	assert.Equal(t, plain[0], plain[2])

	dec, err := codec.NewOpusDecoder(audiopool.SampleRate, audiopool.Channels)
	require.NoError(t, err)

	pcm := make([]int16, 2*audiopool.FrameSize)
	n, err := dec.DecodeS16(plain[0][0], pcm)
	require.NoError(t, err)
	assert.Equal(t, 960, n)
	assert.Greater(t, slices.Max(pcm), int16(1000), "the tone is in it")

	assert.Equal(t, plain, send(t, 4), "the microphone gain is not for the device")
}

func TestSendDeviceFrame_EncodeError(t *testing.T) {
	broken := errors.New("broken codec")
	rt := newTestRuntime(nil)
	rt.Encoder = &fakeMarkEncoder{encodeErr: broken}
	cfg := newSilentComms()

	require.True(t, rt.claimTx(talkerDevice))

	err := cfg.sendDeviceFrame(rt, deviceFrame())
	require.ErrorIs(t, err, broken)
	assert.NotEqual(t, broken.Error(), err.Error(), "says what failed")
	assert.Empty(t, sentMarks(t, rt.Ports[0]))
	assert.Equal(t, talkerDevice, rt.transmitting(), "one bad frame does not end the talk")

	rt.Encoder = &fakeMarkEncoder{}

	require.NoError(t, cfg.sendDeviceFrame(rt, deviceFrame()))
	assert.Equal(t, []int64{deviceSample}, sentMarks(t, rt.Ports[0]))
}

// With a real codec. The network is a fake, because a real RTP session has a pool of its
// own, and with the race detector sync.Pool drops a quarter of what it is given. For the
// one pool left that averages half an allocation, which AllocsPerRun rounds down.
func TestSendDeviceFrame_AllocatesNothing(t *testing.T) {
	rt := newTestRuntime(nil)
	rt.Encoder = newOpusEncoder(t)
	rt.Ports[0].RTPSess = &fakeHookSender{onSend: func([]byte) {}}
	cfg := newSilentComms()
	frame := deviceFrame()

	require.True(t, rt.claimTx(talkerDevice))

	assert.Zero(t, testing.AllocsPerRun(100, func() {
		if sendErr := cfg.sendDeviceFrame(rt, frame); sendErr != nil {
			t.Error(sendErr)
		}
	}))
}

// ─── The lock around one frame ───────────────────────────────────────────────

// The codec and the RTP sessions take one user at a time, and a talk cannot end between
// the check of who transmits and the send. So txMu is held for all of it, and free again
// afterwards.
func TestTxLock_CoversEncodingAndSending(t *testing.T) {
	for _, tt := range []struct {
		send func(*testing.T, *CommsConfig, *CommsRuntime) // one frame
		name string
		who  talker
	}{
		{name: "device", who: talkerDevice, send: func(t *testing.T, cfg *CommsConfig, rt *CommsRuntime) {
			t.Helper()
			require.NoError(t, cfg.sendDeviceFrame(rt, deviceFrame()))
		}},
		{name: "headset", who: talkerHeadset, send: func(t *testing.T, cfg *CommsConfig, rt *CommsRuntime) {
			t.Helper()

			mic := realHeadset(t, cfg, rt, headsetGate{rt: rt})
			mic.SetTxEnabled(true)
			require.NoError(t, mic.Start())
			require.NoError(t, mic.Close()) // waits for the frame
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rt := newTestRuntime(nil)

			var steps []string

			step := func(name string) {
				steps = append(steps, name)

				if rt.txMu.TryLock() {
					rt.txMu.Unlock()
					t.Errorf("txMu is free while %s", name)
				}
			}

			rt.Encoder = &fakeMarkEncoder{onEncode: func() { step("encoding") }}
			rt.Ports[0].RTPSess = &fakeHookSender{onSend: func([]byte) { step("sending") }}

			require.True(t, rt.claimTx(tt.who))
			tt.send(t, newSilentComms(), rt)

			assert.Equal(t, []string{"encoding", "sending"}, steps)
			assertTxLockFree(t, rt)
		})
	}
}

func TestSendDeviceFrame_PanicFreesTheLock(t *testing.T) {
	rt := newTestRuntime(nil)
	rt.Encoder = &fakeMarkEncoder{onEncode: func() { panic("codec") }}

	require.True(t, rt.claimTx(talkerDevice))
	require.PanicsWithValue(t, "codec", func() { _ = newSilentComms().sendDeviceFrame(rt, deviceFrame()) })
	assertTxLockFree(t, rt)
}

// The sound card's callbacks have a deadline of a few milliseconds. They must get
// through while a frame is being encoded and sent.
func TestAudioThreads_NeverWaitForAFrame(t *testing.T) {
	rt := newTestRuntime(nil)
	rt.Encoder = &fakeMarkEncoder{}
	port := rt.Ports[0]
	port.setPlaybackStream(&fakeAudioStream{})
	port.markPlaybackRunning()

	cfg := quickComms()
	mic := realHeadset(t, cfg, rt, headsetGate{rt: rt})

	cfg.beginTransmission(rt)
	rt.txMu.Lock() // a frame is on its way

	done := make(chan struct{})

	go func() {
		defer close(done)

		frame := make([]int16, audiopool.FrameSize)

		assert.Equal(t, talkerHeadset, rt.transmitting())
		assert.NoError(t, mic.Start())
		cfg.playoutOneFrame(port, rt, port.Jitter, frame)
		cfg.queueLocalAudioFrame(rt, frame)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("an audio callback waits for txMu")
	}

	rt.txMu.Unlock()
	<-done
	require.NoError(t, mic.Close())
	assert.Equal(t, []int64{micSample}, sentMarks(t, port))
}

// A release closes the microphone and queues the stop tone before it waits for the frame
// that is on its way.
func TestHeadsetRelease_ClosesTheMicrophoneBeforeItWaits(t *testing.T) {
	stream := &mockStream{}
	rt := newTestRuntime(stream)
	cfg := quickComms()

	cfg.beginTransmission(rt)
	require.Equal(t, [][]int16{rt.BeepBufferStart}, bufferedFrames(rt))

	rt.txMu.Lock() // a frame is on its way

	done := make(chan struct{})

	go func() {
		defer close(done)

		cfg.endTransmission(rt)
	}()

	select {
	case tone := <-rt.Ports[0].PlaybackBuffer:
		assert.Equal(t, rt.BeepBufferStop, tone)
		assert.Equal(t, 1, stream.txDisableCalls)
	case <-time.After(5 * time.Second):
		t.Error("the release waits for the frame before it does anything")
	}

	assert.Equal(t, talkerHeadset, rt.transmitting(), "the headset's until its last frame has left")
	rt.txMu.Unlock()
	<-done
	assert.Equal(t, talkerNobody, rt.transmitting())
}

// ─── Frames left in the encoder ──────────────────────────────────────────────

// leftoverFrames lets the headset talk for five frames that the encoder does not get
// to. After the headset has released and next has run, the encoder works them off.
// The result is what was sent.
func leftoverFrames(t *testing.T, next func(*CommsRuntime)) []int64 {
	t.Helper()

	rt := newTestRuntime(nil)
	rt.Encoder = &fakeMarkEncoder{}
	cfg := quickComms()
	gate := fakeParkedGate{TxGate: headsetGate{rt: rt}, open: make(chan struct{})}
	mic := realHeadset(t, cfg, rt, gate)

	cfg.beginTransmission(rt)

	for range 5 {
		require.NoError(t, mic.Start())
	}

	cfg.endTransmission(rt)
	require.Equal(t, talkerNobody, rt.transmitting())
	next(rt)

	close(gate.open)
	require.NoError(t, mic.Close()) // waits for the encoder

	return sentMarks(t, rt.Ports[0])
}

func TestLeftoverHeadsetFrameIsDropped(t *testing.T) {
	sent := leftoverFrames(t, func(rt *CommsRuntime) { require.True(t, rt.claimTx(talkerDevice)) })

	assert.Empty(t, sent)
}

func TestLeftoverHeadsetFrameIsSentWhenNobodyTalks(t *testing.T) {
	sent := leftoverFrames(t, func(*CommsRuntime) {})

	assert.Equal(t, slices.Repeat([]int64{micSample}, 5), sent)
}

// ─── Both at once ────────────────────────────────────────────────────────────

// The PTT loop, the encoder and the device's goroutine at work together, while a
// playback callback reads the record. All the device's frames leave, and none of the
// headset's leaves during the device's talk.
func TestTalkersTakeTurns(t *testing.T) {
	const (
		turns  = 200 // of each
		frames = 3   // per turn
	)

	var fromHeadset, fromDevice, others atomic.Int64

	enc := &fakeMarkEncoder{}
	rt := newTestRuntime(nil)
	rt.Encoder = enc
	rt.Ports[0].RTPSess = &fakeHookSender{onSend: func(payload []byte) {
		switch mark, _ := binary.Varint(payload); mark {
		case micSample:
			fromHeadset.Add(1)
		case deviceSample:
			fromDevice.Add(1)
		default:
			others.Add(1)
		}
	}}

	cfg := quickComms()
	mic := realHeadset(t, cfg, rt, headsetGate{rt: rt})

	var (
		talkersDone sync.WaitGroup
		readerDone  sync.WaitGroup
		stop        atomic.Bool
	)

	// Only broken code gets near the deadline, for example when a talk never ends.
	deadline := time.Now().Add(10 * time.Second)

	talkersDone.Go(func() {
		for had := 0; had < turns && time.Now().Before(deadline); runtime.Gosched() {
			cfg.handlePTTEvent(rt, control.PTTDown)

			if rt.transmitting() != talkerHeadset {
				continue // ignored
			}

			for range frames {
				assert.NoError(t, mic.Start())
			}

			cfg.handlePTTEvent(rt, control.PTTUp)

			had++
		}
	})

	talkersDone.Go(func() {
		frame := deviceFrame()

		for had := 0; had < turns && time.Now().Before(deadline); runtime.Gosched() {
			if !rt.claimTx(talkerDevice) {
				continue // busy
			}

			before := fromHeadset.Load()

			for range frames {
				assert.NoError(t, cfg.sendDeviceFrame(rt, frame))
				runtime.Gosched()
			}

			assert.Equal(t, before, fromHeadset.Load(), "a headset frame left during the device's talk")
			assert.True(t, rt.releaseTx(talkerDevice))

			had++
		}
	})

	readerDone.Go(func() {
		out := make([]int16, audiopool.FrameSize)

		for ; !stop.Load(); runtime.Gosched() {
			_ = rt.transmitting()
			cfg.playoutOneFrame(rt.Ports[0], rt, nil, out)
		}
	})

	talkersDone.Wait()
	stop.Store(true)
	readerDone.Wait()
	require.NoError(t, mic.Close())

	assert.Equal(t, int64(turns*frames), fromDevice.Load())
	assert.Positive(t, fromHeadset.Load())
	assert.Zero(t, others.Load(), "a damaged packet")
	assert.Equal(t, int64(enc.calls), fromHeadset.Load()+fromDevice.Load(), "one packet for each encoded frame")
	assert.False(t, rt.Broadcasting.Load())
	assert.Equal(t, talkerNobody, rt.transmitting())
}
