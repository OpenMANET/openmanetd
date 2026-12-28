package comms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/openmanet/openmanetd/internal/comms/audio"
	"github.com/openmanet/openmanetd/internal/comms/control"
)

// This file keeps the node running as a bridge between the radio device and the mesh
// while the wired headset is missing or unplugged. It is used only while ROAPI is active.
// Without ROAPI, runEventLoop returns when the button is lost, and comms ends.

const (
	// headsetOpenTimeout ends an attempt whose button neither opens nor fails.
	headsetOpenTimeout = 5 * time.Second
	// headsetCheckInterval is how often the microphone and the talk limit are checked.
	headsetCheckInterval = 250 * time.Millisecond
	// headsetCheckLate is the time after the check before from which on a check says nothing
	// about the sound card: the process stood still, and no frame could come either.
	headsetCheckLate = 2 * headsetCheckInterval
	// micSilenceLimit is how long the sound card may deliver no frame before it counts as
	// lost, or as absent after it was opened. Frames come every 20 ms, also while nobody
	// talks.
	micSilenceLimit = 2 * time.Second
	// micSilentChecks is micSilenceLimit in checks. A clock would also count the time in
	// which the process stood still.
	micSilentChecks = int(micSilenceLimit / headsetCheckInterval)

	headsetReadyMsg   = "comms: headset ready"
	headsetMissingMsg = "comms: no headset; the node goes on without one"
)

var (
	errButtonGone      = errors.New("the button's device is gone")
	errButtonNotOpened = errors.New("the button's device did not open in time")
	errSoundSilent     = errors.New("the sound card delivers no frames")
	errSoundGone       = errors.New("the sound card delivers no more frames")
	errOtherCard       = errors.New("the sound card was listed only after another one had been opened")
)

// runHeadset is the PTT loop while ROAPI is active. It opens the button, then the sound
// card, and tries again every audioRecoveryInterval when either is missing.
//
// It returns when ctx ends. By then the headset's talk has ended, the source has stopped
// and the sound card is closed. Nothing but its caller waits for it, so an open that
// takes long holds up neither the radio device nor the mesh.
func (cfg *CommsConfig) runHeadset(ctx context.Context, rt *CommsRuntime) {
	missing := false           // and the log has said so
	tries := audioInitAttempts // of the sound card, which may still be settling at boot

	for {
		h := newHeadset(cfg, rt, missing)

		err := h.open(ctx, tries)
		if err == nil {
			missing = false

			h.quiet.Store(false)
			cfg.Log.Info().Msg(headsetReadyMsg)

			err = h.use(ctx)
		}

		if ctx.Err() == nil { // or it is a stop, not a loss
			level := zerolog.WarnLevel
			if missing {
				level = zerolog.DebugLevel
			}

			// Before close, which waits for the source.
			cfg.Log.WithLevel(level).Err(err).
				Dur("retry_in", cfg.audioRecoveryInterval).
				Msg(headsetMissingMsg)
		}

		h.close()

		missing, tries = true, 1

		if !sleepCtx(ctx, cfg.audioRecoveryInterval) {
			return
		}
	}
}

// headset is one attempt at the wired headset: its button and its sound card, from the
// open until both are closed. Only the goroutine of runHeadset uses it.
type headset struct {
	cfg *CommsConfig
	rt  *CommsRuntime
	// quiet holds back what the source and the sound code report, see quietLog.
	quiet *atomic.Bool

	events     <-chan control.PTTEvent
	stopButton func() // nil until there is a source
	closeSound func() // nil until the sound card is open

	// talkSince is when the headset's talk began to count towards RoapiMaxTalk. Zero while
	// none does.
	talkSince time.Time

	lastFrame    time.Time // when the microphone's last frame came, at the last look
	silentChecks int       // that found no newer frame and were not late, since lastFrame
}

// newHeadset prepares an attempt. A quiet one reports at debug level at most.
func newHeadset(cfg *CommsConfig, rt *CommsRuntime, quiet bool) *headset {
	h := &headset{cfg: cfg, rt: rt, quiet: new(atomic.Bool)}

	if quiet {
		h.quiet.Store(true)

		quietCfg := *cfg
		quietCfg.Log = zerolog.New(quietLog{log: cfg.Log, quiet: h.quiet}).Level(cfg.Log.GetLevel())
		h.cfg = &quietCfg
	}

	return h
}

// open opens the button, then the sound card, which it tries that many times. Only when
// both are there and the microphone delivers does the headset take part.
func (h *headset) open(ctx context.Context, tries int) error {
	if err := h.openButton(ctx); err != nil {
		return err
	}

	stopDiscarding := h.discardPresses()
	err := h.openSound(ctx, tries)

	if there := stopDiscarding(); err == nil && !there {
		err = errButtonGone
	}

	if err != nil {
		return err
	}

	h.rt.setHeadsetOn(true)

	return nil
}

// openButton builds a new source and waits until its device is open.
func (h *headset) openButton(ctx context.Context) error {
	src, err := h.cfg.buildEventSource(h.rt)
	if err != nil {
		return fmt.Errorf("find the button: %w", err)
	}

	h.startSource(ctx, src)

	reporter, ok := src.(control.OpenReporter)
	if !ok {
		return nil
	}

	timeout := time.NewTimer(headsetOpenTimeout)
	defer timeout.Stop()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("open the button: %w", ctx.Err())
		case <-reporter.Opened():
			return nil
		case _, ok := <-h.events:
			if !ok {
				return errButtonGone
			}
		case <-timeout.C:
			return errButtonNotOpened
		}
	}
}

// startSource starts src and the pump for its volume buttons. stopButton stops both and
// waits for them.
func (h *headset) startSource(ctx context.Context, src control.EventSource) {
	ctx, cancel := context.WithCancel(ctx)
	h.events = src.Events(ctx)

	var pump sync.WaitGroup

	if aux, ok := src.(control.AuxEventSource); ok && h.cfg.AuxHandler != nil {
		pump.Go(func() { h.cfg.runAuxPump(ctx, aux) })
	}

	h.stopButton = func() {
		cancel()

		for range h.events { // closed when the source has stopped
		}

		pump.Wait()
	}
}

// discardPresses throws away what the button sends, so that no press from before the
// headset is ready starts a talk. The returned function ends that and reports whether the
// button is still there.
func (h *headset) discardPresses() (stop func() bool) {
	quit := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)

		for {
			select {
			case <-quit:
				return
			case _, ok := <-h.events:
				if !ok {
					return
				}
			}
		}
	}()

	return func() bool {
		close(quit)
		<-done

		for {
			select {
			case _, ok := <-h.events:
				if !ok {
					return false
				}
			default:
				return true
			}
		}
	}
}

// findCard points ALSA_CARD at the headset's sound card. The button of an OpenVLM can be
// there a moment before its sound card is listed, and without ALSA_CARD the sound can open
// on another card, so there it looks a second time. With other sources, finding none is
// normal.
func (h *headset) findCard(ctx context.Context) error {
	h.cfg.detectALSACard()

	if h.cfg.ControlSource != defaultCtrlSrc || os.Getenv("ALSA_CARD") != "" {
		return nil
	}

	if !sleepCtx(ctx, h.cfg.audioInitRetryDelay) {
		return fmt.Errorf("find the sound card: %w", ctx.Err())
	}

	h.cfg.detectALSACard()

	return nil
}

// openSound finds the sound card, opens it, sets its levels and waits until it delivers.
func (h *headset) openSound(ctx context.Context, tries int) error {
	if err := h.findCard(ctx); err != nil {
		return err
	}

	for {
		card := os.Getenv("ALSA_CARD")

		cleanup, err := h.cfg.openHardwareAudio(h.rt)
		if err == nil {
			h.closeSound = cleanup
			h.cfg.applyMixerStartup(&h.cfg.Log)

			// The mixer looks for the card as well, and may be the first to find it.
			if os.Getenv("ALSA_CARD") != card {
				return errOtherCard
			}

			return h.awaitFrame(ctx)
		}

		if tries--; tries == 0 || !sleepCtx(ctx, h.cfg.audioInitRetryDelay) {
			return fmt.Errorf("open the sound card: %w", err)
		}
	}
}

// awaitFrame waits for the first frame of the microphone. It counts waits instead of time, so
// that a process that stands still meanwhile does not use up the limit.
func (h *headset) awaitFrame(ctx context.Context) error {
	mic, ok := h.rt.Broadcast().(frameClock)
	if !ok {
		return nil
	}

	for waited := time.Duration(0); ; waited += frameDuration {
		h.lastFrame = mic.LastFrameAt()
		if !h.lastFrame.IsZero() {
			return nil
		}

		if waited >= micSilenceLimit {
			return errSoundSilent
		}

		if !sleepCtx(ctx, frameDuration) {
			return fmt.Errorf("wait for the sound card: %w", ctx.Err())
		}
	}
}

// use handles the button's events until the headset is lost, and returns how. It returns
// nil when ctx ends.
func (h *headset) use(ctx context.Context) error {
	check := time.NewTicker(headsetCheckInterval)
	defer check.Stop()

	lastCheck := time.Now()

	for {
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-h.events:
			if !ok {
				return errButtonGone
			}

			h.cfg.handlePTTEvent(h.rt, ev)
		case <-check.C:
			late := time.Since(lastCheck) >= headsetCheckLate
			lastCheck = time.Now()

			check.Reset(headsetCheckInterval) // or the next one could follow at once

			if h.micSilent(late) {
				return errSoundGone
			}
		}

		h.limitTalk()
	}
}

// frameClock is a capture stream that knows when its last frame came: never, if that is the
// zero time. It is not part of BroadcastCapture, and a stream that cannot tell is never
// silent.
type frameClock interface{ LastFrameAt() time.Time }

var _ frameClock = (*audio.BroadcastEncoder)(nil)

// micSilent reports whether the sound card has stopped delivering frames, which is how
// it shows that it was unplugged. It runs once per check, and only checks that are not
// late count against the card.
func (h *headset) micSilent(late bool) bool {
	mic, ok := h.rt.Broadcast().(frameClock)
	if !ok {
		return false
	}

	if frame := mic.LastFrameAt(); !frame.Equal(h.lastFrame) {
		h.lastFrame, h.silentChecks = frame, 0
	} else if !late {
		h.silentChecks++
	}

	return h.silentChecks >= micSilentChecks
}

// limitTalk ends the headset's talk when it has gone on for RoapiMaxTalk while a radio
// device was connected. It runs after every event, so that a talk that ends and starts
// again between two checks counts from its own start.
func (h *headset) limitTalk() {
	if h.rt.transmitting() != talkerHeadset || !h.rt.hasDevice() {
		h.talkSince = time.Time{}

		return
	}

	if h.talkSince.IsZero() {
		h.talkSince = time.Now()
	}

	if limit := h.cfg.RoapiMaxTalk; limit > 0 && time.Since(h.talkSince) >= limit {
		h.cfg.Log.Info().Dur("limit", limit).Msg("comms: talk of the headset has reached its limit")
		h.cfg.endTransmission(h.rt)
		h.talkSince = time.Time{}
	}
}

// close ends the headset's talk without a tone and closes whatever is open. A talk of the
// radio device goes on.
func (h *headset) close() {
	h.cfg.stopTransmissionQuietly(h.rt)
	// Before the sound card closes: nobody reads the headset's buffers from then on.
	h.rt.setHeadsetOn(false)

	if h.stopButton != nil {
		h.stopButton()
	}

	if h.closeSound != nil {
		h.closeSound()
	}

	h.rt.SetBroadcast(nil)
	control.ForgetDetectedALSACard()
}

// quietLog is the writer of a logger. It passes each message on to log, and while quiet is
// set at debug level at most.
type quietLog struct {
	log   zerolog.Logger
	quiet *atomic.Bool
}

var _ zerolog.LevelWriter = quietLog{}

// Write implements io.Writer. A zerolog.Logger calls WriteLevel.
func (q quietLog) Write(line []byte) (int, error) {
	return q.WriteLevel(zerolog.NoLevel, line)
}

// WriteLevel implements zerolog.LevelWriter. The level is part of the finished line, so it
// takes the line apart and logs it again.
func (q quietLog) WriteLevel(level zerolog.Level, line []byte) (int, error) {
	var fields map[string]any

	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()

	if err := dec.Decode(&fields); err != nil {
		return 0, fmt.Errorf("take a log line apart: %w", err)
	}

	msg, _ := fields[zerolog.MessageFieldName].(string)

	delete(fields, zerolog.MessageFieldName)
	delete(fields, zerolog.LevelFieldName)

	if q.quiet.Load() {
		level = min(level, zerolog.DebugLevel)
	}

	q.log.WithLevel(level).Fields(fields).Msg(msg)

	return len(line), nil
}
