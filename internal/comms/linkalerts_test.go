package comms

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmanet/openmanetd/internal/comms/announce"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
	"github.com/openmanet/openmanetd/internal/comms/webaudio"
)

// linkAlertsOn returns both features on with the spec defaults.
func linkAlertsOn() *linkwatch.Settings {
	return &linkwatch.Settings{
		NoPeersBlock:  true,
		RestoredTone:  true,
		RestoredAfter: 3 * time.Minute,
		PeerTimeout:   10 * time.Second,
	}
}

// cfgWithSettings returns a silent config whose LinkAlerts reads *s on
// every call, so a test can flip a setting between presses.
func cfgWithSettings(s *linkwatch.Settings) *CommsConfig {
	cfg := newSilentComms()
	cfg.LinkAlerts = func() linkwatch.Settings { return *s }

	return cfg
}

// isolatedLink returns a watcher whose probe always reports neighbors
// fresh neighbors, or err, and whose settings read *s.
func isolatedLink(t *testing.T, s *linkwatch.Settings, neighbors int, err error) *linkwatch.Watcher {
	t.Helper()

	w := linkwatch.New(zerolog.Nop(), linkwatch.Deps{
		Probe: func(time.Duration) (linkwatch.Counts, error) {
			return linkwatch.Counts{Neighbors: neighbors}, err
		},
		Settings: func() linkwatch.Settings { return *s },
	})
	require.NotNil(t, w)

	return w
}

// watchedRuntime builds a runtime whose watcher comes from startLinkWatch,
// driven by a fake probe (zero neighbors) and the linkNow fake clock. web
// installs a WebBridge after the watcher is built, the order Start uses
// (startLinkWatch runs before initAudioIO), so the web-mode tests also pin
// that OnRestored resolves rt.WebBridge when it fires.
func watchedRuntime(t *testing.T, s *linkwatch.Settings, web bool) (*CommsConfig, *CommsRuntime, *fakeLinkProbe, *fakeLinkClock) {
	t.Helper()

	probe := &fakeLinkProbe{}
	clock := newFakeLinkClock()

	cfg := cfgWithSettings(s)
	cfg.LinkProbe = probe.linkProbe()
	cfg.linkNow = clock.now

	rt := newTestRuntime(&mockStream{})

	cfg.startLinkWatch(rt)
	require.NotNil(t, rt.Link)

	if web {
		rt.WebBridge = webaudio.NewBridge(zerolog.Nop(), func([]byte) {})
	}

	return cfg, rt, probe, clock
}

// pttBlocked returns the watcher's refused-press counter.
func pttBlocked(t *testing.T, w *linkwatch.Watcher) int64 {
	t.Helper()

	var snap linkwatch.Snapshot

	w.Snapshot(&snap)

	return snap.PTTBlocked
}

// bufferedFrames drains and returns every frame queued on port 0.
func bufferedFrames(rt *CommsRuntime) [][]int16 {
	var out [][]int16

	for {
		select {
		case f := <-rt.Ports[0].PlaybackBuffer:
			out = append(out, f)
		default:
			return out
		}
	}
}

// assertTransmitted checks that a press opened the TX gate exactly as it
// does without link alerts: start beep, no cue, nothing counted.
func assertTransmitted(t *testing.T, rt *CommsRuntime, stream *mockStream) {
	t.Helper()

	assert.True(t, rt.Broadcasting.Load(), "press must transmit")
	assert.Equal(t, 1, stream.txEnableCalls, "TX gate must open once")
	assert.Equal(t, [][]int16{rt.BeepBufferStart}, bufferedFrames(rt), "start beep, not a cue")
	assert.Equal(t, int64(0), pttBlocked(t, rt.Link), "nothing refused")
}

// ─── beginTransmission refusal ───────────────────────────────────────────────

func TestBeginTransmission_IsolatedBlocks(t *testing.T) {
	s := linkAlertsOn()
	cfg := cfgWithSettings(s)
	// An hour-long settle wait: a refusal that reached transmitSettleWait
	// (or slept at all) would blow the deadline below.
	cfg.PttStartDelayMs = int(time.Hour / time.Millisecond)

	stream := &mockStream{}
	rt := newTestRuntime(stream)
	rt.Link = isolatedLink(t, s, 0, nil)

	done := make(chan struct{})

	go func() {
		defer close(done)

		cfg.beginTransmission(rt)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a refused press must return without waiting for the TX settle window")
	}

	assert.False(t, rt.Broadcasting.Load(), "refused press must not set Broadcasting")
	assert.Equal(t, 0, stream.txEnableCalls, "TX gate must stay closed")
	assert.Equal(t, [][]int16{rt.BeepBufferStop}, bufferedFrames(rt),
		"the fallback cue (stop beep) replaces the start beep")
	assert.Equal(t, int64(1), pttBlocked(t, rt.Link))
}

// recordingAnnouncer starts a real announce.Player whose enqueue records
// frames on the returned channel. Its Run goroutine is joined in Cleanup.
func recordingAnnouncer(t *testing.T) (*announce.Player, <-chan []int16) {
	t.Helper()

	// Larger than one cue (19 frames), so the recording enqueue never drops.
	frames := make(chan []int16, 32)

	return runAnnouncer(t, func(f []int16) bool {
		select {
		case frames <- f:
			return true
		default:
			return false
		}
	}), frames
}

// runAnnouncer starts a real announce.Player on enqueue. Its Run goroutine is
// joined in Cleanup.
func runAnnouncer(t *testing.T, enqueue func([]int16) bool) *announce.Player {
	t.Helper()

	player, err := announce.New(zerolog.Nop(), enqueue)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		player.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	return player
}

func TestBeginTransmission_IsolatedPlaysCueThroughAnnouncer(t *testing.T) {
	player, frames := recordingAnnouncer(t)

	s := linkAlertsOn()
	cfg := cfgWithSettings(s)
	stream := &mockStream{}
	rt := newTestRuntime(stream)
	rt.Announcer = player
	rt.Link = isolatedLink(t, s, 0, nil)

	cfg.beginTransmission(rt)

	select {
	case f := <-frames:
		assert.Equal(t, announce.CueFrames(announce.CueNoPeers)[0], f, "first frame is the no-peers cue")
	case <-time.After(5 * time.Second):
		t.Fatal("announcer never played the no-peers cue")
	}

	assert.False(t, rt.Broadcasting.Load())
	assert.Equal(t, 0, stream.txEnableCalls)
	assert.Empty(t, bufferedFrames(rt), "the announcer path must not also queue the fallback beep")
	assert.Equal(t, int64(1), pttBlocked(t, rt.Link))
}

func TestBeginTransmission_BlockOffTransmits(t *testing.T) {
	s := linkAlertsOn()
	s.NoPeersBlock = false
	cfg := cfgWithSettings(s)

	stream := &mockStream{}
	rt := newTestRuntime(stream)
	rt.Link = isolatedLink(t, s, 0, nil)

	cfg.beginTransmission(rt)

	assertTransmitted(t, rt, stream)
}

func TestBeginTransmission_ROIPIgnoresBlock(t *testing.T) {
	s := linkAlertsOn()
	cfg := cfgWithSettings(s)
	cfg.ControlSource = controlSourceROIP

	stream := &mockStream{}
	rt := newTestRuntime(stream)
	rt.Link = isolatedLink(t, s, 0, nil)

	cfg.beginTransmission(rt)

	assertTransmitted(t, rt, stream)
}

func TestBeginTransmission_UnknownLinkTransmits(t *testing.T) {
	s := linkAlertsOn()
	cfg := cfgWithSettings(s)

	stream := &mockStream{}
	rt := newTestRuntime(stream)
	rt.Link = isolatedLink(t, s, 0, errors.New("batctl snapshot not ready"))

	cfg.beginTransmission(rt)

	assertTransmitted(t, rt, stream)
}

func TestBeginTransmission_NilLinkTransmits(t *testing.T) {
	cfg := cfgWithSettings(linkAlertsOn())

	stream := &mockStream{}
	rt := newTestRuntime(stream)

	cfg.beginTransmission(rt)

	assertTransmitted(t, rt, stream)
}

// In web mode the SendPTTEvent handler decides, once, and can tell the client;
// the transmit path must not refuse again behind its back.
func TestBeginTransmission_WebModeLeavesRefusalToTheRPC(t *testing.T) {
	s := linkAlertsOn()
	cfg := cfgWithSettings(s)

	stream := &mockStream{}
	rt := newTestRuntime(stream)
	rt.WebBridge = webaudio.NewBridge(zerolog.Nop(), func([]byte) {})
	rt.Link = isolatedLink(t, s, 0, nil)

	cfg.beginTransmission(rt)

	assert.True(t, rt.Broadcasting.Load())
	assert.Empty(t, bufferedFrames(rt), "web mode: the device stays silent")
	assert.Equal(t, int64(0), pttBlocked(t, rt.Link))
}

// Browser audio is not gated by the PTT state machine, so with no transmission
// open it is dropped while no peer can hear it, whatever the client did after a
// refusal. An accepted transmission is never cut off mid-sentence, as on
// hardware PTT.
func TestWebAudio_DroppedWhileIsolated(t *testing.T) {
	tests := []struct {
		name         string
		block        bool
		neighbors    int
		probeErr     error
		broadcasting bool
		wantSends    int
	}{
		{name: "isolated", block: true},
		{name: "open transmission is not cut", block: true, broadcasting: true, wantSends: 1},
		{name: "connected", block: true, neighbors: 2, wantSends: 1},
		{name: "block off", wantSends: 1},
		{name: "unknown link never drops", block: true, probeErr: errors.New("no snapshot"), wantSends: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := linkAlertsOn()
			s.NoPeersBlock = tt.block
			cfg := cfgWithSettings(s)
			cfg.ControlSource = controlSourceWeb

			rt := newTestRuntime(&mockStream{})
			rt.Link = isolatedLink(t, s, tt.neighbors, tt.probeErr)
			cfg.initAudioIO(context.Background(), rt)
			require.NotNil(t, rt.WebBridge)

			rt.Broadcasting.Store(tt.broadcasting)
			rt.WebBridge.InjectTxFrame([]byte{1, 2, 3})

			sender, ok := rt.Ports[0].RTPSess.(*mockRTPSender)
			require.True(t, ok)

			sender.mu.Lock()
			defer sender.mu.Unlock()

			assert.Len(t, sender.Payloads, tt.wantSends)
		})
	}
}

func TestBeginTransmission_SettingsReadLive(t *testing.T) {
	s := linkAlertsOn()
	cfg := cfgWithSettings(s)

	stream := &mockStream{}
	rt := newTestRuntime(stream)
	rt.Link = isolatedLink(t, s, 0, nil)

	cfg.beginTransmission(rt)
	require.False(t, rt.Broadcasting.Load(), "block on: refused")
	require.Equal(t, [][]int16{rt.BeepBufferStop}, bufferedFrames(rt), "refusal cue")

	s.NoPeersBlock = false

	cfg.beginTransmission(rt)

	assert.True(t, rt.Broadcasting.Load(), "block turned off: the next press transmits")
	assert.Equal(t, 1, stream.txEnableCalls)
	assert.Equal(t, [][]int16{rt.BeepBufferStart}, bufferedFrames(rt))
	assert.Equal(t, int64(1), pttBlocked(t, rt.Link), "only the first press was refused")
}

// TestBeginTransmission_CancelsInFlightCue pins that a press that goes on to
// transmit stops a cue already playing, so it neither overlaps the start beep
// nor reaches the mic once the TX gate opens.
func TestBeginTransmission_CancelsInFlightCue(t *testing.T) {
	gate := newFakeGatedEnqueue()
	player := runAnnouncer(t, gate.enqueue)
	t.Cleanup(gate.close) // runs first: unparks the player before the join

	cfg := newSilentComms()
	stream := &mockStream{}
	rt := newTestRuntime(stream)
	rt.Announcer = player

	player.Cue(announce.CueLinkRestored)

	select {
	case <-gate.entered: // the first cue frame is in flight
	case <-time.After(5 * time.Second):
		t.Fatal("announcer never started the cue")
	}

	// The settle wait outlasts a frame interval, so the next cue frame is
	// due by the time the in-flight one is released.
	cfg.beginTransmission(rt)
	require.True(t, rt.Broadcasting.Load())

	gate.release <- struct{}{}

	select {
	case <-gate.entered:
		t.Fatal("the cue kept playing after the press started transmitting")
	case <-time.After(200 * time.Millisecond): // ten frame intervals
	}

	assert.Equal(t, [][]int16{rt.BeepBufferStart}, bufferedFrames(rt), "start beep queued")
	assert.Equal(t, 1, stream.txEnableCalls)
}

// ─── No playback while transmitting ──────────────────────────────────────────

// runPlaybackAnnouncer gives port 0 a running playback stream and starts a
// player wired to queueLocalAudioFrame, as startAnnouncer wires it.
func runPlaybackAnnouncer(t *testing.T, cfg *CommsConfig, rt *CommsRuntime) *announce.Player {
	t.Helper()

	rt.Ports[0].setPlaybackStream(&fakeAudioStream{})
	rt.Ports[0].markPlaybackRunning()

	return runAnnouncer(t, func(f []int16) bool { return cfg.queueLocalAudioFrame(rt, f) })
}

// TestAnnouncement_RefusedWhileTransmitting pins that a talk group selected
// during a press is not announced, during or after it: the frames would go into
// the mic, and endTransmission cancels the request (see
// TestEndTransmission_CancelsAnnouncementRequestedMidPress).
func TestAnnouncement_RefusedWhileTransmitting(t *testing.T) {
	cfg := newSilentComms()
	rt := newTestRuntime(&mockStream{})
	player := runPlaybackAnnouncer(t, cfg, rt)
	rt.Announcer = player

	cfg.beginTransmission(rt)
	require.Equal(t, [][]int16{rt.BeepBufferStart}, bufferedFrames(rt))

	player.Announce(2) // what the talk group registry listener does

	// The player counts every refused frame.
	var snap announce.Snapshot

	require.Eventually(t, func() bool {
		player.Snapshot(&snap)

		return snap.FrameDrops >= 3
	}, 5*time.Second, time.Millisecond)

	assert.Empty(t, bufferedFrames(rt), "nothing may reach the speaker during TX")
}

// TestEndTransmission_CancelsAnnouncementRequestedMidPress pins that releasing
// the key stops an announcement the player was still pacing out (and refusing)
// during the press, so its tail never plays after the release.
//
// The enqueue fake parks the player inside its first call, so the release
// happens with a frame in flight. That frame is refused (decided at entry,
// while the key is down). A canceled player must then never call enqueue
// again; require.Never polls for that.
func TestEndTransmission_CancelsAnnouncementRequestedMidPress(t *testing.T) {
	cfg := newSilentComms()
	rt := newTestRuntime(&mockStream{})
	rt.Ports[0].setPlaybackStream(&fakeAudioStream{})
	rt.Ports[0].markPlaybackRunning()

	entered := make(chan struct{}, 1)
	gate := make(chan struct{})

	var calls atomic.Int64

	player, err := announce.New(zerolog.Nop(), func(f []int16) bool {
		accepted := cfg.queueLocalAudioFrame(rt, f)

		if calls.Add(1) == 1 {
			entered <- struct{}{}

			<-gate
		}

		return accepted
	})
	require.NoError(t, err)

	rt.Announcer = player

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		player.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	cfg.beginTransmission(rt)
	player.Announce(2)

	<-entered // a frame is in flight and was refused: the key is down

	cfg.endTransmission(rt)
	close(gate)

	// The in-flight frame was the only one: a canceled player paces no more,
	// so the wrapper is never entered again. Never polls the counter, it does
	// not sleep.
	require.Never(t, func() bool { return calls.Load() > 1 }, 200*time.Millisecond, time.Millisecond,
		"the announcement kept playing after release")

	assert.Equal(t, [][]int16{rt.BeepBufferStop}, bufferedFrames(rt),
		"only the stop beep: the announcement tail must not play after release")
}

// TestPlayCue_RefusedWhileTransmitting covers a restored cue that fires after a
// press started: the watcher checks Busy before calling OnRestored, so a press
// can land in between.
func TestPlayCue_RefusedWhileTransmitting(t *testing.T) {
	t.Run("stop beep fallback leaves the start beep queued", func(t *testing.T) {
		cfg := newSilentComms()
		rt := newTestRuntime(&mockStream{})

		cfg.beginTransmission(rt)
		cfg.playCue(rt, announce.CueLinkRestored)

		assert.Equal(t, [][]int16{rt.BeepBufferStart}, bufferedFrames(rt))
	})

	t.Run("announcer gets no request", func(t *testing.T) {
		cfg := newSilentComms()
		rt := newTestRuntime(&mockStream{})
		player, frames := recordingAnnouncer(t)
		rt.Announcer = player

		cfg.beginTransmission(rt)
		cfg.playCue(rt, announce.CueLinkRestored)

		select {
		case <-frames:
			t.Fatal("a cue played during TX")
		case <-time.After(200 * time.Millisecond): // ten frame intervals
		}
	})
}

// TestBeginTransmission_RefusalCuePlaysThroughPlaybackPath pins that the
// transmit gate leaves the Denied cue alone: a refused press never sets
// Broadcasting.
func TestBeginTransmission_RefusalCuePlaysThroughPlaybackPath(t *testing.T) {
	s := linkAlertsOn()
	cfg := cfgWithSettings(s)
	rt := newTestRuntime(&mockStream{})
	rt.Announcer = runPlaybackAnnouncer(t, cfg, rt)
	rt.Link = isolatedLink(t, s, 0, nil)

	cfg.beginTransmission(rt)

	select {
	case f := <-rt.Ports[0].PlaybackBuffer:
		assert.Equal(t, announce.CueFrames(announce.CueNoPeers)[0], f)
	case <-time.After(5 * time.Second):
		t.Fatal("the no-peers cue never reached the playback buffer")
	}

	assert.False(t, rt.Broadcasting.Load())
}

// ─── Run event loop ──────────────────────────────────────────────────────────

func TestRun_ReleaseAfterRefusedPressIsSilent(t *testing.T) {
	s := linkAlertsOn()
	cfg := cfgWithSettings(s)

	stream := &mockStream{}
	rt := newRunRuntime(stream)
	rt.Link = isolatedLink(t, s, 0, nil)

	evCh := make(chan control.PTTEvent, 2)
	evCh <- control.PTTDown

	evCh <- control.PTTUp

	close(evCh)

	cfg.Run(context.Background(), rt, &mockEventSource{ch: evCh})

	rt.Ports[0].Receiver.Close()

	assert.False(t, rt.Broadcasting.Load())
	assert.Equal(t, 0, stream.txEnableCalls, "TX gate never opened")
	assert.Equal(t, 0, stream.txDisableCalls, "release of a refused press touches nothing")
	assert.Equal(t, [][]int16{rt.BeepBufferStop}, bufferedFrames(rt),
		"only the refusal cue; the release plays no stop beep")
	assert.Equal(t, int64(1), pttBlocked(t, rt.Link))
}

func TestRun_ToggleWhileIsolatedReplaysCue(t *testing.T) {
	s := linkAlertsOn()
	cfg := cfgWithSettings(s)

	stream := &mockStream{}
	rt := newRunRuntime(stream)
	rt.Link = isolatedLink(t, s, 0, nil)

	evCh := make(chan control.PTTEvent, 2)
	evCh <- control.PTTToggle

	evCh <- control.PTTToggle

	close(evCh)

	cfg.Run(context.Background(), rt, &mockEventSource{ch: evCh})

	rt.Ports[0].Receiver.Close()

	// Each refusal drains the playback buffer before queueing its fallback
	// cue, so the buffer cannot show two cues; the counter proves both
	// toggles were refused (neither was taken as a release).
	assert.Equal(t, int64(2), pttBlocked(t, rt.Link), "both toggles refused")
	assert.False(t, rt.Broadcasting.Load(), "never broadcasting")
	assert.Equal(t, 0, stream.txEnableCalls)
	assert.Equal(t, 0, stream.txDisableCalls)
	assert.Equal(t, [][]int16{rt.BeepBufferStop}, bufferedFrames(rt), "the second refusal re-queued the cue")
}

func TestRun_StartsLinkWatcher(t *testing.T) {
	stepped := make(chan struct{}, 1)

	w := linkwatch.New(zerolog.Nop(), linkwatch.Deps{
		Probe: func(time.Duration) (linkwatch.Counts, error) {
			select {
			case stepped <- struct{}{}:
			default:
			}

			return linkwatch.Counts{Neighbors: 1}, nil
		},
		Settings: func() linkwatch.Settings { return linkwatch.Settings{} },
		Interval: time.Millisecond,
	})
	require.NotNil(t, w)

	rt := newRunRuntime(&mockStream{})
	rt.Link = w

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		newSilentComms().Run(ctx, rt, &mockEventSource{ch: make(chan control.PTTEvent)})
	}()

	t.Cleanup(func() {
		cancel()
		<-done
		rt.Ports[0].Receiver.Close()
	})

	select {
	case <-stepped:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not start the link watcher")
	}
}

// ─── Runtime helpers ─────────────────────────────────────────────────────────

func TestLastRemoteRx_NewestAcrossPorts(t *testing.T) {
	t1 := time.Unix(1_700_000_000, 0)
	t2 := t1.Add(3 * time.Second)

	tests := []struct {
		want  time.Time
		name  string
		marks []time.Time // one per port; zero = never marked
	}{
		{name: "no ports", marks: nil, want: time.Time{}},
		{name: "no port ever marked", marks: []time.Time{{}, {}}, want: time.Time{}},
		{name: "newest on second port", marks: []time.Time{t1, t2}, want: t2},
		{name: "newest on first port", marks: []time.Time{t2, t1}, want: t2},
		{name: "unmarked port skipped", marks: []time.Time{{}, t1}, want: t1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt := &CommsRuntime{}

			for _, m := range tt.marks {
				pc := &PortChannel{}
				if !m.IsZero() {
					pc.RxGate.MarkAt(m)
				}

				rt.Ports = append(rt.Ports, pc)
			}

			got := rt.lastRemoteRx()

			if tt.want.IsZero() {
				assert.Equal(t, time.Time{}, got, "never marked must be the zero time")

				return
			}

			assert.True(t, tt.want.Equal(got), "got %v, want %v", got, tt.want)
		})
	}
}

func TestLinkSettings(t *testing.T) {
	on := linkwatch.Settings{
		NoPeersBlock:  true,
		RestoredTone:  true,
		RestoredAfter: 5 * time.Minute,
		PeerTimeout:   7 * time.Second,
	}
	suppressed := linkwatch.Settings{RestoredAfter: on.RestoredAfter, PeerTimeout: on.PeerTimeout}

	alerts := func() linkwatch.Settings { return on }

	tests := []struct {
		alerts func() linkwatch.Settings
		name   string
		src    string
		want   linkwatch.Settings
	}{
		{name: "nil closure: all off", src: defaultCtrlSrc, alerts: nil, want: linkwatch.Settings{}},
		{name: "roip forces both features off", src: controlSourceROIP, alerts: alerts, want: suppressed},
		{name: "roip is normalized first", src: " ROIP ", alerts: alerts, want: suppressed},
		{name: "openvlm passes through", src: defaultCtrlSrc, alerts: alerts, want: on},
		{name: "web passes through", src: controlSourceWeb, alerts: alerts, want: on},
		{name: "unset source passes through", src: "", alerts: alerts, want: on},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newSilentComms()
			cfg.ControlSource = tt.src
			cfg.LinkAlerts = tt.alerts

			assert.Equal(t, tt.want, cfg.linkSettings())
		})
	}
}

func TestBlockedNoPeers_RecentRTPCountsAsConnected(t *testing.T) {
	s := linkAlertsOn()
	cfg, rt, probe, clock := watchedRuntime(t, s, false)

	rt.Ports[0].RxGate.MarkAt(clock.now().Add(-s.PeerTimeout))
	assert.False(t, cfg.blockedNoPeers(rt), "peer RTP exactly at the peer timeout is fresh")
	assert.Equal(t, 0, probe.getRefreshes(), "a fresh-RTP answer needs no refresh")

	rt.Ports[0].RxGate.MarkAt(clock.now().Add(-s.PeerTimeout - time.Millisecond))
	assert.True(t, cfg.blockedNoPeers(rt), "stale RTP and zero neighbors: isolated")
	assert.Equal(t, 1, probe.getRefreshes(), "an isolated answer asks the cache to refresh")

	s.NoPeersBlock = false

	assert.False(t, cfg.blockedNoPeers(rt), "block off")
	assert.Equal(t, 1, probe.getRefreshes(), "block off never probes, so never refreshes")
}

// ─── startLinkWatch ──────────────────────────────────────────────────────────

func TestStartLinkWatch_NilProbeLeavesLinkNil(t *testing.T) {
	tests := []struct {
		name  string
		probe LinkProbe
	}{
		{name: "no probe", probe: LinkProbe{}},
		{name: "refresh without counts", probe: LinkProbe{Refresh: func() {}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := cfgWithSettings(linkAlertsOn())
			cfg.LinkProbe = tt.probe

			stream := &mockStream{}
			rt := newTestRuntime(stream)

			cfg.startLinkWatch(rt)
			require.Nil(t, rt.Link)

			cfg.beginTransmission(rt)
			assertTransmitted(t, rt, stream)
		})
	}
}

func TestStartLinkWatch_RestoredPlaysCueInHardwareMode(t *testing.T) {
	_, rt, probe, clock := watchedRuntime(t, linkAlertsOn(), false)

	rt.Link.Step()
	require.Equal(t, linkwatch.StateIsolated, rt.Link.State())
	require.Empty(t, bufferedFrames(rt))

	clock.advance(3 * time.Minute)
	probe.setNeighbors(1)
	rt.Link.Step()

	assert.Equal(t, linkwatch.StateConnected, rt.Link.State())
	assert.Equal(t, [][]int16{rt.BeepBufferStop}, bufferedFrames(rt),
		"the fallback cue plays when the announcer is unavailable")
	assert.Equal(t, uint32(1), rt.Link.RestoredCues())
}

// TestStartLinkWatch_RestoredUsesAnnouncerSetLater pins the property that
// lets Start build the watcher before startAnnouncer: OnRestored resolves
// rt.Announcer when it fires, so the rise cue goes through the announcer
// rather than the stop-beep fallback.
func TestStartLinkWatch_RestoredUsesAnnouncerSetLater(t *testing.T) {
	_, rt, probe, clock := watchedRuntime(t, linkAlertsOn(), false)

	player, frames := recordingAnnouncer(t)
	rt.Announcer = player // after startLinkWatch, as in Start

	rt.Link.Step()
	clock.advance(3 * time.Minute)
	probe.setNeighbors(1)
	rt.Link.Step()

	select {
	case f := <-frames:
		assert.Equal(t, announce.CueFrames(announce.CueLinkRestored)[0], f, "first frame is the rise cue")
	case <-time.After(5 * time.Second):
		t.Fatal("announcer never played the link-restored cue")
	}

	assert.Empty(t, bufferedFrames(rt), "the announcer path must not also queue the fallback beep")
	assert.Equal(t, uint32(1), rt.Link.RestoredCues())
}

func TestStartLinkWatch_RestoredSilentInWebMode(t *testing.T) {
	_, rt, probe, clock := watchedRuntime(t, linkAlertsOn(), true)

	rt.Link.Step()
	clock.advance(3 * time.Minute)
	probe.setNeighbors(1)
	rt.Link.Step()

	assert.Empty(t, bufferedFrames(rt), "web mode: the browser plays the cue via the bridge")
	assert.Equal(t, uint32(1), rt.Link.RestoredCues(), "the cue still counts, so the bridge can relay it")
}

// TestStartLinkWatch_RestoredSilentInROIPMode pins that startLinkWatch hands
// the watcher cfg.linkSettings, which forces the restored tone off under
// ROIP, rather than the raw cfg.LinkAlerts: the ROIP speaker output feeds
// the attached radio, so a cue there would go out over the air.
func TestStartLinkWatch_RestoredSilentInROIPMode(t *testing.T) {
	probe := &fakeLinkProbe{}
	clock := newFakeLinkClock()

	cfg := cfgWithSettings(linkAlertsOn())
	cfg.ControlSource = controlSourceROIP
	cfg.LinkProbe = probe.linkProbe()
	cfg.linkNow = clock.now

	rt := newTestRuntime(&mockStream{})

	cfg.startLinkWatch(rt)
	require.NotNil(t, rt.Link)

	rt.Link.Step()
	require.Equal(t, linkwatch.StateIsolated, rt.Link.State())

	clock.advance(3 * time.Minute)
	probe.setNeighbors(1)
	rt.Link.Step()

	assert.Equal(t, linkwatch.StateConnected, rt.Link.State())
	assert.Empty(t, bufferedFrames(rt), "ROIP: no restored cue may reach the speaker")
	assert.Equal(t, uint32(0), rt.Link.RestoredCues(), "ROIP: no restored cue counted")
}

func TestStartLinkWatch_BusyDefersRestoredCue(t *testing.T) {
	tests := []struct {
		busy func(rt *CommsRuntime, on bool)
		name string
	}{
		{name: "transmitting", busy: func(rt *CommsRuntime, on bool) { rt.Broadcasting.Store(on) }},
		{name: "receiving", busy: func(rt *CommsRuntime, on bool) { rt.RemoteRxActive.Store(on) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, rt, probe, clock := watchedRuntime(t, linkAlertsOn(), false)

			rt.Link.Step()
			clock.advance(3 * time.Minute)
			probe.setNeighbors(1)

			tt.busy(rt, true)
			rt.Link.Step()

			assert.Empty(t, bufferedFrames(rt), "no cue while busy")
			assert.Equal(t, uint32(0), rt.Link.RestoredCues())

			tt.busy(rt, false)
			clock.advance(linkwatch.DefaultInterval)
			rt.Link.Step()

			assert.Equal(t, [][]int16{rt.BeepBufferStop}, bufferedFrames(rt), "cue plays once idle")
			assert.Equal(t, uint32(1), rt.Link.RestoredCues())
		})
	}
}

// TestStartLinkWatch_SteadyStateAllocFree pins the resource budget with the
// real comms deps wired in: a watcher tick and the PTT predicate allocate
// nothing once the state has settled.
func TestStartLinkWatch_SteadyStateAllocFree(t *testing.T) {
	// testing.AllocsPerRun must not be called under t.Parallel.
	cfg, rt, _, _ := watchedRuntime(t, linkAlertsOn(), false)

	// Stale peer RTP, so lastRemoteRx and the probe both run every call.
	rt.Ports[0].RxGate.MarkAt(time.Unix(1_700_000_000, 0))

	// Warmup: the Unknown → Isolated transition happens (and logs) once.
	rt.Link.Step()
	require.True(t, cfg.blockedNoPeers(rt))

	allocs := testing.AllocsPerRun(100, func() {
		rt.Link.Step()
		_ = cfg.blockedNoPeers(rt)
	})

	assert.Equal(t, 0.0, allocs, "Step and blockedNoPeers must not allocate in steady state")
}

// ─── Service accessors ───────────────────────────────────────────────────────

func TestService_PTTBlockedNoPeers(t *testing.T) {
	on := linkAlertsOn()
	off := linkAlertsOn()
	off.NoPeersBlock = false

	isolated := newTestRuntime(&mockStream{})
	isolated.Link = isolatedLink(t, on, 0, nil)

	connected := newTestRuntime(&mockStream{})
	connected.Link = isolatedLink(t, on, 2, nil)

	tests := []struct {
		svc  *Service
		name string
		want bool
	}{
		{name: "nil service", svc: nil, want: false},
		{name: "nil runtime", svc: &Service{Cfg: cfgWithSettings(on)}, want: false},
		{name: "nil config", svc: &Service{Rt: isolated}, want: false},
		{name: "no watcher", svc: &Service{Cfg: cfgWithSettings(on), Rt: newTestRuntime(nil)}, want: false},
		{name: "connected", svc: &Service{Cfg: cfgWithSettings(on), Rt: connected}, want: false},
		{name: "isolated, block off", svc: &Service{Cfg: cfgWithSettings(off), Rt: isolated}, want: false},
		{name: "isolated, block on", svc: &Service{Cfg: cfgWithSettings(on), Rt: isolated}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.svc.PTTBlockedNoPeers())
		})
	}

	assert.Equal(t, int64(0), pttBlocked(t, isolated.Link), "the predicate never counts a refusal")
}

func TestService_LinkStatus(t *testing.T) {
	s := linkAlertsOn()

	watched := newTestRuntime(&mockStream{})
	watched.Link = isolatedLink(t, s, 0, nil)
	watched.Link.Step()

	tests := []struct {
		svc       *Service
		name      string
		wantState linkwatch.State
		wantOK    bool
	}{
		{name: "nil service", svc: nil},
		{name: "nil runtime", svc: &Service{Cfg: cfgWithSettings(s)}},
		{name: "no watcher", svc: &Service{Cfg: cfgWithSettings(s), Rt: newTestRuntime(nil)}},
		{
			name:      "watcher",
			svc:       &Service{Cfg: cfgWithSettings(s), Rt: watched},
			wantState: linkwatch.StateIsolated,
			wantOK:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, ok := tt.svc.LinkStatus()

			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantState, st.State)

			if !ok {
				assert.Equal(t, linkwatch.Status{}, st)
			}
		})
	}
}

func TestService_NotePTTBlocked(t *testing.T) {
	t.Run("nil safe", func(t *testing.T) {
		var nilSvc *Service

		assert.NotPanics(t, nilSvc.NotePTTBlocked)
		assert.NotPanics(t, (&Service{}).NotePTTBlocked)
		assert.NotPanics(t, (&Service{Rt: &CommsRuntime{}}).NotePTTBlocked)
	})

	t.Run("counts one refusal", func(t *testing.T) {
		w := isolatedLink(t, linkAlertsOn(), 0, nil)
		svc := &Service{Rt: &CommsRuntime{Link: w}}

		svc.NotePTTBlocked()

		var snap linkwatch.Snapshot
		w.Snapshot(&snap)
		assert.Equal(t, int64(1), snap.PTTBlocked)
	})
}

// ─── none control source ─────────────────────────────────────────────────────

// A node without a headset has no speaker for a cue and no button to refuse,
// so both link alerts are off whatever the config says.
func TestNone_LinkAlertsOff(t *testing.T) {
	on := linkAlertsOn()

	for _, src := range []string{controlSourceNone, " NONE "} {
		t.Run(src, func(t *testing.T) {
			cfg := cfgWithSettings(on)
			cfg.ControlSource = src

			assert.Equal(t, linkwatch.Settings{
				RestoredAfter: on.RestoredAfter,
				PeerTimeout:   on.PeerTimeout,
			}, cfg.linkSettings())
		})
	}
}

func TestNone_LinkRestoredPlaysNothing(t *testing.T) {
	// The watcher never asks for the cue: startLinkWatch hands it the
	// settings with the tone forced off.
	t.Run("watcher", func(t *testing.T) {
		probe := &fakeLinkProbe{}
		clock := newFakeLinkClock()

		cfg := cfgWithSettings(linkAlertsOn())
		cfg.ControlSource = controlSourceNone
		cfg.LinkProbe = probe.linkProbe()
		cfg.linkNow = clock.now

		rt := newTestRuntime(&mockStream{})

		cfg.startLinkWatch(rt)
		require.NotNil(t, rt.Link)

		rt.Link.Step()
		require.Equal(t, linkwatch.StateIsolated, rt.Link.State())

		clock.advance(3 * time.Minute)
		probe.setNeighbors(1)
		rt.Link.Step()

		assert.Equal(t, linkwatch.StateConnected, rt.Link.State())
		assert.Empty(t, bufferedFrames(rt))
		assert.Equal(t, uint32(0), rt.Link.RestoredCues())
	})

	// And the callback itself queues nothing. openvlm is the counterpart that
	// shows the same call does queue a frame when there is a speaker.
	for _, tt := range []struct {
		src  string
		want int
	}{
		{src: controlSourceNone, want: 0},
		{src: defaultCtrlSrc, want: 1},
	} {
		t.Run("callback "+tt.src, func(t *testing.T) {
			cfg := newSilentComms()
			cfg.ControlSource = tt.src
			rt := newTestRuntime(&mockStream{})

			cfg.playRestoredCue(rt)

			assert.Len(t, bufferedFrames(rt), tt.want)
		})
	}
}
