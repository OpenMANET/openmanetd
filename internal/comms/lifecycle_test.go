package comms

import (
	"bytes"
	"context"
	"errors"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	pionrtp "github.com/pion/rtp"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmanet/openmanetd/internal/comms/audio"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/openmanet/openmanetd/internal/comms/rtp"
	"github.com/openmanet/openmanetd/internal/comms/talkgroup"
	"github.com/openmanet/openmanetd/internal/config"
)

// TestInitAudioIO_HardwareFailureIsNonFatal exercises the lifecycle invariant
// that powers the OpenVLM "RX/TX toggles must work no matter the control
// source" requirement: when the local audio hardware fails to initialize,
// the comms subsystem still stands up enough state for the WebUI to toggle
// per-channel send/receive flags via the RPC path.
//
// Before the fix in lifecycle.go, a startHardwareAudio error would cause
// Start to return early; the deferred SetDefault(nil) at the top of Start
// would clear the published service, and every subsequent
// SetSendTalkGroup / SetReceiveTalkGroup RPC would return ErrNotRunning.
// The WebUI bridge silently swallows that error, so the user saw a UI
// that "did nothing".
func TestInitAudioIO_HardwareFailureIsNonFatal(t *testing.T) {
	cfg := &CommsConfig{
		Log:           zerolog.Nop(),
		ControlSource: defaultCtrlSrc, // openvlm — the user-reported case
		startHardwareAudioFn: func(_ *CommsRuntime) (func(), error) {
			return nil, errors.New("simulated: no ALSA card / dongle unplugged")
		},
	}

	rt := &CommsRuntime{
		Ports: []*PortChannel{
			{cfg: McastPortConfig{Address: "239.0.0.1", Port: 5004, Send: true, Receive: true}},
			{cfg: McastPortConfig{Address: "239.0.0.2", Port: 5006, Send: true, Receive: true}},
		},
	}

	rt.Ports[0].SendEnabled.Store(true)
	rt.Ports[0].ReceiveEnabled.Store(true)
	rt.Ports[1].SendEnabled.Store(false)
	rt.Ports[1].ReceiveEnabled.Store(false)

	cleanup := cfg.initAudioIO(context.Background(), rt)

	assert.Nil(t, cleanup, "audio failure must not return a cleanup func to defer")
	assert.Nil(t, rt.Broadcast(), "BroadcastStream must remain nil so transmit.go's nil guards engage")
	assert.Nil(t, rt.WebBridge, "WebBridge must stay nil for non-web control sources")

	// Publish the service the same way Start does so Default()/handler paths see it.
	svc := &Service{Cfg: cfg, Rt: rt}
	SetDefault(svc)
	t.Cleanup(func() { SetDefault(nil) })

	require.NoError(t, svc.EnableTalkGroupSend(1, true), "TX toggle must succeed despite missing hardware")
	require.NoError(t, svc.EnableTalkGroupReceive(0, false), "RX toggle must succeed despite missing hardware")

	states, err := svc.TalkGroupStates()
	require.NoError(t, err)
	require.Len(t, states, 2)
	assert.True(t, states[1].SendEnabled, "EnableTalkGroupSend(1, true) must be observable in TalkGroupStates")
	assert.False(t, states[0].ReceiveEnabled, "EnableTalkGroupReceive(0, false) must be observable in TalkGroupStates")
}

// TestInitAudioIO_HardwareSuccessReturnsCleanup verifies the happy-path
// counterpart of the failure test: a successful audio init returns the
// cleanup func so Start can defer it.
func TestInitAudioIO_HardwareSuccessReturnsCleanup(t *testing.T) {
	called := 0

	cfg := &CommsConfig{
		Log:           zerolog.Nop(),
		ControlSource: defaultCtrlSrc,
		startHardwareAudioFn: func(_ *CommsRuntime) (func(), error) {
			return func() { called++ }, nil
		},
	}

	rt := &CommsRuntime{}

	cleanup := cfg.initAudioIO(context.Background(), rt)
	require.NotNil(t, cleanup)

	cleanup()
	assert.Equal(t, 1, called)
}

// TestInitAudioIO_WebModeBuildsBridge verifies that web mode bypasses the
// hardware audio path entirely and constructs a WebBridge instead — the
// existing behavior, locked down so the refactor in initAudioIO does not
// regress it.
func TestInitAudioIO_WebModeBuildsBridge(t *testing.T) {
	cfg := &CommsConfig{
		Log:           zerolog.Nop(),
		ControlSource: controlSourceWeb,
		startHardwareAudioFn: func(_ *CommsRuntime) (func(), error) {
			t.Fatal("startHardwareAudioFn must not be called in web mode")

			return nil, nil
		},
	}

	rt := &CommsRuntime{}

	cleanup := cfg.initAudioIO(context.Background(), rt)

	assert.Nil(t, cleanup, "web mode has no malgo lifecycle to clean up")
	assert.NotNil(t, rt.WebBridge, "web mode must construct a WebBridge")
}

// TestInitAudioIO_RetriesThenSucceeds verifies the bounded startup retry:
// a transient ALSA failure (e.g. dmix EPIPE while USB settles at boot) on
// the first attempts must not permanently disable local audio.
func TestInitAudioIO_RetriesThenSucceeds(t *testing.T) {
	calls := 0

	cfg := &CommsConfig{
		Log:           zerolog.Nop(),
		ControlSource: defaultCtrlSrc,
		startHardwareAudioFn: func(_ *CommsRuntime) (func(), error) {
			calls++
			if calls < 3 {
				return nil, errors.New("simulated: miniaudio: Broken pipe")
			}

			return func() {}, nil
		},
	}

	rt := &CommsRuntime{}

	cleanup := cfg.initAudioIO(context.Background(), rt)

	require.NotNil(t, cleanup, "third attempt succeeds; cleanup must be returned")
	assert.Equal(t, 3, calls)
}

// TestInitAudioIO_AllAttemptsFail verifies the retry loop is bounded at
// audioInitAttempts and that exhaustion preserves the existing non-fatal
// contract (nil cleanup, nil broadcast stream).
func TestInitAudioIO_AllAttemptsFail(t *testing.T) {
	calls := 0

	cfg := &CommsConfig{
		Log:           zerolog.Nop(),
		ControlSource: defaultCtrlSrc,
		startHardwareAudioFn: func(_ *CommsRuntime) (func(), error) {
			calls++

			return nil, errors.New("simulated: persistent failure")
		},
	}

	rt := &CommsRuntime{}

	cleanup := cfg.initAudioIO(context.Background(), rt)

	assert.Nil(t, cleanup)
	assert.Equal(t, audioInitAttempts, calls)
}

// TestInitAudioIO_ContextCanceledStopsRetry verifies shutdown during the
// inter-attempt delay aborts immediately instead of finishing the retry
// budget. The delay is deliberately huge: if cancellation were broken the
// test would hang and the suite timeout would catch it.
func TestInitAudioIO_ContextCanceledStopsRetry(t *testing.T) {
	calls := 0

	cfg := &CommsConfig{
		Log:                 zerolog.Nop(),
		ControlSource:       defaultCtrlSrc,
		audioInitRetryDelay: time.Hour,
		startHardwareAudioFn: func(_ *CommsRuntime) (func(), error) {
			calls++

			return nil, errors.New("simulated: failure")
		},
	}

	rt := &CommsRuntime{}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	cleanup := cfg.initAudioIO(ctx, rt)

	assert.Nil(t, cleanup)
	assert.Equal(t, 1, calls, "canceled context must stop after the first attempt")
}

// TestInitAudioIO_FailureLogIncludesALSACard verifies the operator-facing
// failure log names the ALSA card the daemon targeted — without it, "audio
// out=Default Audio Device" hides which card dmix actually resolved to.
func TestInitAudioIO_FailureLogIncludesALSACard(t *testing.T) {
	t.Setenv("ALSA_CARD", "1")

	var buf bytes.Buffer

	cfg := &CommsConfig{
		Log:           zerolog.New(&buf),
		ControlSource: defaultCtrlSrc,
		startHardwareAudioFn: func(_ *CommsRuntime) (func(), error) {
			return nil, errors.New("simulated: miniaudio: Broken pipe")
		},
	}

	rt := &CommsRuntime{}

	cleanup := cfg.initAudioIO(context.Background(), rt)

	assert.Nil(t, cleanup)
	assert.Contains(t, buf.String(), `"alsa_card":"1"`)
}

func TestTryAudioRecovery_InvokesMixerStartupOnSuccess(t *testing.T) {
	calls := 0
	cfg := &CommsConfig{
		Log: zerolog.Nop(),
		startHardwareAudioFn: func(*CommsRuntime) (func(), error) {
			return func() {}, nil
		},
		AudioMixerStartup: func(*zerolog.Logger) { calls++ },
	}

	rt := &CommsRuntime{}
	ok := cfg.tryAudioRecovery(rt, 1)

	require.True(t, ok)
	assert.Equal(t, 1, calls, "successful recovery must re-apply mixer levels (USB replug resets the card)")
}

func TestTryAudioRecovery_SkipsMixerStartupOnFailure(t *testing.T) {
	calls := 0
	cfg := &CommsConfig{
		Log: zerolog.Nop(),
		startHardwareAudioFn: func(*CommsRuntime) (func(), error) {
			return nil, errors.New("no device")
		},
		detectALSACardFn:  func() {},
		AudioMixerStartup: func(*zerolog.Logger) { calls++ },
	}

	rt := &CommsRuntime{}
	ok := cfg.tryAudioRecovery(rt, 1)

	require.False(t, ok)
	assert.Equal(t, 0, calls)
}

func TestApplyMixerStartup_NilSafe(t *testing.T) {
	cfg := &CommsConfig{Log: zerolog.Nop()}
	cfg.applyMixerStartup(nil) // must not panic
}

func TestStartGPIOSelector_SkipsWhenUnsupported(t *testing.T) {
	svc := newSelectTestService(t, 2)
	svc.Cfg.GPIOSelectorEnable = true
	svc.Cfg.gpioSelectorSupportedFn = func() bool { return false }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc.Cfg.startGPIOSelector(ctx, svc)
	assert.Nil(t, svc.Rt.GPIOSel)
}

func TestStartGPIOSelector_SkipsWhenDisabled(t *testing.T) {
	svc := newSelectTestService(t, 2)
	svc.Cfg.GPIOSelectorEnable = false
	svc.Cfg.gpioSelectorSupportedFn = func() bool { return true }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	svc.Cfg.startGPIOSelector(ctx, svc)
	assert.Nil(t, svc.Rt.GPIOSel)
}

// ─── playback buffers ────────────────────────────────────────────────────────

// playbackRuntime returns a runtime with one receive-capable port and a config
// whose startStreamsFn stands in for the malgo device open, so the real
// startHardwareAudio runs. The open fails with openErr when that is set. The
// returned func reads the slots handed to the latest open.
func playbackRuntime(t *testing.T, openErr error) (*CommsConfig, *CommsRuntime, func() []audio.PortSlot) {
	t.Helper()

	cfg := newSilentComms()
	rt := newRunRuntime(&mockStream{})

	t.Cleanup(func() { rt.Ports[0].Receiver.Close() })

	var slots []audio.PortSlot

	cfg.startStreamsFn = func(_ *audio.Init, s []audio.PortSlot) (*audio.BroadcastEncoder, func(), error) {
		slots = s

		if openErr != nil {
			return nil, nil, openErr
		}

		return nil, func() {}, nil
	}

	return cfg, rt, func() []audio.PortSlot { return slots }
}

// TestStartHardwareAudio_ReusesPlaybackBuffer pins that hardware init never
// replaces a port's PlaybackBuffer, at startup or on in-run recovery, whether
// or not the device opens: other goroutines read the field without a lock once
// the Service is published. Frames left over from before the stream came up
// are discarded.
func TestStartHardwareAudio_ReusesPlaybackBuffer(t *testing.T) {
	tests := []struct {
		openErr error
		name    string
	}{
		{name: "device opens"},
		{name: "device open fails", openErr: errors.New("no card")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, rt, slots := playbackRuntime(t, tt.openErr)
			buf := rt.Ports[0].PlaybackBuffer

			inits := []struct {
				run  func()
				name string
			}{
				{name: "startup", run: func() { cfg.initAudioIO(context.Background(), rt) }},
				{name: "in-run recovery", run: func() { cfg.tryAudioRecovery(rt, 2) }},
			}

			for _, init := range inits {
				buf <- rt.BeepBufferStart // stale: queued while no stream consumed it

				init.run()

				require.Len(t, slots(), 1, init.name)
				assert.Equal(t, buf, rt.Ports[0].PlaybackBuffer, "%s: the field must not be reassigned", init.name)
				assert.Equal(t, buf, slots()[0].BeepBuf, "%s: the stream drains the published buffer", init.name)
				assert.Empty(t, buf, "%s: stale frames discarded", init.name)
			}
		})
	}
}

// TestStartHardwareAudio_RecoveryDoesNotRaceReaders runs a recovery while
// another goroutine queues announcement frames; under -race it fails if the
// recovery writes PlaybackBuffer.
func TestStartHardwareAudio_RecoveryDoesNotRaceReaders(t *testing.T) {
	cfg, rt, _ := playbackRuntime(t, nil)
	stop := make(chan struct{})
	done := make(chan struct{})
	started := make(chan struct{})

	go func() {
		defer close(done)

		close(started)

		for {
			select {
			case <-stop:
				return
			default:
				cfg.queueLocalAudioFrame(rt, rt.BeepBufferStart)
			}
		}
	}()

	t.Cleanup(func() {
		close(stop)
		<-done
	})

	<-started

	for range 100 {
		require.True(t, cfg.tryAudioRecovery(rt, 2))
	}
}

// ─── none control source ─────────────────────────────────────────────────────

// TestNone_Start runs the whole start-up with real sockets on the loopback
// interface: the settings pass, the talk groups come up, and no audio does.
func TestNone_Start(t *testing.T) {
	ready := make(chan struct{})

	cfg := noneConfig(t, zerolog.Nop())
	cfg.Enable = true
	cfg.Iface = "lo"
	cfg.ControlSource = " None "
	// Real talk groups, so SelectTalkGroup finds them; only the first is on.
	tgs := config.GetMulticastTalkGroups()
	on, off := true, false
	cfg.McastPorts = []McastPortConfig{
		{Address: tgs[0].Address, Port: tgs[0].Port, Send: true, Receive: true, InitSendEnabled: &on, InitReceiveEnabled: &on},
		{Address: tgs[1].Address, Port: tgs[1].Port, Send: true, Receive: true, InitSendEnabled: &off, InitReceiveEnabled: &off},
	}
	cfg.LinkProbe = (&fakeLinkProbe{}).linkProbe()
	cfg.GPIOSelectorEnable = true
	// The last hook before the run loop: by now audio I/O and the announcer
	// have been dealt with.
	cfg.gpioSelectorSupportedFn = func() bool {
		close(ready)

		return false
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	var startErr error

	go func() {
		defer close(done)

		startErr = cfg.Start(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	select {
	case <-ready:
	case <-done:
		t.Fatalf("Start returned early: %v", startErr)
	}

	svc := Default()
	require.NotNil(t, svc)
	require.Len(t, svc.Rt.Ports, 2)

	for _, pc := range svc.Rt.Ports {
		assert.NotNil(t, pc.Receiver)
		assert.NotNil(t, pc.Jitter)
		assert.False(t, pc.playbackStreamInstalled())
	}

	assert.Nil(t, svc.Rt.Broadcast())
	assert.Nil(t, svc.Rt.WebBridge)
	assert.Nil(t, svc.Rt.WebEvtSrc)
	assert.Nil(t, svc.Rt.Announcer)
	assert.NotNil(t, svc.Rt.Link, "the link watcher still runs")

	// Talk group controls, status and the snapshot work without audio.
	enabled := func() (send, receive []bool) {
		states, err := svc.TalkGroupStates()
		require.NoError(t, err)

		for _, st := range states {
			send = append(send, st.SendEnabled)
			receive = append(receive, st.ReceiveEnabled)
		}

		return send, receive
	}
	assertEnabled := func(wantSend, wantReceive []bool) {
		t.Helper()

		send, receive := enabled()
		assert.Equal(t, wantSend, send, "send")
		assert.Equal(t, wantReceive, receive, "receive")
	}

	assertEnabled([]bool{true, false}, []bool{true, false})

	require.NoError(t, svc.EnableTalkGroupSend(1, true))
	assertEnabled([]bool{true, true}, []bool{true, false})
	require.NoError(t, svc.EnableTalkGroupReceive(1, true))
	assertEnabled([]bool{true, true}, []bool{true, true})
	require.NoError(t, svc.EnableTalkGroupSend(1, false))
	require.NoError(t, svc.EnableTalkGroupReceive(1, false))
	assertEnabled([]bool{true, false}, []bool{true, false})

	// A selection is what an announcer would speak; here nothing does, and
	// every other listener still hears of it.
	selected := make(chan talkgroup.Event, 1)

	svc.Rt.Events.Add(func(ev talkgroup.Event) {
		if ev.Kind == talkgroup.KindSelected {
			selected <- ev
		}
	})

	require.NoError(t, svc.SelectTalkGroup(2, talkgroup.SourceRPC))
	assertEnabled([]bool{false, true}, []bool{false, true})
	assert.Equal(t, 2, svc.ActiveTalkGroup())
	require.Len(t, selected, 1)

	ev := <-selected
	assert.Equal(t, 2, ev.Channel)
	assert.Equal(t, 1, ev.Prev)

	assert.False(t, svc.IsBroadcasting())
	assert.False(t, svc.PTTBlockedNoPeers())

	var snap CommsSnapshot

	svc.Snapshot(&snap)
	assert.True(t, snap.Enabled)
	assert.Equal(t, controlSourceNone, snap.ControlSource)
	assert.Len(t, snap.Ports, 2)

	cancel()
	<-done
	require.NoError(t, startErr)
}

// Start itself runs the detection. An interface that does not exist stops the
// start-up right after it, before any device or socket is opened.
func TestNone_StartDetectsNoCard(t *testing.T) {
	for _, tt := range []struct {
		src  string
		want int
	}{
		{src: defaultCtrlSrc, want: 1},
		{src: controlSourceNone, want: 0},
	} {
		calls := 0
		cfg := &CommsConfig{
			Log: zerolog.Nop(), Enable: true, Iface: "nosuchif0", ControlSource: tt.src,
			detectALSACardFn: func() { calls++ },
		}

		require.ErrorContains(t, cfg.Start(context.Background()), "nosuchif0")
		assert.Equal(t, tt.want, calls, "source %q", tt.src)
	}
}

func TestHasLocalAudio(t *testing.T) {
	for _, tt := range []struct {
		src  string
		want bool
	}{
		{src: "", want: true}, // normalizes to openvlm
		{src: defaultCtrlSrc, want: true},
		{src: defaultControlSourceNanoPTT, want: true},
		{src: controlSourceROIP, want: true},
		{src: controlSourceBS22, want: true},
		{src: controlSourceBlueALSAXEvent, want: true},
		{src: controlSourceWeb, want: false},
		{src: controlSourceNone, want: false},
		{src: " None ", want: false},
	} {
		cfg := &CommsConfig{ControlSource: tt.src}
		assert.Equal(t, tt.want, cfg.hasLocalAudio(), "source %q", tt.src)
	}
}

// noneConfig returns a none-source config that fails the test if anything
// opens a sound card, detects one or applies the mixer levels.
func noneConfig(t *testing.T, log zerolog.Logger) *CommsConfig {
	t.Helper()

	return &CommsConfig{
		Log:           log,
		ControlSource: controlSourceNone,
		startHardwareAudioFn: func(*CommsRuntime) (func(), error) {
			t.Error("none must not open a sound card")

			return func() {}, nil
		},
		detectALSACardFn:  func() { t.Error("none must not detect a sound card") },
		AudioMixerStartup: func(*zerolog.Logger) { t.Error("none must not touch the mixer") },
	}
}

func TestNone_NoLocalAudio(t *testing.T) {
	t.Run("audio init", func(t *testing.T) {
		var logs bytes.Buffer

		cfg := noneConfig(t, zerolog.New(&logs))
		rt := newTestRuntime(nil)

		assert.Nil(t, cfg.initAudioIO(context.Background(), rt))
		assert.Nil(t, rt.WebBridge, "no browser either")
		assert.Nil(t, rt.Broadcast())
		assert.Empty(t, logs.String(), "a missing sound card is not worth a word")
	})

	t.Run("mixer startup", func(*testing.T) {
		noneConfig(t, zerolog.Nop()).applyMixerStartup(nil)
	})

	// The web source opens no streams but has always re-applied the mixer
	// levels at start; only none drops that.
	t.Run("mixer startup elsewhere", func(t *testing.T) {
		for _, src := range []string{defaultCtrlSrc, controlSourceWeb} {
			calls := 0
			cfg := &CommsConfig{ControlSource: src, AudioMixerStartup: func(*zerolog.Logger) { calls++ }}

			cfg.applyMixerStartup(nil)

			assert.Equal(t, 1, calls, "source %q", src)
		}
	})

	t.Run("announcer", func(t *testing.T) {
		// openvlm is the counterpart that shows the same call does start a
		// player when there is a speaker.
		for _, tt := range []struct {
			src  string
			want bool
		}{
			{src: defaultCtrlSrc, want: true},
			{src: controlSourceWeb, want: false},
			{src: controlSourceNone, want: false},
		} {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel() // ends the player's goroutine

				rt := newTestRuntime(nil)
				rt.Events = talkgroup.NewRegistry(zerolog.Nop())
				cfg := &CommsConfig{Log: zerolog.Nop(), ControlSource: tt.src}

				cfg.startAnnouncer(ctx, rt)

				assert.Equal(t, tt.want, rt.Announcer != nil, "source %q", tt.src)
			})
		}
	})

	t.Run("card detection at start", func(t *testing.T) {
		for _, tt := range []struct {
			src  string
			want int
		}{
			{src: defaultCtrlSrc, want: 1},
			{src: controlSourceROIP, want: 1},
			{src: defaultControlSourceNanoPTT, want: 0},
			{src: controlSourceWeb, want: 0},
			{src: controlSourceNone, want: 0},
		} {
			calls := 0
			cfg := &CommsConfig{ControlSource: tt.src, detectALSACardFn: func() { calls++ }}

			cfg.detectCardAtStart()

			assert.Equal(t, tt.want, calls, "source %q", tt.src)
		}
	})

	t.Run("no recovery in Run", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs bytes.Buffer

			cfg := noneConfig(t, zerolog.New(&logs).Level(zerolog.WarnLevel))
			cfg.audioRecoveryInterval = defaultAudioRecoveryInterval
			rt := &CommsRuntime{}

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})

			go func() {
				defer close(done)

				cfg.Run(ctx, rt, control.NewIdleSource())
			}()

			time.Sleep(time.Hour) // fake: 360 recovery intervals
			synctest.Wait()

			select {
			case <-done:
				t.Fatal("Run returned while its context was live")
			default:
			}

			cancel()
			<-done

			assert.Empty(t, logs.String())
		})
	})
}

// With no playback stream nothing consumes the jitter buffers. The receive
// loop must keep reading past a full buffer, and the buffer must stay at its
// fixed size.
func TestNone_ReceiveRunsWithoutAConsumer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const frames = 10 * rtp.MaxDepth

		cfg := noneConfig(t, zerolog.Nop())
		reader := newFakeChanReader()
		rt := newTestRuntime(nil)
		pc := rt.Ports[0]
		pc.Receiver = rtp.NewSwappableReceiver(reader)

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})

		go func() {
			defer close(done)

			cfg.Run(ctx, rt, control.NewIdleSource())
		}()

		src := netip.MustParseAddrPort("192.0.2.1:5004")

		for seq := range frames {
			reader.packets <- mockPacket{data: marshalRTP(t, uint16(seq)), src: src}

			time.Sleep(frameDuration)
		}

		synctest.Wait()

		assert.Equal(t, int64(frames), pc.RxPkts.Load())
		assert.Equal(t, int64(frames), pc.RxPushed.Load()+pc.RxPushRejected.Load())

		cancel()
		require.NoError(t, reader.Close())
		<-done

		// Drain as a late consumer would: a full buffer and no more.
		held := 0

		for {
			payload, ready, skipped := pc.Jitter.PopReady()
			if ready {
				pc.Jitter.ReleasePayload(payload)

				held++
			} else if !skipped {
				break
			}
		}

		assert.Equal(t, rtp.MaxDepth, held)
	})
}

// marshalRTP returns one RTP datagram with sequence number seq.
func marshalRTP(t *testing.T, seq uint16) []byte {
	t.Helper()

	data, err := (&pionrtp.Packet{
		Header:  pionrtp.Header{Version: 2, SequenceNumber: seq, SSRC: 0x1234},
		Payload: []byte{0xAA, 0xBB},
	}).Marshal()
	require.NoError(t, err)

	return data
}
