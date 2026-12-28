package comms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmanet/openmanetd/internal/comms/audio"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/openmanet/openmanetd/internal/comms/control/alsa"
	"github.com/openmanet/openmanetd/internal/config"
)

// ─── fakes ───────────────────────────────────────────────────────────────────

// headsetStep is one thing that happened to the headset, and the state of the node at
// that moment.
type headsetStep struct {
	name      string
	card      string // ALSA_CARD
	holder    talker
	headsetOn bool
	broadcast bool // rt.Broadcast() is set
}

// fakeHeadset is a headset that the test plugs in and pulls out. It stands behind the
// seams of runHeadset and writes down what happens, in order.
type fakeHeadset struct {
	t   *testing.T
	cfg *CommsConfig
	rt  *CommsRuntime

	mu      sync.Mutex // protects the fields below
	button  fakeButton // copied for every source that is built
	sound   func() error
	silent  bool // the microphone of the following attempts delivers no frame
	steps   []headsetStep
	buttons []*fakeButton
	mics    []*fakeHeadsetMic

	device atomic.Bool // a radio device is connected
}

// newFakeHeadset returns a headset that is there, on a node with two talk groups and
// ROAPI, and no radio device.
func newFakeHeadset(t *testing.T) *fakeHeadset {
	t.Helper()
	unsetALSACard(t)

	cfg, rt := newRadioNode(t, 2)
	rt.setHeadsetOn(false)
	rt.setDeviceOn(false)

	h := &fakeHeadset{t: t, cfg: cfg, rt: rt}
	rt.deviceConnected = h.device.Load

	cfg.audioInitRetryDelay = defaultAudioInitRetryDelay
	cfg.audioRecoveryInterval = defaultAudioRecoveryInterval
	cfg.RoapiMaxTalk = time.Minute
	cfg.eventSourceFn = h.newSource
	cfg.startHardwareAudioFn = h.openSound
	cfg.detectALSACardFn = func() { h.step("card detected") }
	cfg.AudioMixerStartup = func(*zerolog.Logger) { h.step("mixer set") }

	return h
}

// unsetALSACard clears ALSA_CARD and what detection remembers of it, now and after the
// test.
func unsetALSACard(t *testing.T) {
	t.Helper()
	t.Setenv("ALSA_CARD", "") // puts the old value back after the test
	require.NoError(t, os.Unsetenv("ALSA_CARD"))
	t.Cleanup(control.ForgetDetectedALSACard)
}

func (h *fakeHeadset) step(name string) {
	s := headsetStep{
		name:      name,
		card:      os.Getenv("ALSA_CARD"),
		holder:    h.rt.transmitting(),
		headsetOn: h.rt.radio.headsetOn.Load(),
		broadcast: h.rt.Broadcast() != nil,
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	h.steps = append(h.steps, s)
}

// takeSteps returns the steps since the last call.
func (h *fakeHeadset) takeSteps() []headsetStep {
	synctest.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()

	steps := h.steps
	h.steps = nil

	return steps
}

// takeNames returns the names of the steps since the last call.
func (h *fakeHeadset) takeNames() []string {
	var names []string
	for _, s := range h.takeSteps() {
		names = append(names, s.name)
	}

	return names
}

// next says how the button of the following attempts behaves.
func (h *fakeHeadset) next(b fakeButton) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.button = b
}

// nextSound has open decide whether the sound card opens from now on. Nil opens it.
func (h *fakeHeadset) nextSound(open func() error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.sound = open
}

// nextSilent says whether the microphone of the following attempts delivers no frame.
func (h *fakeHeadset) nextSilent(silent bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.silent = silent
}

func (h *fakeHeadset) newSource(log zerolog.Logger) (control.EventSource, error) {
	h.step("source built")

	h.mu.Lock()
	defer h.mu.Unlock()

	b := h.button
	if b.buildErr != nil {
		return nil, b.buildErr
	}

	b.log = log
	b.step = h.step
	b.opened = make(chan struct{})
	b.unplugged = make(chan struct{})
	b.presses = make(chan control.PTTEvent)
	b.volume = make(chan control.AuxEvent)
	h.buttons = append(h.buttons, &b)

	if b.plain {
		return plainSource{&b}, nil
	}

	return &b, nil
}

func (h *fakeHeadset) openSound(rt *CommsRuntime) (func(), error) {
	h.step("sound opens")

	h.mu.Lock()
	open := h.sound
	h.mu.Unlock()

	if open != nil {
		if err := open(); err != nil {
			return nil, err
		}
	}

	mic := &fakeHeadsetMic{step: h.step}

	h.mu.Lock()
	mic.silent = h.silent
	h.mics = append(h.mics, mic)
	h.mu.Unlock()

	rt.SetBroadcast(mic)

	return func() { h.step("sound closed") }, nil
}

// lastButton returns the source that was built last, lastMic the microphone.
func (h *fakeHeadset) lastButton() *fakeButton {
	h.t.Helper()
	synctest.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()

	require.NotEmpty(h.t, h.buttons)

	return h.buttons[len(h.buttons)-1]
}

func (h *fakeHeadset) lastMic() *fakeHeadsetMic {
	h.t.Helper()
	synctest.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()

	require.NotEmpty(h.t, h.mics)

	return h.mics[len(h.mics)-1]
}

// run starts runHeadset and returns once it waits. The returned stop cancels it and
// returns when it has ended, which must take no time.
func (h *fakeHeadset) run() (stop func()) {
	ctx, cancel := context.WithCancel(h.t.Context())
	done := make(chan struct{})

	go func() {
		defer close(done)

		h.cfg.runHeadset(ctx, h.rt)
	}()

	synctest.Wait()

	stop = sync.OnceFunc(func() {
		start := time.Now()

		cancel()
		<-done
		assert.Zero(h.t, time.Since(start), "it waited before it returned")
	})
	h.t.Cleanup(stop)

	return stop
}

// press sends events from the button, one after the other.
func (h *fakeHeadset) press(events ...control.PTTEvent) {
	h.t.Helper()

	b := h.lastButton()
	for _, ev := range events {
		b.presses <- ev

		synctest.Wait()
	}
}

// tones returns the first sample of every tone that waits to be played: -1 for the start
// tone and -2 for the stop tone.
func (h *fakeHeadset) tones() []int16 {
	synctest.Wait()

	var tones []int16

	for {
		select {
		case frame := <-h.rt.Ports[0].PlaybackBuffer:
			tones = append(tones, frame[0])
		default:
			return tones
		}
	}
}

// requirePresent fails unless the headset takes part.
func (h *fakeHeadset) requirePresent() {
	h.t.Helper()
	synctest.Wait()
	require.True(h.t, h.rt.radio.headsetOn.Load(), "the headset is not on")
	require.NotNil(h.t, h.rt.Broadcast())
}

// assertGone fails unless nothing of the headset is left.
func (h *fakeHeadset) assertGone() {
	h.t.Helper()
	synctest.Wait()
	assert.False(h.t, h.rt.radio.headsetOn.Load(), "the headset is still on")
	assert.Nil(h.t, h.rt.Broadcast())
	assert.NotEqual(h.t, talkerHeadset, h.rt.transmitting())
}

// fakeButton is the button of a fakeHeadset. The zero value opens at once.
type fakeButton struct {
	log  zerolog.Logger
	step func(string)

	opened    chan struct{}
	unplugged chan struct{}
	presses   chan control.PTTEvent
	volume    chan control.AuxEvent

	buildErr  error         // the source cannot be built
	opensIn   time.Duration // how long the open takes
	stopsIn   time.Duration // how long it takes to stop after its context has ended
	absent    bool          // the open fails
	neverOpen bool          // the open neither succeeds nor fails
	plain     bool          // the source implements only EventSource
}

var (
	_ control.OpenReporter   = (*fakeButton)(nil)
	_ control.AuxEventSource = (*fakeButton)(nil)
)

func (b *fakeButton) Opened() <-chan struct{} { return b.opened }

func (b *fakeButton) AuxEvents() <-chan control.AuxEvent { return b.volume }

func (b *fakeButton) unplug() { close(b.unplugged) }

func (b *fakeButton) Events(ctx context.Context) <-chan control.PTTEvent {
	out := make(chan control.PTTEvent, 4) // as many as the real sources queue

	go func() {
		defer close(out)
		defer close(b.volume)

		if b.neverOpen {
			<-ctx.Done()
			b.step("button closed")

			return
		}

		if !sleepCtx(ctx, b.opensIn) {
			return
		}

		if b.absent {
			b.log.Error().Msg("fake button: not there")

			return
		}

		b.step("button open")
		close(b.opened)
		b.forward(ctx, out)
		time.Sleep(b.stopsIn)
		b.step("button closed")
	}()

	return out
}

func (b *fakeButton) forward(ctx context.Context, out chan<- control.PTTEvent) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-b.unplugged:
			return
		case ev := <-b.presses:
			select {
			case out <- ev:
			case <-ctx.Done():
				return
			}
		}
	}
}

// plainSource hides everything but Events, like the evdev source.
type plainSource struct{ control.EventSource }

// fakeHeadsetMic is a capture stream that delivers frames until it dies.
type fakeHeadsetMic struct {
	fakeAudioStream

	step func(string)

	micMu  sync.Mutex // protects the fields below
	last   time.Time  // the last frame; zero while they keep coming
	silent bool       // there was no frame yet
	txOn   bool
	stall  time.Duration // how long the next LastFrameAt stands still
}

func (m *fakeHeadsetMic) LastFrameAt() time.Time {
	m.micMu.Lock()
	stall := m.stall
	m.stall = 0
	m.micMu.Unlock()

	time.Sleep(stall)

	m.micMu.Lock()
	defer m.micMu.Unlock()

	if m.last.IsZero() && !m.silent {
		return time.Now()
	}

	return m.last
}

// deliver has the frames come, from now on.
func (m *fakeHeadsetMic) deliver() {
	m.micMu.Lock()
	defer m.micMu.Unlock()

	m.silent, m.last = false, time.Time{}
}

// die makes now the time of the last frame.
func (m *fakeHeadsetMic) die() {
	m.micMu.Lock()
	defer m.micMu.Unlock()

	m.last = time.Now()
}

func (m *fakeHeadsetMic) SetTxEnabled(on bool) {
	if !on {
		m.step("microphone off")
	}

	m.micMu.Lock()
	defer m.micMu.Unlock()

	m.txOn = on
}

func (m *fakeHeadsetMic) transmits() bool {
	synctest.Wait()
	m.micMu.Lock()
	defer m.micMu.Unlock()

	return m.txOn
}

// headsetLog collects log lines.
type headsetLog struct {
	mu  sync.Mutex // protects buf
	buf bytes.Buffer
}

func (l *headsetLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.buf.Write(p) // never fails

	return len(p), nil
}

// take returns the lines since the last call, once every goroutine of the bubble waits.
func (l *headsetLog) take(t *testing.T) []map[string]any {
	t.Helper()
	synctest.Wait()

	return l.takeNow(t)
}

// takeNow is take without a bubble.
func (l *headsetLog) takeNow(t *testing.T) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()

	var lines []map[string]any

	dec := json.NewDecoder(&l.buf)
	dec.UseNumber()

	for dec.More() {
		var line map[string]any

		require.NoError(t, dec.Decode(&line))
		lines = append(lines, line)
	}

	l.buf.Reset()

	return lines
}

// aboveDebug returns the messages above debug level, each after its level.
func aboveDebug(lines []map[string]any) []string {
	var out []string

	for _, line := range lines {
		if level := line["level"].(string); level != "debug" && level != "trace" {
			out = append(out, level+": "+line["message"].(string))
		}
	}

	return out
}

// eachLoss runs test once for every way in which a headset that is there can be lost.
func eachLoss(t *testing.T, test func(t *testing.T, h *fakeHeadset, lose func())) {
	t.Helper()

	t.Run("button", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newFakeHeadset(t)
			test(t, h, func() { h.lastButton().unplug() })
		})
	})

	t.Run("card", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newFakeHeadset(t)
			test(t, h, func() {
				h.lastMic().die()
				time.Sleep(2 * time.Second)
			})
		})
	})
}

// ─── Opening ─────────────────────────────────────────────────────────────────

func TestHeadset_ButtonThenCard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.next(fakeButton{opensIn: time.Second})
		h.run()

		time.Sleep(time.Second - 1)
		assert.Equal(t, []string{"source built"}, h.takeNames(), "it did not wait for Opened")

		time.Sleep(1)
		assert.Equal(t, []headsetStep{
			{name: "button open"},
			{name: "card detected"},
			{name: "sound opens"},
			{name: "mixer set", broadcast: true},
		}, h.takeSteps())
		h.requirePresent()

		h.press(control.PTTDown)
		assert.Equal(t, talkerHeadset, h.rt.transmitting())
		assert.True(t, h.lastMic().transmits())
		assert.Equal(t, []int16{-1}, h.tones())
	})
}

func TestHeadset_SourceWithoutOpened(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.next(fakeButton{plain: true})
		h.run()
		h.requirePresent()

		h.press(control.PTTToggle)
		assert.Equal(t, talkerHeadset, h.rt.transmitting())
	})
}

func TestHeadset_AbsentAtStart(t *testing.T) {
	tests := map[string]fakeButton{
		"open fails":             {absent: true},
		"source cannot be built": {buildErr: errors.New("no such device")},
	}
	for name, button := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs headsetLog

				h := newFakeHeadset(t)
				h.cfg.Log = zerolog.New(&logs)
				h.next(button)
				h.run()

				first := aboveDebug(logs.take(t))
				assert.Contains(t, first, "warn: "+headsetMissingMsg)
				assert.Contains(t, h.takeNames(), "source built")
				h.assertGone()

				time.Sleep(defaultAudioRecoveryInterval - 1)
				assert.Empty(t, h.takeNames(), "tried again too early")

				time.Sleep(1)
				assert.Contains(t, h.takeNames(), "source built")

				again := logs.take(t)
				assert.Empty(t, aboveDebug(again), "only the first failure is loud")
				assert.NotEmpty(t, again)

				h.next(fakeButton{})
				time.Sleep(defaultAudioRecoveryInterval)
				h.requirePresent()

				h.press(control.PTTDown)
				assert.Equal(t, talkerHeadset, h.rt.transmitting())
			})
		})
	}
}

// The sound card belongs to the button, so without one it stays closed.
func TestHeadset_NoButtonNoSound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.next(fakeButton{absent: true})
		h.run()

		time.Sleep(time.Minute)

		names := h.takeNames()
		require.Len(t, names, 7, "at 0, 10, ... 60 s")

		for _, name := range names {
			assert.Equal(t, "source built", name)
		}
	})
}

func TestHeadset_ButtonThatNeverOpens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.next(fakeButton{neverOpen: true})
		h.run()

		time.Sleep(5*time.Second - 1)
		assert.Equal(t, []string{"source built"}, h.takeNames())

		time.Sleep(1)
		assert.Equal(t, []string{"button closed"}, h.takeNames())

		h.next(fakeButton{})
		time.Sleep(defaultAudioRecoveryInterval - 1)
		assert.Empty(t, h.takeNames())

		time.Sleep(1)
		h.requirePresent()
	})
}

func TestHeadset_CardMissing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs headsetLog

		h := newFakeHeadset(t)
		h.cfg.Log = zerolog.New(&logs)
		h.next(fakeButton{stopsIn: 3 * time.Second})
		h.nextSound(func() error { return errors.New("no card") })
		h.run()

		// The first attempt tries the card three times: at 0, 750 and 1500 ms.
		assert.Equal(t, []string{"source built", "button open", "card detected", "sound opens"}, h.takeNames())
		time.Sleep(2*defaultAudioInitRetryDelay - 1)
		assert.Equal(t, []string{"sound opens"}, h.takeNames())
		assert.Empty(t, aboveDebug(logs.take(t)), "not given up yet")
		time.Sleep(1)
		assert.Equal(t, []string{"sound opens"}, h.takeNames())

		// The source takes 3 s to stop, and the pause starts after that. The log does not
		// wait for it, or a source that never stops would leave no trace.
		assert.Equal(t, []string{"warn: " + headsetMissingMsg}, aboveDebug(logs.take(t)))
		time.Sleep(3*time.Second - 1)
		assert.Empty(t, h.takeNames())
		time.Sleep(1)
		assert.Equal(t, []string{"button closed"}, h.takeNames())
		assert.Empty(t, aboveDebug(logs.take(t)))
		h.assertGone()

		// Later attempts try it once.
		time.Sleep(defaultAudioRecoveryInterval - 1)
		assert.Empty(t, h.takeNames())
		time.Sleep(1)
		assert.Equal(t, []string{"source built", "button open", "card detected", "sound opens"}, h.takeNames())
		time.Sleep(3 * time.Second)
		assert.Equal(t, []string{"button closed"}, h.takeNames())
		assert.Empty(t, aboveDebug(logs.take(t)))

		h.next(fakeButton{})
		h.nextSound(nil)
		time.Sleep(defaultAudioRecoveryInterval)
		h.requirePresent()
	})
}

// The button of an OpenVLM can be there before its sound card is listed.
func TestHeadset_CardListedLate(t *testing.T) {
	// newHeadset returns a headset with this ControlSource, whose card is listed in root.
	newHeadset := func(t *testing.T, source, root string) *fakeHeadset {
		t.Helper()

		h := newFakeHeadset(t)
		h.cfg.ControlSource = source
		h.cfg.detectALSACardFn = func() {
			h.step("card detected")
			control.DetectAndSetALSACardFromRoot(root, zerolog.Nop())
		}

		return h
	}

	// search returns the detections and the tries of the sound since the last call, and the
	// card that was tried last.
	search := func(h *fakeHeadset) (names []string, card string) {
		for _, s := range h.takeSteps() {
			switch s.name {
			case "card detected":
				names = append(names, s.name)
			case "sound opens":
				names = append(names, s.name)
				card = s.card
			}
		}

		return names, card
	}

	const wait = defaultAudioInitRetryDelay

	t.Run("listed after the first look", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			root := t.TempDir()
			h := newHeadset(t, defaultCtrlSrc, root)
			h.run()

			plugInCard(t, root, "1")
			time.Sleep(wait - 1)

			names, _ := search(h)
			assert.Equal(t, []string{"card detected"}, names)
			assert.False(t, h.rt.radio.headsetOn.Load())

			time.Sleep(1)

			names, card := search(h)
			assert.Equal(t, []string{"card detected", "sound opens"}, names)
			assert.Equal(t, "1", card)
			h.requirePresent()
		})
	})

	t.Run("never listed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newHeadset(t, defaultCtrlSrc, t.TempDir())
			h.nextSound(func() error { return errors.New("no card") })
			h.run()

			// The first attempt looks twice and then tries the default card three times.
			for i, want := range [][]string{
				{"card detected"}, {"card detected", "sound opens"}, {"sound opens"}, {"sound opens"},
			} {
				names, card := search(h)
				assert.Equal(t, want, names, "after %d waits", i)
				assert.Empty(t, card)
				time.Sleep(wait)
			}

			// Later attempts look twice as well, and try it once.
			time.Sleep(defaultAudioRecoveryInterval)

			names, _ := search(h)
			assert.Equal(t, []string{"card detected", "card detected", "sound opens"}, names)

			h.nextSound(nil)
			time.Sleep(defaultAudioRecoveryInterval + wait)
			h.requirePresent()
		})
	})

	for name, tc := range map[string]struct {
		source string
		listed bool
		value  string // ALSA_CARD before the start
		want   string // the card that is opened
	}{
		"listed at the first look": {source: defaultCtrlSrc, listed: true, want: "1"},
		"operator's value":         {source: defaultCtrlSrc, value: "7", want: "7"},
		"nanoptt":                  {source: defaultControlSourceNanoPTT},
	} {
		t.Run("one look: "+name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				if tc.listed {
					plugInCard(t, root, "1")
				}

				h := newHeadset(t, tc.source, root)
				t.Setenv("ALSA_CARD", tc.value) // empty counts as unset
				h.run()

				names, card := search(h)
				assert.Equal(t, []string{"card detected", "sound opens"}, names)
				assert.Equal(t, tc.want, card)
				h.requirePresent()
			})
		})
	}

	t.Run("stopped between the looks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newHeadset(t, defaultCtrlSrc, t.TempDir())
			stop := h.run()

			time.Sleep(wait - 1)
			h.takeSteps()
			stop() // which must take no time
			assert.Equal(t, []string{"button closed"}, h.takeNames())
			h.assertGone()
		})
	})
}

func TestHeadset_CardOpensOnTheLastTry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs headsetLog

		tries := 0

		h := newFakeHeadset(t)
		h.cfg.Log = zerolog.New(&logs).Level(zerolog.WarnLevel)
		h.nextSound(func() error {
			if tries++; tries < audioInitAttempts {
				return errors.New("no card yet")
			}

			return nil
		})
		h.run()

		time.Sleep(2 * defaultAudioInitRetryDelay)
		h.requirePresent()
		assert.Empty(t, logs.take(t))
	})
}

// A card can open and still deliver nothing. Then the headset is not there.
func TestHeadset_SilentCard(t *testing.T) {
	t.Run("silent for good", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var logs headsetLog

			h := newFakeHeadset(t)
			h.cfg.Log = zerolog.New(&logs)

			// The real mixer, which has a logger of its own, on a card that it does not find.
			mixer := &alsa.Volume{
				Log:        zerolog.New(&logs).With().Bool("own", true).Logger(),
				DetectCard: func(log zerolog.Logger) { log.Warn().Msg("fake mixer: no card") },
			}
			setLevels := NewCommsManager(config.NewWithoutWatch(viper.New()), zerolog.Nop(), mixer).mixerStartup()
			h.cfg.AudioMixerStartup = func(log *zerolog.Logger) {
				setLevels(log)
				h.step("mixer set")
			}

			h.nextSilent(true)
			h.run()
			h.press(control.PTTDown)

			time.Sleep(2*time.Second - 1)
			assert.Equal(t, []string{"source built", "button open", "card detected", "sound opens", "mixer set"}, h.takeNames())

			mixerSays := aboveDebug(logs.take(t))
			assert.Contains(t, mixerSays, "warn: fake mixer: no card")
			assert.Contains(t, mixerSays, "warn: alsa-vol: startup mixer apply failed")
			assert.False(t, h.rt.radio.headsetOn.Load())

			time.Sleep(1)
			assert.Equal(t, []string{"button closed", "sound closed"}, h.takeNames())
			assert.Equal(t, []string{"warn: " + headsetMissingMsg}, aboveDebug(logs.take(t)))
			h.assertGone()

			time.Sleep(time.Hour)

			lines := logs.take(t)
			assert.Empty(t, aboveDebug(lines), "one failure is enough")
			assert.Contains(t, lines, map[string]any{"level": "debug", "message": "fake mixer: no card"})

			for _, s := range h.takeSteps() {
				assert.False(t, s.headsetOn, s.name)
			}

			h.nextSilent(false)
			time.Sleep(12 * time.Second)
			h.requirePresent()
			assert.Equal(t, []string{"info: " + headsetReadyMsg}, aboveDebug(logs.take(t)))
		})
	})

	for name, tc := range map[string]struct {
		after   time.Duration
		present bool
	}{
		"first frame just in time": {2*time.Second - 1, true},
		"first frame too late":     {2*time.Second + 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newFakeHeadset(t)
				h.nextSilent(true)
				h.run()
				h.press(control.PTTToggle)

				mic := h.lastMic()

				time.Sleep(tc.after)
				mic.deliver()
				time.Sleep(1)
				synctest.Wait()
				assert.Equal(t, tc.present, h.rt.radio.headsetOn.Load())
				assert.Equal(t, talkerNobody, h.rt.transmitting(), "pressed before it was ready")
			})
		})
	}
}

// The sound card is listed only when the mixer looks for it. By then the sound is open on
// another card.
func TestHeadset_CardListedAtTheMixer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		detect := func() { control.DetectAndSetALSACardFromRoot(root, zerolog.Nop()) }

		h := newFakeHeadset(t)
		h.cfg.ControlSource = defaultCtrlSrc
		h.cfg.detectALSACardFn = detect
		h.cfg.AudioMixerStartup = func(*zerolog.Logger) {
			plugInCard(t, root, "1")
			detect()
			h.step("mixer set")
		}
		h.run()
		time.Sleep(defaultAudioInitRetryDelay)

		assert.Equal(t, []headsetStep{
			{name: "source built"},
			{name: "button open"},
			{name: "sound opens"},
			{name: "mixer set", card: "1", broadcast: true},
			{name: "button closed", card: "1", broadcast: true},
			{name: "sound closed", card: "1", broadcast: true},
		}, h.takeSteps())
		h.assertGone()

		time.Sleep(defaultAudioRecoveryInterval)
		h.requirePresent()
		assert.Contains(t, h.takeSteps(), headsetStep{name: "sound opens", card: "1"})
	})
}

// A press from before the headset is ready is lost, whether it is still held or not.
func TestHeadset_PressWhileOpening(t *testing.T) {
	tests := map[string][]control.PTTEvent{
		"held":    {control.PTTDown},
		"toggled": {control.PTTToggle},
		// More than the source's channel holds.
		"often": {
			control.PTTToggle, control.PTTToggle, control.PTTToggle, control.PTTToggle, control.PTTToggle,
			control.PTTToggle, control.PTTToggle, control.PTTToggle, control.PTTToggle,
		},
	}
	for name, presses := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newFakeHeadset(t)
				h.nextSound(func() error {
					time.Sleep(time.Second)

					return nil
				})
				h.run()
				h.press(presses...)

				time.Sleep(time.Second)
				h.requirePresent()
				assert.Equal(t, talkerNobody, h.rt.transmitting())
				assert.Empty(t, h.tones())

				h.press(control.PTTUp) // of the held one
				assert.Empty(t, h.tones())

				h.press(control.PTTToggle)
				assert.Equal(t, talkerHeadset, h.rt.transmitting())
			})
		})
	}
}

// fakeOpenVLM is the button of an OpenVLM as its driver sees it. It stays the same device
// however often it is opened.
type fakeOpenVLM struct {
	mu      sync.Mutex // protects report
	report  []byte     // the current state
	reports chan []byte
}

func newFakeOpenVLM() *fakeOpenVLM {
	return &fakeOpenVLM{report: make([]byte, control.OpenVLMReportSize), reports: make(chan []byte)}
}

// newSource stands in for buildEventSource.
func (d *fakeOpenVLM) newSource(log zerolog.Logger) (control.EventSource, error) {
	return control.NewOpenVLMSourceWithOpener(func(uint16, uint16, string) (control.HIDDevice, error) {
		return &fakeOpenVLMHandle{dev: d, closed: make(chan struct{})}, nil
	}, log), nil
}

// change sets the state of the buttons. The device reports it when somebody reads.
func (d *fakeOpenVLM) change(volumeUp, ptt bool) {
	report := make([]byte, control.OpenVLMReportSize)

	if volumeUp {
		report[1] = control.OpenVLMVolUpMask
	}

	if ptt {
		report[2] = control.OpenVLMGPIO3Mask
	}

	d.mu.Lock()
	d.report = report
	d.mu.Unlock()

	synctest.Wait()

	select {
	case d.reports <- report:
	default:
	}

	synctest.Wait()
}

type fakeOpenVLMHandle struct {
	dev    *fakeOpenVLM
	closed chan struct{}
}

func (h *fakeOpenVLMHandle) InputReport(b []byte) (int, error) {
	h.dev.mu.Lock()
	defer h.dev.mu.Unlock()

	return copy(b, h.dev.report), nil
}

func (h *fakeOpenVLMHandle) Read(b []byte) (int, error) {
	select {
	case report := <-h.dev.reports:
		return copy(b, report), nil
	case <-h.closed:
		return 0, errors.New("closed")
	}
}

func (h *fakeOpenVLMHandle) Close() error {
	close(h.closed)

	return nil
}

// A button that is held while the headset opens sends nothing, but every later report says
// that it is down.
func TestHeadset_ButtonHeldAcrossTheOpen(t *testing.T) {
	tests := map[string]func(h *fakeHeadset, dev *fakeOpenVLM){
		"at the start": func(h *fakeHeadset, dev *fakeOpenVLM) {
			dev.change(false, true)
			h.run()
		},
		"after a lost card": func(h *fakeHeadset, dev *fakeOpenVLM) {
			h.run()
			h.requirePresent()
			h.lastMic().die()
			time.Sleep(2 * time.Second)
			h.assertGone()
			dev.change(false, true)
			time.Sleep(defaultAudioRecoveryInterval)
		},
		"since before the card was lost": func(h *fakeHeadset, dev *fakeOpenVLM) {
			h.run()
			dev.change(false, true)
			require.Equal(h.t, talkerHeadset, h.rt.transmitting())
			h.lastMic().die()
			time.Sleep(2*time.Second + defaultAudioRecoveryInterval)
		},
	}
	for name, openHeld := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dev := newFakeOpenVLM()
				volume := &recordingAuxHandler{}

				h := newFakeHeadset(t)
				h.cfg.eventSourceFn = dev.newSource
				h.cfg.AuxHandler = volume

				openHeld(h, dev)
				h.requirePresent()
				h.tones()
				time.Sleep(time.Minute)

				dev.change(true, true)
				assert.Equal(t, []control.AuxEvent{control.VolumeUpPressed}, volume.snapshot())
				assert.Equal(t, talkerNobody, h.rt.transmitting(), "after a volume press")

				dev.change(false, true)
				dev.change(false, false)
				assert.Equal(t, talkerNobody, h.rt.transmitting(), "after the release")
				assert.Empty(t, h.tones())

				dev.change(false, true)
				assert.Equal(t, talkerHeadset, h.rt.transmitting(), "after a new press")
				assert.Equal(t, []int16{-1}, h.tones())
			})
		})
	}
}

func TestHeadset_ButtonLostWhileOpening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs headsetLog

		h := newFakeHeadset(t)
		h.cfg.Log = zerolog.New(&logs).Hook(zerolog.HookFunc(func(_ *zerolog.Event, _ zerolog.Level, msg string) {
			h.step(msg)
		}))
		h.nextSound(func() error {
			time.Sleep(time.Second)

			return nil
		})
		h.run()
		h.lastButton().unplug()
		h.takeSteps()

		time.Sleep(time.Second)

		// It was never there. Otherwise a button that keeps failing would be reported as
		// ready and lost every 10 s.
		assert.Equal(t, []string{"warn: " + headsetMissingMsg}, aboveDebug(logs.take(t)))

		steps := h.takeSteps()
		assert.Contains(t, steps, headsetStep{name: headsetMissingMsg, broadcast: true})

		for _, s := range steps {
			assert.False(t, s.headsetOn, s.name)
		}

		h.assertGone()

		time.Sleep(defaultAudioRecoveryInterval + time.Second)
		h.requirePresent()
	})
}

// Once the discarding has ended, nothing takes a press from the headset any more.
func TestHeadset_DiscardingEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for range 100 { // the select of the goroutine that discards is random
			events := make(chan control.PTTEvent, 1)
			h := &headset{events: events}

			require.True(t, h.discardPresses()())

			events <- control.PTTDown

			synctest.Wait()
			require.Len(t, events, 1, "the first press was discarded")
		}
	})
}

// ─── Losing it ───────────────────────────────────────────────────────────────

func TestHeadset_ButtonLostMidTalk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.run()
		h.press(control.PTTDown)
		assert.Equal(t, []int16{-1}, h.tones())
		assert.False(t, h.rt.claimTx(talkerDevice))
		h.takeSteps()

		h.lastButton().unplug()

		assert.Equal(t, []headsetStep{
			{name: "button closed", holder: talkerHeadset, headsetOn: true, broadcast: true},
			{name: "microphone off", headsetOn: true, broadcast: true},
			{name: "sound closed", broadcast: true},
		}, h.takeSteps())
		h.assertGone()
		assert.Empty(t, h.tones())
		assert.False(t, h.rt.Broadcasting.Load())
		assert.True(t, h.rt.claimTx(talkerDevice))
	})
}

func TestHeadset_CardLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.run()
		h.press(control.PTTDown)
		assert.Equal(t, []int16{-1}, h.tones())
		h.takeSteps()

		time.Sleep(time.Minute - time.Second) // frames keep coming
		h.lastMic().die()
		time.Sleep(1900 * time.Millisecond)
		assert.Empty(t, h.takeSteps(), "1.9 s without a frame")
		h.requirePresent()

		time.Sleep(100 * time.Millisecond)
		assert.Equal(t, []headsetStep{
			{name: "microphone off", headsetOn: true, broadcast: true},
			{name: "button closed", broadcast: true},
			{name: "sound closed", broadcast: true},
		}, h.takeSteps())
		h.assertGone()
		assert.Empty(t, h.tones())
		assert.False(t, h.rt.Broadcasting.Load())
		assert.True(t, h.rt.claimTx(talkerDevice))
	})
}

// The last frame came right after a check. That is the longest time until the loss shows
// while the process does not stand still.
func TestHeadset_CardLostAfterACheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.run()

		time.Sleep(headsetCheckInterval + 1)
		h.lastMic().die()

		time.Sleep(2*time.Second + headsetCheckInterval - 2)
		h.requirePresent()
		time.Sleep(1)
		h.assertGone()
	})
}

// Pauses between the frames do not add up.
func TestHeadset_CardStutters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.run()

		for range 5 {
			h.lastMic().die()
			time.Sleep(2*time.Second - 1)
			h.requirePresent()
			h.lastMic().deliver()
			time.Sleep(headsetCheckInterval)
		}

		h.requirePresent()
	})
}

// While the whole process stands still, no frame can come either. A check that comes late
// says nothing about a card without a new frame, and the 2 s go on at the next one.
func TestHeadset_Standstill(t *testing.T) {
	// start returns a headset with a talk going on and a loop that stands still for d from
	// its next check on, which comes in 250 ms.
	start := func(t *testing.T) (h *fakeHeadset, standStill func(d time.Duration)) {
		t.Helper()

		var next atomic.Int64

		h = newFakeHeadset(t)
		h.rt.deviceConnected = func() bool { // runs in the loop, after each check
			time.Sleep(time.Duration(next.Swap(0)))

			return true
		}
		h.run()
		h.press(control.PTTDown)

		return h, func(d time.Duration) { next.Store(int64(d)) }
	}

	t.Run("card still there", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, standStill := start(t)
			standStill(3100 * time.Millisecond)
			time.Sleep(headsetCheckInterval)
			h.lastMic().die()

			// The process goes on, and the card needs almost 2 s to deliver.
			time.Sleep(3100*time.Millisecond + 2*time.Second - 1)
			h.requirePresent()
			h.lastMic().deliver()
			time.Sleep(30 * time.Second)
			h.requirePresent()
			assert.Equal(t, talkerHeadset, h.rt.transmitting())
		})
	})

	t.Run("before the first frame", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newFakeHeadset(t)
			h.nextSilent(true)
			h.run()

			mic := h.lastMic()

			mic.micMu.Lock()
			mic.stall = 3 * time.Second
			mic.micMu.Unlock()

			// It stands still from its next look at 20 ms on. Then the card needs 0.5 s.
			time.Sleep(3500 * time.Millisecond)
			assert.False(t, h.rt.radio.headsetOn.Load())
			mic.deliver()
			time.Sleep(frameDuration)
			h.requirePresent()
			assert.NotContains(t, h.takeNames(), "sound closed")
		})
	})

	t.Run("card gone", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, standStill := start(t)
			standStill(3100 * time.Millisecond)
			time.Sleep(headsetCheckInterval)
			h.lastMic().die()

			time.Sleep(3100*time.Millisecond + 2*time.Second - 1)
			h.requirePresent()
			time.Sleep(1)
			h.assertGone()
		})
	})

	// The second one is too short to make a check late, and the card had no time between
	// the two to deliver.
	t.Run("twice in a row", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, standStill := start(t)
			standStill(3 * time.Second)
			time.Sleep(headsetCheckInterval)
			h.lastMic().die()
			synctest.Wait()
			standStill(2*headsetCheckInterval - 1)

			time.Sleep(3*time.Second + 2*headsetCheckInterval)
			h.requirePresent()
			h.lastMic().deliver()
			time.Sleep(30 * time.Second)
			h.requirePresent()
		})
	})

	// Every check is almost late, which makes the loss show as late as it can.
	t.Run("again and again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			const still = 2*headsetCheckInterval - 1

			h := newFakeHeadset(t)
			h.rt.deviceConnected = func() bool {
				time.Sleep(still)

				return true
			}
			h.run()
			h.press(control.PTTDown) // and it stands still for the first time

			time.Sleep(3 * still)
			h.lastMic().die()

			time.Sleep(8*still - 1)
			h.requirePresent()
			time.Sleep(1)
			h.assertGone()
		})
	})

	// The check after it is not late, and the next one must not make up for the delay: eight
	// checks have to take 2 s.
	t.Run("just before the loss", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h, standStill := start(t)
			standStill(2*headsetCheckInterval - 10*time.Millisecond)
			time.Sleep(3*headsetCheckInterval - 10*time.Millisecond)
			h.lastMic().die()

			time.Sleep(2*time.Second - 1)
			h.requirePresent()
			time.Sleep(1)
			h.assertGone()
		})
	})

	for name, tc := range map[string]struct{ still, noticed time.Duration }{
		// The card is silent for 2 s at the check after the standstill.
		"short": {2*headsetCheckInterval - 1, 2*time.Second + headsetCheckInterval - 1},
		"long":  {2 * headsetCheckInterval, 2*time.Second + 2*headsetCheckInterval},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, standStill := start(t)

				time.Sleep(headsetCheckInterval)
				h.lastMic().die()

				time.Sleep(2*time.Second - 2*headsetCheckInterval)
				synctest.Wait()
				standStill(tc.still) // from 1.75 s after the last frame

				time.Sleep(tc.noticed - 1 - (2*time.Second - 2*headsetCheckInterval))
				h.requirePresent()
				time.Sleep(1)
				h.assertGone()
			})
		})
	}
}

// A capture stream that cannot say when its last frame came is never taken for lost.
func TestHeadset_StreamWithoutLastFrameAt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.cfg.startHardwareAudioFn = func(rt *CommsRuntime) (func(), error) {
			rt.SetBroadcast(&mockStream{})

			return func() {}, nil
		}
		h.run()

		time.Sleep(time.Hour)
		h.requirePresent()
	})
}

func TestHeadset_LostDuringDeviceTalk(t *testing.T) {
	eachLoss(t, func(t *testing.T, h *fakeHeadset, lose func()) {
		h.run()
		require.True(t, h.rt.claimTx(talkerDevice))
		h.takeSteps()

		lose()

		assert.NotContains(t, h.takeNames(), "microphone off")
		h.assertGone()
		assert.Equal(t, talkerDevice, h.rt.transmitting())
		assert.True(t, h.rt.Broadcasting.Load())

		time.Sleep(defaultAudioRecoveryInterval)
		h.requirePresent()
		assert.Equal(t, talkerDevice, h.rt.transmitting())
		assert.True(t, h.rt.Broadcasting.Load())
	})
}

func TestHeadset_BackAfterLoss(t *testing.T) {
	eachLoss(t, func(t *testing.T, h *fakeHeadset, lose func()) {
		h.run()
		h.press(control.PTTToggle)
		h.tones()

		for range 3 {
			lose()
			h.assertGone()

			time.Sleep(defaultAudioRecoveryInterval - 1)
			h.assertGone()

			time.Sleep(1)
			h.requirePresent()
			assert.Equal(t, talkerNobody, h.rt.transmitting())
			assert.Empty(t, h.tones())

			// The first toggle after the return starts a talk, whatever came before.
			h.press(control.PTTToggle)
			assert.Equal(t, talkerHeadset, h.rt.transmitting())
			assert.True(t, h.lastMic().transmits())
			assert.Equal(t, []int16{-1}, h.tones())
		}
	})
}

// plugInCard makes the OpenVLM card n, and the only card that root lists.
func plugInCard(t *testing.T, root, n string) {
	t.Helper()

	old, err := filepath.Glob(filepath.Join(root, "card*"))
	require.NoError(t, err)

	for _, dir := range old {
		require.NoError(t, os.RemoveAll(dir))
	}

	dir := filepath.Join(root, "card"+n)
	require.NoError(t, os.Mkdir(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "usbid"), []byte("0d8c:0012\n"), 0o644))
}

func TestHeadset_BackUnderAnotherCard(t *testing.T) {
	// cards returns the value of ALSA_CARD at each step of this name.
	cards := func(steps []headsetStep, name string) []string {
		var found []string

		for _, s := range steps {
			if s.name == name {
				found = append(found, s.card)
			}
		}

		return found
	}

	eachLoss(t, func(t *testing.T, h *fakeHeadset, lose func()) {
		root := t.TempDir()
		plugInCard(t, root, "1")

		h.cfg.detectALSACardFn = func() { control.DetectAndSetALSACardFromRoot(root, zerolog.Nop()) }
		h.run()
		assert.Equal(t, []string{"1"}, cards(h.takeSteps(), "sound opens"))

		lose()

		h.assertGone()

		_, set := os.LookupEnv("ALSA_CARD")
		assert.False(t, set)
		assert.Equal(t, []string{"1"}, cards(h.takeSteps(), "sound closed"), "forgotten only after the sound is closed")

		plugInCard(t, root, "2")
		time.Sleep(defaultAudioRecoveryInterval)
		h.requirePresent()
		assert.Equal(t, []string{"2"}, cards(h.takeSteps(), "sound opens"))
	})

	// The card came up as 1, but it can no longer be opened: its number has changed.
	t.Run("sound never opened", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			root := t.TempDir()
			plugInCard(t, root, "1")

			h := newFakeHeadset(t)
			h.cfg.detectALSACardFn = func() { control.DetectAndSetALSACardFromRoot(root, zerolog.Nop()) }
			h.nextSound(func() error {
				if os.Getenv("ALSA_CARD") != "2" {
					return errors.New("no such card")
				}

				return nil
			})
			h.run()

			time.Sleep(2 * defaultAudioInitRetryDelay)
			h.assertGone()

			plugInCard(t, root, "2")
			time.Sleep(defaultAudioRecoveryInterval)
			h.requirePresent()
		})
	})

	t.Run("operator's value", func(t *testing.T) {
		eachLoss(t, func(t *testing.T, h *fakeHeadset, lose func()) {
			root := t.TempDir()
			plugInCard(t, root, "1")
			t.Setenv("ALSA_CARD", "7")

			h.cfg.detectALSACardFn = func() { control.DetectAndSetALSACardFromRoot(root, zerolog.Nop()) }
			h.run()
			lose()
			h.assertGone()
			assert.Equal(t, "7", os.Getenv("ALSA_CARD"))

			time.Sleep(defaultAudioRecoveryInterval)
			h.requirePresent()
			assert.Equal(t, []string{"7", "7"}, cards(h.takeSteps(), "sound opens"))
		})
	})
}

// ─── Volume buttons ──────────────────────────────────────────────────────────

func TestHeadset_VolumeButtons(t *testing.T) {
	eachLoss(t, func(t *testing.T, h *fakeHeadset, lose func()) {
		volume := &recordingAuxHandler{}
		h.cfg.AuxHandler = volume
		h.run()

		h.lastButton().volume <- control.VolumeUpPressed

		synctest.Wait()
		assert.Equal(t, []control.AuxEvent{control.VolumeUpPressed}, volume.snapshot())

		lose()
		time.Sleep(defaultAudioRecoveryInterval)
		h.requirePresent()

		h.lastButton().volume <- control.VolumeDownPressed

		synctest.Wait()
		assert.Equal(t, []control.AuxEvent{control.VolumeUpPressed, control.VolumeDownPressed}, volume.snapshot())
	})
}

// slowAuxHandler takes one second to handle an event.
type slowAuxHandler struct{ step func(string) }

func (s slowAuxHandler) Handle(context.Context, control.AuxEvent) {
	time.Sleep(time.Second)
	s.step("volume set")
}

// A volume change that is on its way when the headset goes is finished before the sound
// closes.
func TestHeadset_VolumeChangeEndsFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.cfg.AuxHandler = slowAuxHandler{h.step}
		h.run()

		h.lastButton().volume <- control.VolumeUpPressed

		h.takeSteps()

		h.lastButton().unplug()
		time.Sleep(time.Second)
		assert.Equal(t, []string{"button closed", "volume set", "sound closed"}, h.takeNames())
	})
}

// ─── Talk limit ──────────────────────────────────────────────────────────────

func TestHeadset_TalkLimit(t *testing.T) {
	// talking fails unless the headset transmits.
	talking := func(t *testing.T, h *fakeHeadset) {
		t.Helper()
		synctest.Wait()
		require.Equal(t, talkerHeadset, h.rt.transmitting())
		require.True(t, h.lastMic().transmits())
	}

	// ended fails unless the talk has ended with a stop tone.
	ended := func(t *testing.T, h *fakeHeadset) {
		t.Helper()
		synctest.Wait()
		assert.Equal(t, talkerNobody, h.rt.transmitting())
		assert.False(t, h.rt.Broadcasting.Load())
		assert.False(t, h.lastMic().transmits())
		assert.Equal(t, []int16{-2}, h.tones())
	}

	tests := map[string]func(t *testing.T, h *fakeHeadset){
		"toggle left on": func(t *testing.T, h *fakeHeadset) {
			for range 2 { // the next press starts a new talk, with its own 60 s
				h.press(control.PTTToggle)
				assert.Equal(t, []int16{-1}, h.tones())

				time.Sleep(time.Minute - 1)
				talking(t, h)
				time.Sleep(1)
				ended(t, h)
			}

			h.requirePresent()
		},
		"button held": func(t *testing.T, h *fakeHeadset) {
			h.press(control.PTTDown)
			h.tones()
			time.Sleep(time.Minute)
			ended(t, h)

			h.press(control.PTTUp)
			assert.Empty(t, h.tones(), "the release after the limit does nothing")

			h.press(control.PTTDown)
			talking(t, h)
		},
		"no device": func(t *testing.T, h *fakeHeadset) {
			h.device.Store(false)
			h.press(control.PTTToggle)
			time.Sleep(time.Hour)
			talking(t, h)
		},
		"device connects at 50 s": func(t *testing.T, h *fakeHeadset) {
			h.device.Store(false)
			h.press(control.PTTToggle)
			h.tones()
			time.Sleep(50*time.Second - 1)
			h.device.Store(true)
			time.Sleep(time.Minute)
			talking(t, h)
			time.Sleep(1)
			ended(t, h)
		},
		"device comes back": func(t *testing.T, h *fakeHeadset) {
			h.press(control.PTTToggle)
			h.tones()
			time.Sleep(50 * time.Second)
			h.device.Store(false)
			time.Sleep(time.Second)
			h.device.Store(true)
			time.Sleep(time.Minute - 1)
			talking(t, h)
			time.Sleep(headsetCheckInterval + 1)
			ended(t, h)
		},
		// Both presses come between two checks.
		"new talk at once": func(t *testing.T, h *fakeHeadset) {
			h.press(control.PTTToggle)
			time.Sleep(50*time.Second + time.Millisecond)
			h.press(control.PTTToggle, control.PTTToggle)
			h.tones()
			time.Sleep(time.Minute - 1)
			talking(t, h)
			time.Sleep(headsetCheckInterval)
			ended(t, h)
		},
		"talk of the device": func(t *testing.T, h *fakeHeadset) {
			require.True(t, h.rt.claimTx(talkerDevice))
			time.Sleep(time.Hour)
			assert.Equal(t, talkerDevice, h.rt.transmitting())
			assert.True(t, h.rt.Broadcasting.Load())
			assert.Empty(t, h.tones())
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newFakeHeadset(t)
				h.device.Store(true)
				h.run()
				h.requirePresent()
				test(t, h)
			})
		})
	}

	unlimited := map[string]func(h *fakeHeadset){
		"limit not set":        func(h *fakeHeadset) { h.cfg.RoapiMaxTalk = 0 },
		"nobody knows devices": func(h *fakeHeadset) { h.rt.deviceConnected = nil },
	}
	for name, prepare := range unlimited {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := newFakeHeadset(t)
				h.device.Store(true)
				prepare(h)
				h.run()
				h.press(control.PTTToggle)
				time.Sleep(time.Hour)
				talking(t, h)
			})
		})
	}
}

func TestHeadset_TalkLimitIsLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs headsetLog

		h := newFakeHeadset(t)
		h.device.Store(true)
		h.cfg.Log = zerolog.New(&logs)
		h.run()
		h.press(control.PTTToggle)
		time.Sleep(time.Minute - 1)
		logs.take(t)
		time.Sleep(1)
		assert.Contains(t, logs.take(t), map[string]any{
			"level": "info", "message": "comms: talk of the headset has reached its limit", "limit": json.Number("60000"),
		})
	})
}

// ─── Stopping ────────────────────────────────────────────────────────────────

// The bubble of synctest fails when a goroutine is left behind, and stop when runHeadset
// does not return at once.
func TestHeadset_StopsCleanly(t *testing.T) {
	noCard := func() error { return errors.New("no card") }

	tests := map[string]struct {
		prepare func(h *fakeHeadset)
		meet    func(h *fakeHeadset) // after the start, before the stop
		want    []string             // the steps after the stop
	}{
		"while the button opens": {
			prepare: func(h *fakeHeadset) { h.next(fakeButton{neverOpen: true}) },
			want:    []string{"button closed"},
		},
		"between two tries of the card": {
			prepare: func(h *fakeHeadset) { h.nextSound(noCard) },
			want:    []string{"button closed"},
		},
		"while the card is silent": {
			prepare: func(h *fakeHeadset) { h.nextSilent(true) },
			meet:    func(*fakeHeadset) { time.Sleep(time.Second + time.Millisecond) },
			want:    []string{"button closed", "sound closed"},
		},
		"while it waits for the next attempt": {
			prepare: func(h *fakeHeadset) { h.next(fakeButton{absent: true}) },
			meet:    func(*fakeHeadset) { time.Sleep(3 * time.Second) },
		},
		"while the headset is there": {
			want: []string{"button closed", "sound closed"},
		},
		"during a talk": {
			meet: func(h *fakeHeadset) { h.press(control.PTTDown) },
			want: []string{"microphone off", "button closed", "sound closed"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs headsetLog

				h := newFakeHeadset(t)
				h.cfg.AuxHandler = &recordingAuxHandler{}

				if tc.prepare != nil {
					tc.prepare(h)
				}

				h.cfg.Log = zerolog.New(&logs)
				stop := h.run()

				if tc.meet != nil {
					tc.meet(h)
				}

				h.takeSteps()
				logs.take(t)
				stop()

				// The source sees the cancel at the same time as runHeadset, so the talk
				// can end before or after it. The sound card closes last.
				names := h.takeNames()
				require.ElementsMatch(t, tc.want, names)

				if last := len(tc.want) - 1; last >= 0 {
					assert.Equal(t, tc.want[last], names[last])
				}

				h.assertGone()
				assert.False(t, h.rt.Broadcasting.Load())
				assert.Empty(t, aboveDebug(logs.take(t)), "a stop is not a loss")
			})
		})
	}
}

// A source that stops late holds up the return, but it is not left behind.
func TestHeadset_WaitsForASlowSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.next(fakeButton{stopsIn: time.Minute})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})

		go func() {
			defer close(done)

			h.cfg.runHeadset(ctx, h.rt)
		}()

		h.requirePresent()
		h.takeSteps()

		start := time.Now()

		cancel()
		<-done
		assert.Equal(t, time.Minute, time.Since(start))
		assert.Equal(t, []string{"button closed", "sound closed"}, h.takeNames())
	})
}

// ─── The real sound path and the log ─────────────────────────────────────────

// useRealAudio puts the real startHardwareAudio and a real encoder behind the headset.
// Its microphone captures one frame when it starts, and no more.
func (h *fakeHeadset) useRealAudio() {
	h.cfg.startHardwareAudioFn = nil
	h.cfg.startStreamsFn = func(in *audio.Init, _ []audio.PortSlot) (*audio.BroadcastEncoder, func(), error) {
		h.step("sound opens")
		in.Log.Warn().Int64("frames", 1<<60).Msg("fake card: a warning")

		h.mu.Lock()
		open := h.sound
		h.mu.Unlock()

		if open != nil {
			if err := open(); err != nil {
				return nil, nil, err
			}
		}

		be, err := audio.NewBroadcastEncoder(in.Deps, openFakeMic)
		require.NoError(h.t, err)
		require.NoError(h.t, be.Start())

		return be, func() {
			h.step("sound closed")
			assert.NoError(h.t, be.Close())
		}, nil
	}
}

func TestHeadset_RealAudio(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.useRealAudio()
		h.run()
		h.requirePresent()

		time.Sleep(2*time.Second - 1)
		h.requirePresent()

		time.Sleep(1)
		h.assertGone()
		assert.Equal(t, []string{
			"source built", "button open", "card detected", "sound opens", "mixer set", "button closed", "sound closed",
		}, h.takeNames())
	})
}

func TestHeadset_LogsTheFirstFailureOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs headsetLog

		h := newFakeHeadset(t)
		h.useRealAudio()
		h.cfg.Log = zerolog.New(&logs).With().Str("node", "a").Logger()
		h.next(fakeButton{absent: true})
		h.run()

		const missing = "warn: " + headsetMissingMsg

		assert.Equal(t, []string{"error: fake button: not there", missing}, aboveDebug(logs.take(t)))

		for range 5 { // neither the source nor runHeadset is loud again
			time.Sleep(defaultAudioRecoveryInterval)

			lines := logs.take(t)
			assert.Empty(t, aboveDebug(lines))
			assert.Contains(t, lines, map[string]any{"level": "debug", "node": "a", "message": "fake button: not there"})
			assert.Equal(t, headsetMissingMsg, lines[len(lines)-1]["message"])
		}

		// Now the card is the problem. That is the same absence.
		h.next(fakeButton{})
		h.nextSound(func() error { return errors.New("no card") })
		time.Sleep(defaultAudioRecoveryInterval)

		lines := logs.take(t)
		assert.Empty(t, aboveDebug(lines))
		assert.Contains(t, lines, map[string]any{
			"level": "debug", "node": "a", "message": "fake card: a warning", "frames": json.Number("1152921504606846976"),
		})

		// It is there, and lost 2 s later because no frame comes. From then on it is loud
		// again, once.
		h.nextSound(nil)
		time.Sleep(defaultAudioRecoveryInterval)
		h.requirePresent()
		assert.Equal(t, []string{"info: " + headsetReadyMsg}, aboveDebug(logs.take(t)))

		h.next(fakeButton{absent: true})
		time.Sleep(2 * time.Second)
		h.assertGone()
		assert.Equal(t, []string{missing}, aboveDebug(logs.take(t)))

		time.Sleep(defaultAudioRecoveryInterval)
		assert.Empty(t, aboveDebug(logs.take(t)))
	})
}

func TestHeadset_LogsTheReason(t *testing.T) {
	present := func(lose func(h *fakeHeadset)) func(h *fakeHeadset) {
		return func(h *fakeHeadset) {
			h.run()
			h.requirePresent()
			lose(h)
		}
	}

	tests := map[string]struct {
		fail func(h *fakeHeadset)
		want string
	}{
		"button cannot be built": {
			func(h *fakeHeadset) { h.next(fakeButton{buildErr: errors.New("no such device")}); h.run() },
			"find the button: no such device",
		},
		"button does not open": {
			func(h *fakeHeadset) { h.next(fakeButton{absent: true}); h.run() },
			"the button's device is gone",
		},
		"button opens too late": {
			func(h *fakeHeadset) { h.next(fakeButton{neverOpen: true}); h.run(); time.Sleep(5 * time.Second) },
			"the button's device did not open in time",
		},
		"card does not open": {
			func(h *fakeHeadset) {
				h.nextSound(func() error { return errors.New("no card") })
				h.run()
				time.Sleep(2 * defaultAudioInitRetryDelay)
			},
			"open the sound card: no card",
		},
		"button gone and card does not open": {
			func(h *fakeHeadset) {
				h.nextSound(func() error { return errors.New("no card") })
				h.run()
				h.lastButton().unplug()
				time.Sleep(2 * defaultAudioInitRetryDelay)
			},
			"open the sound card: no card",
		},
		"card is silent": {
			func(h *fakeHeadset) { h.nextSilent(true); h.run(); time.Sleep(2 * time.Second) },
			"the sound card delivers no frames",
		},
		"card listed late": {
			func(h *fakeHeadset) {
				h.cfg.AudioMixerStartup = func(*zerolog.Logger) { h.t.Setenv("ALSA_CARD", "1") }
				h.run()
			},
			"the sound card was listed only after another one had been opened",
		},
		"button lost": {
			present(func(h *fakeHeadset) { h.lastButton().unplug() }),
			"the button's device is gone",
		},
		"card lost": {
			present(func(h *fakeHeadset) { h.lastMic().die(); time.Sleep(2 * time.Second) }),
			"the sound card delivers no more frames",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs headsetLog

				h := newFakeHeadset(t)
				h.cfg.Log = zerolog.New(&logs)
				tc.fail(h)

				lines := logs.take(t)
				require.NotEmpty(t, lines)

				last := lines[len(lines)-1]
				assert.Equal(t, headsetMissingMsg, last["message"])
				assert.Equal(t, tc.want, last["error"])
			})
		})
	}
}

// The same rule without the seams: the source comes from the registry, and the detection
// looks at this machine. The roip source reports an error at once when neither of its two
// ways to detect a talk is set up.
func TestHeadset_LogsTheFirstFailureOnly_NoSeams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs headsetLog

		h := newFakeHeadset(t)
		h.cfg.Log = zerolog.New(&logs)
		h.cfg.ControlSource = controlSourceROIP
		h.cfg.eventSourceFn = nil
		h.cfg.detectALSACardFn = nil

		// The roip source cannot say that it is open. That it has failed shows while the
		// sound card opens, which takes a moment.
		h.nextSound(func() error {
			time.Sleep(time.Second)

			return nil
		})

		// reports returns how many lines the source and the detection wrote.
		reports := func(lines []string) (source, detection int) {
			for _, line := range lines {
				switch {
				case strings.Contains(line, "ROIP: no detection method available"):
					source++
				case strings.Contains(line, "OpenVLM: "):
					detection++
				}
			}

			return source, detection
		}

		h.run()
		time.Sleep(time.Second)

		first := aboveDebug(logs.take(t))
		source, detection := reports(first)
		assert.Equal(t, 1, source)
		assert.NotZero(t, detection)
		assert.NotContains(t, first, "info: "+headsetReadyMsg)

		time.Sleep(defaultAudioRecoveryInterval + time.Second)

		lines := logs.take(t)
		assert.Empty(t, aboveDebug(lines))

		var all []string
		for _, line := range lines {
			all = append(all, line["message"].(string)) //nolint:forcetypeassert // every line has one
		}

		source, detection = reports(all)
		assert.Equal(t, 1, source)
		assert.NotZero(t, detection)
	})
}

// An OpenVLM looks for its card twice, and the second look is no louder than the first.
func TestHeadset_LogsTheFirstSearchOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs headsetLog

		h := newFakeHeadset(t)
		h.cfg.Log = zerolog.New(&logs)
		h.cfg.ControlSource = defaultCtrlSrc
		h.cfg.detectALSACardFn = nil // looks at this machine, which has no such card
		h.nextSound(func() error { return errors.New("no card") })

		// look returns what the detection writes now, and the levels of it.
		look := func() (messages, levels []any) {
			for _, line := range logs.take(t) {
				if msg := line["message"]; strings.HasPrefix(msg.(string), "OpenVLM: ") { //nolint:forcetypeassert // every line has one
					messages = append(messages, msg)
					levels = append(levels, line["level"])
				}
			}

			return messages, levels
		}

		h.run()

		first, levels := look()
		require.Contains(t, levels, "warn")

		time.Sleep(defaultAudioInitRetryDelay)

		second, levels := look()
		assert.Equal(t, first, second)
		assert.Contains(t, levels, "warn", "the headset is not missing yet")

		time.Sleep(2*defaultAudioInitRetryDelay + defaultAudioRecoveryInterval)

		for _, search := range []string{"first", "second"} {
			messages, levels := look()
			assert.Equal(t, first, messages, search)
			assert.Subset(t, []any{"debug"}, levels, search)
			time.Sleep(defaultAudioInitRetryDelay)
		}
	})
}

// While the headset is missing, its source and its sound card report at debug level at
// most. While it is there, they are as loud as ever, also after it was missing.
func TestHeadset_LoudWhilePresent(t *testing.T) {
	level := zerolog.GlobalLevel()

	zerolog.SetGlobalLevel(zerolog.TraceLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(level) })

	synctest.Test(t, func(t *testing.T) {
		var logs headsetLog

		h := newFakeHeadset(t)
		h.cfg.Log = zerolog.New(&logs)
		h.next(fakeButton{absent: true})
		h.run()

		// report returns the levels at which messages of the last source arrive.
		report := func() []any {
			log := h.lastButton().log

			logs.take(t)
			log.Error().Msg("an error")
			log.Debug().Msg("a debug message")
			log.Trace().Msg("a trace message")

			var levels []any
			for _, line := range logs.take(t) {
				levels = append(levels, line["level"])
			}

			return levels
		}

		assert.Equal(t, []any{"error", "debug", "trace"}, report(), "the first attempt")

		time.Sleep(defaultAudioRecoveryInterval)
		assert.Equal(t, []any{"debug", "debug", "trace"}, report(), "the second attempt")

		h.next(fakeButton{})
		time.Sleep(defaultAudioRecoveryInterval)
		h.requirePresent()
		assert.Equal(t, []any{"error", "debug", "trace"}, report(), "present")
	})
}

// A logger that drops debug messages gets none of the repeated failures.
func TestHeadset_QuietLogKeepsTheLevel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs headsetLog

		h := newFakeHeadset(t)
		h.cfg.Log = zerolog.New(&logs).Level(zerolog.InfoLevel)
		h.next(fakeButton{absent: true})
		h.run()
		logs.take(t)

		time.Sleep(time.Minute)
		assert.Empty(t, logs.take(t))
	})
}

// Without the seam, the source comes from the registry.
func TestHeadset_SourceFromTheRegistry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs headsetLog

		h := newFakeHeadset(t)
		h.cfg.Log = zerolog.New(&logs)
		h.cfg.eventSourceFn = nil
		h.cfg.ControlSource = "no-such-source"
		h.run()

		lines := logs.take(t)
		require.Len(t, lines, 1)
		assert.Contains(t, lines[0]["error"], "no-such-source")
		assert.Equal(t, json.Number("10000"), lines[0]["retry_in"], "milliseconds")
	})
}

func TestQuietLog(t *testing.T) {
	var (
		logs  headsetLog
		quiet atomic.Bool
	)

	w := quietLog{log: zerolog.New(&logs), quiet: &quiet}

	quiet.Store(true)

	line := []byte(`{"level":"warn","message":"hello","port":38881}`)
	n, err := w.Write(line)
	require.NoError(t, err)
	assert.Equal(t, len(line), n)
	assert.Equal(t, []map[string]any{
		{"level": "debug", "message": "hello", "port": json.Number("38881")},
	}, logs.takeNow(t))

	_, err = w.Write([]byte("not a log line"))
	require.Error(t, err)
	assert.Empty(t, logs.takeNow(t))
}

func TestNewComms_RoapiMaxTalk(t *testing.T) {
	assert.Equal(t, time.Minute, NewComms(CommsConfig{RoapiMaxTalk: time.Minute}).RoapiMaxTalk)
}
