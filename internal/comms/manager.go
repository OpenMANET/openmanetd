package comms

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/rs/zerolog"

	"github.com/openmanet/openmanetd/internal/comms/control/alsa"
	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
	"github.com/openmanet/openmanetd/internal/config"
)

// CommsLifecycle defines the interface for managing comms runtime lifecycle.
// The handler depends on this interface so that tests can provide a mock.
type CommsLifecycle interface {
	Enable() error
	Disable()
	IsRunning() bool
	State() State
}

// State is what somebody who finds no Service has to know.
type State int32

const (
	// StateOff means that comms is turned off, or that nobody has started it.
	StateOff State = iota
	// StateOn means that comms runs or will in a moment. It may be stopping to start again.
	StateOn
	// StateFailed means that comms is turned on but does not run: it could not start, or it
	// ended by itself. The log says why.
	StateFailed
)

// startFunc is the signature matching CommsConfig.Start for testability.
type startFunc func(ctx context.Context) error

// CommsManager owns the comms lifecycle and serializes enable/disable operations.
// It implements CommsLifecycle.
type CommsManager struct { //nolint:govet // fieldalignment: mu must sit directly above the fields it guards (.claude/rules/concurrency.md); the pointer-scan-optimal layout would separate them.
	cfg     *config.Config
	logger  zerolog.Logger
	mixer   *alsa.Volume
	buildFn func() *CommsConfig
	startFn func(*CommsConfig) startFunc

	// state is a State, apart from the setting, which State adds. Not under mu, which
	// Disable holds while comms stops.
	state atomic.Int32

	// mu serializes Enable/Disable and protects the fields below.
	// buildCommsConfig reads linkProbe and roapiPrepare and runs under mu (Enable
	// holds it).
	mu               sync.Mutex
	linkProbe        LinkProbe
	roapiPrepare     func() error
	cancel           context.CancelFunc
	done             chan struct{}
	running          bool
	bluetoothRunning bool
	bluetoothTone    chan chan error
	bluetoothRestore *CommsConfig
}

// NewCommsManager creates a new CommsManager. The manager is created at
// startup regardless of whether comms is enabled, so the API handler
// always has it. mixer is the shared hardware mixer accessor (also used
// by the CommsService audio-mixer RPCs); it may be nil in tests.
func NewCommsManager(cfg *config.Config, logger zerolog.Logger, mixer *alsa.Volume) *CommsManager {
	m := &CommsManager{
		cfg:    cfg,
		logger: logger,
		mixer:  mixer,
		startFn: func(cc *CommsConfig) startFunc {
			return cc.Start
		},
	}
	m.buildFn = m.buildCommsConfig

	return m
}

// buildCommsConfig reads the current configuration and builds a CommsConfig.
// Enable calls it with m.mu held, which is what makes the reads of linkProbe
// and roapiPrepare safe; it must not take m.mu itself.
func (m *CommsManager) buildCommsConfig() *CommsConfig {
	return NewComms(CommsConfig{
		Log:                      m.logger,
		Enable:                   true, // manager only calls Start when enabling
		Iface:                    m.cfg.GetMeshNetInterface(),
		Debug:                    m.cfg.GetCommsDebug(),
		GPIOSelectorEnable:       m.cfg.GetCommsGPIOSelectorEnable(),
		Loopback:                 m.cfg.GetCommsLoopback(),
		Trace:                    m.cfg.GetCommsTrace(),
		ControlSource:            m.cfg.GetCommsControlSource(),
		MicGain:                  m.cfg.GetCommsMicGain(),
		EnableNanoPTT:            m.cfg.GetCommsNanoPTTEnable(),
		NanoPTTDevicePath:        m.cfg.GetCommsNanoPTTDevicePath(),
		NanoPTTDeviceName:        m.cfg.GetCommsNanoPTTDeviceName(),
		EnableBluetoothPtt:       m.cfg.GetCommsBluetoothPttEnable(),
		BluetoothAudioDeviceHint: m.cfg.GetCommsBluetoothPttBluetoothAudioDeviceHint(),
		BluetoothInputDevice:     m.cfg.GetCommsBluetoothPttBluetoothInputDevice(),
		BluetoothOutputDevice:    m.cfg.GetCommsBluetoothPttBluetoothOutputDevice(),
		EncoderComplexity:        m.cfg.GetCommsEncoderComplexity(),
		PacketLossPerc:           m.cfg.GetCommsPacketLossPerc(),
		DSCP:                     m.cfg.GetCommsDSCP(),
		PlaybackLatencyMs:        m.cfg.GetCommsPlaybackLatencyMs(),
		CaptureLatencyMs:         m.cfg.GetCommsCaptureLatencyMs(),
		CaptureFramesPerBuffer:   m.cfg.GetCommsCaptureFramesPerBuffer(),
		AuxHandler: &alsa.Controller{
			Log: m.logger.With().Str("subsystem", "alsa-vol").Logger(),
		},
		AudioMixerStartup: m.mixerStartup(),
		LinkProbe:         m.linkProbe,
		LinkAlerts:        m.linkAlertsSettings(),
		RoapiEnable:       m.cfg.GetCommsRoapiEnable(),
		RoapiTalkgroup:    m.cfg.GetCommsRoapiTalkgroup(),
		RoapiMaxTalk:      m.cfg.GetCommsRoapiMaxTalk(),
		// Writes the config file. The daemon watches it, but that only reloads the
		// values: nothing restarts comms, which has its own copy of them.
		SaveRoapiTalkgroup: m.cfg.PersistCommsRoapiTalkgroup,
		RoapiPrepare:       m.roapiPrepare,
	})
}

// SetLinkProbe installs the mesh neighbor source for the comms link
// watcher. It applies from the next Enable; call it before the first one.
// Until it is called comms runs without a watcher: no PTT block, no
// restored cue.
func (m *CommsManager) SetLinkProbe(p LinkProbe) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.linkProbe = p
}

// SetRoapiPrepare installs what gets the access token for ROAPI ready, if devices
// need one, each time comms starts with ROAPI. It applies from the next Enable; call it before the
// first one.
func (m *CommsManager) SetRoapiPrepare(fn func() error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.roapiPrepare = fn
}

// linkAlertsSettings returns the live comms.linkAlerts.* settings closure.
// Like mixerStartup it re-reads the config at every call instead of
// capturing values here, so a setting persisted mid-run applies to the
// next PTT press or watcher tick without restarting comms.
func (m *CommsManager) linkAlertsSettings() func() linkwatch.Settings {
	cfg := m.cfg

	return func() linkwatch.Settings {
		return linkwatch.Settings{
			NoPeersBlock:  cfg.GetCommsLinkAlertsNoPeersBlock(),
			RestoredTone:  cfg.GetCommsLinkAlertsRestoredTone(),
			RestoredAfter: cfg.GetCommsLinkAlertsRestoredAfter(),
			PeerTimeout:   cfg.GetCommsLinkAlertsPeerTimeout(),
		}
	}
}

// mixerStartupUpdate translates persisted comms.audio values into an
// alsa.Update. All three fields are policy, not passthrough — always
// applied. Speaker and mic volume default to 100% when unset
// (config.DefaultCommsAudioSpeakerVolume / DefaultCommsAudioMicVolume) so
// hardware levels do not depend on the EEPROM image a unit was
// provisioned with or on prior alsamixer state, and AGC defaults to
// disabled when comms.audio.agc is unset, so the CM108B's automatic
// capture gain never rides along silently on a fresh install or after a
// USB replug resets the chip.
func mixerStartupUpdate(cfg *config.Config) alsa.Update {
	var u alsa.Update

	if v := cfg.GetCommsAudioSpeakerVolume(); v >= 0 {
		u.SpeakerPct = &v
	}

	if v := cfg.GetCommsAudioMicVolume(); v >= 0 {
		u.MicPct = &v
	}

	// The set flag is deliberately ignored: unset reads as false, which is
	// exactly the default this policy enforces.
	agc, _ := cfg.GetCommsAudioAGC()
	u.AGC = &agc

	return u
}

// mixerStartup returns the startup mixer re-apply closure, or nil when no
// hardware mixer is available. The config is re-read at invocation time
// (not captured here) so API-persisted values written after Enable() —
// including values set after the daemon started with no comms.audio key
// at all — are still picked up by later recoveries such as a USB replug.
func (m *CommsManager) mixerStartup() func(log *zerolog.Logger) {
	if m.mixer == nil {
		return nil
	}

	cfg := m.cfg
	mixer := m.mixer

	return func(log *zerolog.Logger) {
		mixer.ApplyStartup(context.Background(), log, mixerStartupUpdate(cfg))
	}
}

// Enable starts the comms subsystem. It is idempotent: if comms is already
// running it returns nil. The subsystem runs in a background goroutine and
// can be stopped with Disable. Validate is invoked synchronously so an
// invalid ControlSource is reported to the caller immediately rather than
// surfacing later as an asynchronous error inside the background goroutine.
func (m *CommsManager) Enable() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.running {
		return nil
	}

	if err := m.enableLocked(context.Background(), m.buildFn()); err != nil {
		m.settle(StateFailed) // the caller logs why

		return err
	}

	return nil
}

// enableLocked is shared by ordinary comms and the Bluetooth lifecycle owner.
func (m *CommsManager) enableLocked(parent context.Context, cc *CommsConfig) error {
	if err := parent.Err(); err != nil {
		return fmt.Errorf("enable comms: %w", err)
	}

	if err := cc.Validate(); err != nil {
		return err
	}

	if !cc.bluetoothConnectionAllowed() {
		return ErrBluetoothDisabled
	}

	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})

	start := m.startFn(cc)

	m.state.Store(int32(StateOn))

	go func() {
		defer close(done)

		err := start(ctx)
		if err != nil {
			m.logger.Error().Err(err).Msg("comms: subsystem exited with error")
		}

		// It is no failure if somebody stops comms. Whoever does says what comes next, and
		// that is StopBluetooth if the run has ended because Bluetooth may not go on.
		if ctx.Err() != nil || !cc.bluetoothConnectionAllowed() {
			return
		}

		if err == nil {
			m.logger.Error().Msg("comms: subsystem ended by itself")
		}

		m.settle(StateFailed)
	}()

	m.cancel = cancel
	m.done = done
	m.running = true
	m.logger.Info().Msg("comms: subsystem enabled")

	return nil
}

// Disable stops the comms subsystem and waits for cleanup to finish.
// It is idempotent: no-op if not running. If comms is still turned on in the config, it
// expects that Enable follows.
func (m *CommsManager) Disable() {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.bluetoothRestore = nil
	m.bluetoothRunning = false
	m.disableLocked()
	m.settle(StateOn)
}

func (m *CommsManager) disableLocked() {
	if !m.running {
		return
	}

	m.cancel()
	<-m.done

	m.cancel = nil
	m.done = nil
	m.running = false
	m.logger.Info().Msg("comms: subsystem disabled")
}

// IsRunning reports whether the comms subsystem is currently active.
func (m *CommsManager) IsRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.running
}

// State tells what became of comms. It never waits for it.
func (m *CommsManager) State() State {
	if !m.turnedOn() {
		return StateOff
	}

	return State(m.state.Load())
}

// settle notes the state of a comms that does not run. If it is turned off, that is all there
// is to say, also when somebody turns it on later.
func (m *CommsManager) settle(state State) {
	if !m.turnedOn() {
		state = StateOff
	}

	m.state.Store(int32(state))
}

// turnedOn reports whether the config says that comms is to run. The config may be nil in tests.
func (m *CommsManager) turnedOn() bool {
	return m.cfg != nil && m.cfg.GetCommsEnable()
}
