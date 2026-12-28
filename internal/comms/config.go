package comms

import (
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"

	"github.com/openmanet/openmanetd/internal/comms/announce"
	"github.com/openmanet/openmanetd/internal/comms/audio"
	"github.com/openmanet/openmanetd/internal/comms/codec"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/openmanet/openmanetd/internal/comms/device"
	"github.com/openmanet/openmanetd/internal/comms/gpio"
	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/openmanet/openmanetd/internal/comms/talkgroup"
	"github.com/openmanet/openmanetd/internal/comms/webaudio"
	"github.com/openmanet/openmanetd/internal/config"
)

// ─── CommsRuntime ─────────────────────────────────────────────────────────────

// BroadcastCapture is the unified capture stream interface the runtime
// exposes to the TX path. It extends device.AudioStream (lifecycle
// Start/Stop/Close, called once per StartHardware cycle) with a per-PTT
// SetTxEnabled gate. Captured frames always flow to the optional VOX tap;
// they only flow to the Opus encoder + RTP send when SetTxEnabled(true)
// is the most recent call. The stream is opened once at StartHardware
// and stays open for the lifetime of the comms run.
type BroadcastCapture interface {
	device.AudioStream
	SetTxEnabled(bool)
}

// CommsRuntime holds live resources allocated by Start. All audio/network
// fields are interfaces so that unit tests can inject fakes without hardware.
//
// RemoteRxActive is the cached half-duplex receive flag. The PTT TX path
// reads it via isReceivingRemote in O(1) instead of walking every port's
// HalfDuplexGate. It is set immediately by receiveLoop on every inbound
// packet from a send-enabled port (no false negatives at the start of an
// incoming stream) and cleared by halfDuplexDecayLoop on a coarse 100 ms
// ticker once every gate's window has expired.
type CommsRuntime struct { //nolint:govet // fieldalignment: mu must sit directly above the broadcastStream field it guards (.claude/rules/concurrency.md); the pointer-scan-optimal layout would separate them.
	Encoder         codec.AudioEncoder
	FECAdapter      *FECAdapter
	WebBridge       *webaudio.Bridge
	WebEvtSrc       *control.WebEventSource
	LocalIP         atomic.Pointer[string]
	BroadcastTap    atomic.Pointer[chan []float32]
	Ports           []*PortChannel
	BeepBufferStart []int16
	BeepBufferStop  []int16
	// PlaybackOutputLatency is the actual output latency the backend
	// granted when the per-port playback streams were opened. The TX
	// path uses it in beginTransmission to delay SetTxEnabled(true)
	// until the start-tone beep has fully emerged from the speaker so
	// an acoustic (or device sidetone) path from speaker → mic cannot
	// pick the beep up and transmit it.
	PlaybackOutputLatency time.Duration
	// Broadcasting is true while anyone at this node transmits, the headset or the
	// radio device. Written by claimTx and releaseTx only.
	Broadcasting   atomic.Bool
	RemoteRxActive atomic.Bool

	// ActiveChannel is the 1-based talk group most recently applied by
	// SelectTalkGroup (or seeded from the boot-time toggles). 0 until a
	// selection or seed happens. Read lock-free by status and snapshot.
	ActiveChannel atomic.Int32
	// Events fans talk group changes out to the announcer, streaming
	// RPC subscribers, and any future listeners. Allocated once in
	// Start; nil in minimal test runtimes (Notify is nil-safe).
	Events *talkgroup.Registry
	// Announcer plays talk group voice clips; nil in web mode, when clip
	// decode failed, or in minimal test runtimes.
	Announcer *announce.Player
	// GPIOSel is the hardware talk group selector; nil when the board
	// doesn't wire one, the operator disabled it, or open failed.
	GPIOSel *gpio.Selector
	// Link is the mesh link watcher behind the no-peers PTT block and the
	// link-restored cue. Set once by startLinkWatch before Start publishes
	// the Service (SetDefault) and never written again; nil when no
	// LinkProbe is wired (frontend-only mode, minimal test runtimes).
	// Every *linkwatch.Watcher method is nil-receiver safe.
	Link *linkwatch.Watcher
	// Roapi is the engine behind Radio over API, which connects a radio device. Nil
	// unless ROAPI is active. Set before Start publishes the Service and never written
	// again. Run runs it.
	Roapi *roapi.Engine

	// selectMu serializes SelectTalkGroup's multi-port flip so two
	// concurrent selections cannot interleave partial port states. Never
	// taken on the audio or packet hot paths, except by the engine of ROAPI, once
	// per 20 ms of the device's talk: see deviceMaySend.
	//
	// It also protects selectionsEnded, which is true once a selection would no longer be
	// saved. That is only while ROAPI is active.
	selectMu        sync.Mutex
	selectionsEnded bool

	// txMu protects txHolder, the talker that holds the transmission, and is held for
	// every write to Broadcasting, so under the lock the two agree.
	//
	// It is also held while a frame of the radio device is encoded and sent, and while
	// one of the headset is, if headsetGate is the encoder's Gate. ROAPI needs that
	// gate: Encoder and the ports' RTP sessions take one user at a time, and with ROAPI
	// both the headset's encode goroutine and the device's use them. And a change of
	// talker then waits until the frame on its way has left, so no frame of one leaves
	// during the talk of the other. Without ROAPI the headset's frames do not take the
	// lock.
	//
	// Holding it across the UDP send is a deliberate exception to
	// .claude/rules/concurrency.md: a UDP send waits for no receiver, and the lock is
	// contested only when the talker changes. The send does wait while the socket's
	// buffer is full, with no write deadline, and then the PTT loop can wait here too.
	// At a PTT release the microphone is closed and the stop tone queued by then, so
	// only the end of the talk comes late.
	//
	// Audio callbacks must not take it. They read txHolder through transmitting.
	txMu     sync.Mutex
	txHolder atomic.Uint32

	// radio joins the radio device to the node's audio. Nil unless ROAPI is active. Set
	// before Start publishes the Service and before Run starts the receive loops, and
	// never written again.
	radio *radioPath

	// deviceConnected reports whether a radio device is connected through ROAPI. Read
	// through hasDevice, by the PTT loop and by RPC handlers, so any goroutine may call it
	// and it does not wait. Set before Start publishes the Service and never written again.
	// Nil means that none is.
	deviceConnected func() bool

	// mu protects broadcastStream. It is written at startup by
	// initAudioIO/startHardwareAudio and again by the Run loop's audio
	// recovery path; it is read from the Run goroutine (transmit paths)
	// and from the instrumentation snapshot goroutine, so a plain field
	// is not enough once recovery can install it mid-run.
	mu              sync.RWMutex
	broadcastStream BroadcastCapture

	// audioCleanup is the malgo teardown produced by a successful hardware
	// audio init. Written by Start (startup path) and by the Run loop's
	// recovery path, read by Start's deferred teardown after Run returns.
	// Run executes synchronously on the Start goroutine, so all accesses
	// are sequential and no lock is needed.
	audioCleanup func()
}

// hasDevice reports whether a radio device is connected.
func (rt *CommsRuntime) hasDevice() bool {
	return rt.deviceConnected != nil && rt.deviceConnected()
}

// Broadcast returns the live capture stream, or nil when hardware audio is
// not (yet) up. Reads outnumber writes by orders of magnitude, hence RWMutex.
func (rt *CommsRuntime) Broadcast() BroadcastCapture {
	rt.mu.RLock()
	defer rt.mu.RUnlock()

	return rt.broadcastStream
}

// SetBroadcast installs the capture stream produced by a successful
// hardware audio init (startup or in-run recovery).
func (rt *CommsRuntime) SetBroadcast(bs BroadcastCapture) {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	rt.broadcastStream = bs
}

// ─── LinkProbe ────────────────────────────────────────────────────────────────

// LinkProbe is the mesh neighbor source for the link watcher. The daemon
// wires it to the batctl snapshot cache. Both funcs are called from the
// PTT path and the watcher goroutine, so they must be concurrency-safe
// and must not block.
type LinkProbe struct {
	// Counts returns the neighbors and originators heard within maxAge.
	// An error means "unknown" and never blocks PTT.
	Counts func(maxAge time.Duration) (linkwatch.Counts, error)
	// Refresh asks the cache to refresh early. Optional.
	Refresh func()
}

// ─── CommsConfig ──────────────────────────────────────────────────────────────

// CommsConfig holds the static configuration for the comms subsystem.
// Allocate one with NewComms and call Start to begin operation. All
// exported fields must be set before Start is called.
//
// CommsConfig is treated as immutable after Start: the live runtime is
// owned by *Service (returned by Start via SetDefault) so the static
// config and the per-startup runtime have distinct lifetimes.
type CommsConfig struct {
	// BluetoothSession is supplied only by the Bluetooth lifecycle owner. Saved
	// comms configuration alone must never authorize radio connections or TX.
	BluetoothSession    BluetoothSession
	testToneC           <-chan chan error
	BluetoothDevicePath string

	Log        zerolog.Logger
	AuxHandler control.AuxEventHandler
	Interrupt  chan os.Signal
	// AudioMixerStartup, when non-nil, re-applies persisted hardware mixer
	// levels (speaker/mic volume), enforces the AGC policy (persisted
	// value, defaulting to disabled), and clears mute switches. Invoked
	// after ALSA card detection in Start and again after every successful
	// in-run audio recovery — a USB replug resets the card's mixer state.
	// runHeadset invokes it each time it has opened the sound card.
	// The manager wires it whenever a hardware mixer accessor exists; the
	// closure re-reads config at every invocation, so levels first
	// persisted mid-run still reach later recoveries. It reports to log, or
	// to the mixer's own logger when that is nil. The field is nil only when
	// no mixer is wired (tests, frontend-only mode).
	AudioMixerStartup func(log *zerolog.Logger)
	// RoapiPrepare gets the access token for ROAPI ready, if devices need one. Start calls it
	// once, only while ROAPI is active. Its error is logged, so it must not contain the token.
	RoapiPrepare func() error
	// SaveRoapiTalkgroup saves the talk group that was selected last, while ROAPI is
	// active. It is called from one goroutine at a time and may take a while.
	SaveRoapiTalkgroup func(talkgroup int) error
	// publishFn makes the service available in place of SetDefault for tests.
	publishFn            func(svc *Service)
	startHardwareAudioFn func(rt *CommsRuntime) (func(), error)
	// startStreamsFn overrides the malgo device open inside
	// startHardwareAudio for tests. Nil means audio.Init.StartHardware.
	startStreamsFn func(in *audio.Init, slots []audio.PortSlot) (*audio.BroadcastEncoder, func(), error)
	// detectALSACardFn overrides ALSA card auto-detection for tests. When
	// nil, detectALSACard falls back to control.DetectAndSetALSACard(cfg.Log).
	detectALSACardFn func()
	// eventSourceFn builds the source in place of buildEventSource for tests. It gets
	// the logger that the source has to use.
	eventSourceFn func(log zerolog.Logger) (control.EventSource, error)
	// readUDPDropsFn overrides the /proc/net/udp kernel-drop scan for
	// tests. When nil, readUDPDrops falls back to readUDPSocketDrops.
	readUDPDropsFn func(localPort int) (int64, error)
	// gpioSelectorSupportedFn overrides the board capability check for
	// tests. Nil means board.GPIOSelectorSupported.
	gpioSelectorSupportedFn func() bool
	// LinkAlerts returns the live comms.linkAlerts.* settings. It is
	// called on every PTT press and watcher tick, so a persisted change
	// applies without restarting comms. Nil means both features off.
	// Read through linkSettings, which also applies the ROIP override.
	LinkAlerts func() linkwatch.Settings
	// linkNow overrides the link watcher's clock for tests. Nil means
	// time.Now.
	linkNow func() time.Time
	// LinkProbe feeds the link watcher. A nil Counts leaves rt.Link nil,
	// so PTT and cues behave as they did before link alerts.
	LinkProbe                LinkProbe
	BluetoothOutputDevice    string
	NanoPTTDevicePath        string
	CommKey                  string
	BluetoothInputDevice     string
	Iface                    string
	BluetoothAudioDeviceHint string
	ControlSource            string
	NanoPTTDeviceName        string
	RtpID                    string
	McastPorts               []McastPortConfig
	HalfDuplexThreshold      time.Duration
	audioInitRetryDelay      time.Duration
	ROIPMaxTXDuration        time.Duration
	ROIPVOXHoldTime          time.Duration
	EncoderComplexity        int
	PttStartDelayMs          int
	CaptureFramesPerBuffer   int
	CaptureLatencyMs         int
	PacketLossPerc           int
	// RoapiMaxTalk is the longest talk of the radio device, or of anyone it hears. It also
	// ends a talk of the headset that has gone on for this long while a device is
	// connected, which cannot transmit meanwhile. applyDefaults sets it while ROAPI is
	// active, because zero means no limit for the headset.
	RoapiMaxTalk time.Duration
	// RoapiTalkgroup is the talk group to start with while ROAPI is active, 0 for the
	// usual one.
	RoapiTalkgroup int
	// DSCP is applied to both sender sockets of every Send-enabled port
	// at build time (IP_TOS = DSCP<<2, SO_PRIORITY = 256 + DSCP>>3). The
	// config layer resolves absent-vs-zero before this struct is built:
	// 0 always means "marking off" here and applyDefaults must not
	// overwrite it, or the operator's `dscp: 0` kill switch would break.
	DSCP              int
	PlaybackLatencyMs int
	// audioRecoveryInterval is the Run-loop ticker period for re-attempting
	// hardware audio init after startup failed (OpenVLM unplugged at boot,
	// transient ALSA error). <= 0 disables in-run recovery; applyDefaults
	// sets the production value. runHeadset, which must have a value > 0,
	// waits as long between two attempts.
	audioRecoveryInterval time.Duration
	// webStatInterval overrides the webPlayoutLoop stat-reporting ticker
	// period for tests. <= 0 (production) uses webStatDefaultInterval.
	webStatInterval    time.Duration
	ROIPVOXThreshold   float32
	MicGain            float32
	EnableNanoPTT      bool
	EnableBluetoothPtt bool
	Enable             bool
	Trace              bool
	Loopback           bool
	Debug              bool
	GPIOSelectorEnable bool
	// RoapiEnable is the setting only. roapiActive says whether ROAPI runs.
	RoapiEnable     bool
	ROIPCOSGPIOMask byte
}

const bs22SCODeviceSpec = "bt_sco"

// NewComms copies cfg and returns a pointer ready for Start.
func NewComms(cfg CommsConfig) *CommsConfig {
	mcastPorts := make([]McastPortConfig, len(cfg.McastPorts))
	copy(mcastPorts, cfg.McastPorts)

	return &CommsConfig{
		BluetoothSession:         cfg.BluetoothSession,
		BluetoothDevicePath:      cfg.BluetoothDevicePath,
		Log:                      cfg.Log,
		Interrupt:                cfg.Interrupt,
		Enable:                   cfg.Enable,
		Iface:                    cfg.Iface,
		McastPorts:               mcastPorts,
		CommKey:                  cfg.CommKey,
		RtpID:                    cfg.RtpID,
		Debug:                    cfg.Debug,
		GPIOSelectorEnable:       cfg.GPIOSelectorEnable,
		Loopback:                 cfg.Loopback,
		Trace:                    cfg.Trace,
		ControlSource:            cfg.ControlSource,
		MicGain:                  cfg.MicGain,
		EnableNanoPTT:            cfg.EnableNanoPTT,
		NanoPTTDevicePath:        cfg.NanoPTTDevicePath,
		NanoPTTDeviceName:        cfg.NanoPTTDeviceName,
		EnableBluetoothPtt:       cfg.EnableBluetoothPtt,
		BluetoothAudioDeviceHint: cfg.BluetoothAudioDeviceHint,
		BluetoothInputDevice:     cfg.BluetoothInputDevice,
		BluetoothOutputDevice:    cfg.BluetoothOutputDevice,
		ROIPCOSGPIOMask:          cfg.ROIPCOSGPIOMask,
		ROIPVOXThreshold:         cfg.ROIPVOXThreshold,
		ROIPVOXHoldTime:          cfg.ROIPVOXHoldTime,
		ROIPMaxTXDuration:        cfg.ROIPMaxTXDuration,
		RoapiEnable:              cfg.RoapiEnable,
		RoapiTalkgroup:           cfg.RoapiTalkgroup,
		RoapiMaxTalk:             cfg.RoapiMaxTalk,
		SaveRoapiTalkgroup:       cfg.SaveRoapiTalkgroup,
		RoapiPrepare:             cfg.RoapiPrepare,
		HalfDuplexThreshold:      cfg.HalfDuplexThreshold,
		EncoderComplexity:        cfg.EncoderComplexity,
		PacketLossPerc:           cfg.PacketLossPerc,
		DSCP:                     cfg.DSCP,
		PlaybackLatencyMs:        cfg.PlaybackLatencyMs,
		CaptureLatencyMs:         cfg.CaptureLatencyMs,
		CaptureFramesPerBuffer:   cfg.CaptureFramesPerBuffer,
		PttStartDelayMs:          cfg.PttStartDelayMs,
		AuxHandler:               cfg.AuxHandler,
		AudioMixerStartup:        cfg.AudioMixerStartup,
		LinkProbe:                cfg.LinkProbe,
		LinkAlerts:               cfg.LinkAlerts,
	}
}

// ─── applyDefaults ────────────────────────────────────────────────────────────

func (cfg *CommsConfig) applyDefaults() {
	if cfg.Iface == "" {
		cfg.Iface = defaultIface
	}

	if len(cfg.McastPorts) == 0 {
		tgs := config.GetMulticastTalkGroups()
		cfg.McastPorts = make([]McastPortConfig, len(tgs))

		for i, tg := range tgs {
			// Open sockets for every talk group so that EnableTalkGroupSend /
			// EnableTalkGroupReceive can activate any port at runtime without
			// a restart. Only port 0 is active on first startup.
			active := i == 0
			cfg.McastPorts[i] = McastPortConfig{
				Address:            tg.Address,
				Port:               tg.Port,
				Send:               true,
				Receive:            true,
				InitSendEnabled:    &active,
				InitReceiveEnabled: &active,
			}
		}
	}

	if cfg.CommKey == "" {
		cfg.CommKey = defaultKey
	}

	if cfg.NanoPTTDevicePath == "" {
		cfg.NanoPTTDevicePath = defaultCommDevice
	}

	if cfg.NanoPTTDeviceName == "" {
		cfg.NanoPTTDeviceName = defaultCommName
	}

	cfg.ControlSource = normalizeControlSource(cfg.ControlSource)

	cfg.applyBluetoothAudioDefaults()
	cfg.applyRoapiDefaults()

	// Apply ROIP-specific defaults after ControlSource is normalised.
	if cfg.ControlSource == controlSourceROIP {
		if cfg.ROIPCOSGPIOMask == 0 && cfg.ROIPVOXThreshold == 0 {
			// Neither explicitly configured: default to COS-primary, VOX fallback.
			cfg.ROIPCOSGPIOMask = control.ROIPDefaultCOSMask
			cfg.ROIPVOXThreshold = control.ROIPDefaultVOXThresh
		}

		if cfg.ROIPVOXThreshold > 0 && cfg.ROIPVOXHoldTime == 0 {
			cfg.ROIPVOXHoldTime = control.ROIPDefaultVOXHold
		}

		if cfg.ROIPMaxTXDuration == 0 {
			cfg.ROIPMaxTXDuration = control.ROIPDefaultMaxTX
		}
	}

	if cfg.RtpID == "" {
		if hostname, err := os.Hostname(); err == nil && hostname != "" {
			cfg.RtpID = hostname
		}
	}

	if cfg.audioInitRetryDelay == 0 {
		cfg.audioInitRetryDelay = defaultAudioInitRetryDelay
	}

	if cfg.audioRecoveryInterval == 0 {
		cfg.audioRecoveryInterval = defaultAudioRecoveryInterval
	}
}

// applyRoapiDefaults changes the settings that ROAPI cannot work with.
func (cfg *CommsConfig) applyRoapiDefaults() {
	if !cfg.roapiActive() {
		return
	}

	// The node's own packets would play the radio device its own voice.
	cfg.Loopback = false

	if cfg.RoapiMaxTalk <= 0 {
		cfg.RoapiMaxTalk = config.DefaultCommsRoapiMaxTalk
	}
}

// roapiActive reports whether ROAPI runs: it is turned on, and it works with the control
// source.
func (cfg *CommsConfig) roapiActive() bool {
	return cfg.RoapiEnable && RoapiAvailable(cfg.ControlSource, cfg.EnableBluetoothPtt)
}

// headsetOptional reports whether the node goes on without its headset. runHeadset then
// opens the button and the sound card whenever they are there, and nothing else does.
func (cfg *CommsConfig) headsetOptional() bool {
	return cfg.roapiActive() && cfg.hasLocalAudio()
}

// hasLocalAudio reports whether the node plays and captures audio on a sound
// card of its own. With the web source the browser does, and with none there is
// no headset at all.
func (cfg *CommsConfig) hasLocalAudio() bool {
	switch normalizeControlSource(cfg.ControlSource) {
	case controlSourceWeb, controlSourceNone:
		return false
	default:
		return true
	}
}

// linkSettings returns the live link alert settings. Nil LinkAlerts means
// both features off. ROIP forces both off whatever the config says: the
// speaker output feeds the attached radio, so a cue would go out over the
// air. So does none, which has no speaker for a cue and no PTT button to
// refuse. Called on every PTT press and from the watcher goroutine; it reads
// only fields fixed before Start publishes the Service and does not allocate.
func (cfg *CommsConfig) linkSettings() linkwatch.Settings {
	if cfg.LinkAlerts == nil {
		return linkwatch.Settings{}
	}

	s := cfg.LinkAlerts()

	if src := normalizeControlSource(cfg.ControlSource); src == controlSourceROIP || src == controlSourceNone {
		s.NoPeersBlock = false
		s.RestoredTone = false
	}

	return s
}

func (cfg *CommsConfig) applyBluetoothAudioDefaults() {
	// BS-22 HM uses Bluetooth SCO. In the combined BS-22 mode, resolve the
	// audio path to BlueALSA SCO by default.
	if cfg.ControlSource == controlSourceBS22 {
		spec := bs22SCODeviceSpec
		if selected, err := cfg.selectedBluetoothAudioSpec(); err == nil {
			spec = selected
		}

		cfg.BluetoothAudioDeviceHint = spec
		cfg.BluetoothInputDevice = spec
		cfg.BluetoothOutputDevice = spec
	}

	// XEVENT-only mode accepts explicit BlueALSA ALSA device specs. If none
	// are supplied, use the logical SCO alias for both directions.
	if cfg.ControlSource == controlSourceBlueALSAXEvent {
		if cfg.BluetoothAudioDeviceHint == "" {
			cfg.BluetoothAudioDeviceHint = bs22SCODeviceSpec
		}

		if cfg.BluetoothInputDevice == "" {
			cfg.BluetoothInputDevice = cfg.BluetoothAudioDeviceHint
		}

		if cfg.BluetoothOutputDevice == "" {
			cfg.BluetoothOutputDevice = cfg.BluetoothAudioDeviceHint
		}
	}

	if cfg.BluetoothAudioDeviceHint != "" {
		if cfg.BluetoothInputDevice == "" {
			cfg.BluetoothInputDevice = cfg.BluetoothAudioDeviceHint
		}

		if cfg.BluetoothOutputDevice == "" {
			cfg.BluetoothOutputDevice = cfg.BluetoothAudioDeviceHint
		}
	}
}
