# Comms Package — Developer Architecture Guide

This document explains how the `comms` package and its sub-packages work
internally, how each component relates to the others, and how to extend it.
It is the companion to the higher-level [README](README.md).

The package was reorganized from a flat 40+ file layout into orchestration
code at the top level plus twelve sub-packages. References below use the
current names; if you're reading older history, the old single-port,
`pionRTPSession` / `rtpJitterBuffer` / `swappableSender` / `broadcastEncoder`
shape has been retired.

---

## Table of Contents

1. [Package Layout](#1-package-layout)
2. [Component Overview](#2-component-overview)
3. [Key Types](#3-key-types)
4. [Startup Sequence](#4-startup-sequence)
5. [Goroutine Topology](#5-goroutine-topology)
6. [Transmission Path](#6-transmission-path)
7. [Receive Path](#7-receive-path)
8. [RTP Jitter Buffer](#8-rtp-jitter-buffer)
9. [Comm Event System](#9-comm-event-system)
10. [Talk Group Control Plane](#10-talk-group-control-plane)
11. [Interface Reference](#11-interface-reference)
12. [Extending the Package](#12-extending-the-package)
13. [Testing Strategy](#13-testing-strategy)
14. [Radio over API](#14-radio-over-api)

---

## 1. Package Layout

```
internal/comms/
├── doc.go                Package doc + omd_omit_comms build stub
│
├── comms.go              buildCodec, sendToAllPorts, buildEventSource,
│                         package-level constants
├── config.go             CommsConfig, CommsRuntime, NewComms, applyDefaults
├── fec_adapter.go        FECAdapter (loss-adaptive packetLossPerc loop)
├── lifecycle.go          Start, startHardwareAudio / initAudioIO,
│                         seedActiveChannel, startAnnouncer,
│                         startGPIOSelector, startLinkWatch
├── manager.go            CommsManager (Enable / Disable / IsRunning /
│                         State)
├── service.go            Service + Default()/SetDefault() singleton +
│                         SelectTalkGroup / ActiveTalkGroup / Events /
│                         forwardSelections + WebAudioBridge /
│                         WebEventSource / TalkGroupStates /
│                         EnableTalkGroupSend / Receive
├── snapshot.go           CommsSnapshot + Service.Snapshot (instrumentation)
├── talker.go             claimTx / releaseTx (who transmits), headsetGate,
│                         sendDeviceFrame
├── headset.go            runHeadset (PTT loop while ROAPI is active; the
│                         headset may be missing)
├── radio.go              Joins the ROAPI engine to the node's audio
├── transmit.go           Run, beginTransmission, endTransmission,
│                         drainPlaybackBuffer, queueLocalAudioFrame,
│                         isBroadcasting, pttStartDelay
├── receive.go            receiveLoop, playoutOneFrame, webPlayoutLoop,
│                         halfDuplexDecayLoop, isReceivingRemote
├── network.go            buildNetwork, buildSinglePortChannel,
│                         replaceNetwork, listenRTPReceiver
├── port_channel.go       McastPortConfig, McastPortState, PortChannel,
│                         MarkRemoteRx, closePartial
├── control_register.go   init() registers the backends with
│                         control.Register; buildControlDeps; Validate
├── device.go             normalizeControlSource, RoapiAvailable,
│                         findCommDevice, logInputDeviceList
│
├── announce/             Talk group voice announcements (F2)
│   ├── announce.go           Player (latest-wins slot, 20 ms pacing loop)
│   ├── cues.go               Cue (CueNoPeers "Denied", CueLinkRestored
│   │                         "Rise"), synthesized int16 frames built at
│   │                         init, CueFrames; Player.Cue shares the
│   │                         latest-wins slot with Announce
│   ├── clips.go              go:embed clips/*.opus + decode-at-start
│   ├── ogg.go                minimal read-only Ogg page/packet walker
│   └── clips/                tg_01.opus … tg_05.opus (Piper, CC BY 4.0)
│                             + NOTICE (attribution, ships with clips)
│
├── audio/                Hardware-bound capture + per-port playback
│   ├── encoder.go            BroadcastEncoder + Deps + SendFn
│   ├── init.go               Init.BuildAudio / OpenBroadcastStream /
│   │                         StartHardware
│   └── port_slot.go          PortSlot (per-port playback wiring)
│
├── audiopool/            Buffer pools + audio constants (leaf)
│   └── audiopool.go          FrameSize, SampleRate, Channels, EncBufSize,
│                             Float32Pool, Int16Pool, EncBufPool, RMSEnergy
│
├── codec/                Opus encoder/decoder (leaf)
│   └── opus.go               AudioEncoder, AudioDecoder, NewOpusEncoder,
│                             NewOpusDecoder, EncodeS16, DecodeS16,
│                             DecodeFloat32
│
├── control/              PTT event sources, registry, half-duplex gate
│   ├── event.go              PTTEvent, EventSource interface
│   ├── source.go             ControlDeps, Factory, Register, Lookup, Names
│   ├── half_duplex_gate.go   HalfDuplexGate, DefaultHalfDuplexThreshold
│   ├── openvlm.go            OpenVLMSource + HIDDevice/HIDOpener +
│   │                         DetectAndSetALSACard / FromSys / FromRoot
│   ├── roip.go               ROIPSource (COS + VOX bridge)
│   ├── nanoptt.go            NanoPTTSource (evdev key press → PTTToggle)
│   ├── idle.go               NewIdleSource (the none source: no events)
│   ├── bs22_*.go, bluetooth_event_source.go
│   │                         Buttons of Bluetooth headsets
│   └── web_event_source.go   WebEventSource (RPC Push)
│
├── device/               Hardware discovery + AudioStream wrapper
│   ├── stream.go             AudioStream interface, NewMalgoStream
│   ├── alsa_silence.go       CGo: SilenceALSAProbeNoise / Restore
│   ├── cm108.go              CM108 sysfs walk (DiscoverCM108)
│   ├── evdev.go              FindEvdev
│   ├── network.go            IfaceIPv4, JoinMulticastGroup
│   └── malgo.go              ResolveAudio, LogAudioDevices
│
├── gpio/                 Raven 5-position hardware selector (F3)
│   ├── selector.go           Selector, Events(ctx), decodeChannel,
│   │                         SelectorPins (BCM 17/27/22/24/10 → TG 1-5),
│   │                         SelectorSnapshot, read-error breaker
│   └── hardware.go           sole go-gpiocdev importer (cdev uAPI v2:
│                             pull-up, both edges, kernel debounce)
│
├── roapi/                Engine of Radio over API (leaf but for audiopool)
│   ├── engine.go             Engine, Run (the only goroutine), Connect
│   ├── session.go            Session, outbox to the device
│   ├── heartbeat.go          The node's heartbeats and their answers
│   ├── uplink.go             The device's talk
│   ├── downlink.go           Talks to the device: mesh and headset
│   ├── framequeue.go         FrameQueue (200 ms ring)
│   ├── types.go              Deps, Source, Speaker, messages, errors
│   └── snapshot.go           Counters
│
├── rtp/                  RTP/RTCP transport + jitter buffer
│   ├── session.go            Session, Sender, SSRCFromID, ParseIncoming
│   ├── jitter.go             JitterBuffer (ring buffer + SSRC tracking +
│   │                         EnableNotify)
│   └── transport.go          PacketWriter, PacketReader, SwappableSender
│                             (lock-free + SwapAndDeferClose),
│                             SwappableReceiver, SwapCloseGrace
│
├── linkwatch/            Mesh link watcher (leaf; atomics, no lock)
│   └── watcher.go            Watcher (Unknown/Connected/Isolated state
│                             machine), IsolatedNow (PTT predicate,
│                             fails open), Step, Run (2 s tick), outage
│                             clock on monotonic time, restored-cue
│                             deferral + 30 s drop, Snapshot
│
├── talkgroup/            Talk group event vocabulary + registry (F1, leaf)
│   ├── event.go              Source (RPC/GPIO/Init), Kind
│   │                         (Selected/Direction), Event
│   └── registry.go           Registry (BLOS listener pattern:
│                             snapshot-under-lock, fire-unlocked,
│                             per-listener recover, drop accounting)
│
└── webaudio/             Browser audio bridge (web control source only)
    └── bridge.go             Bridge, NewBridge, SendFn, InjectTxFrame,
                              PushRxFrame, RxFrames
```

The dependency direction is strict: every sub-package is a leaf or imports
only sibling sub-packages, never the parent `comms` package. The parent
imports all sub-packages and supplies callbacks (`audio.SendFn`,
`webaudio.SendFn`, `roipBackend.SetTap`, …) so each sub-package stays
ignorant of `*PortChannel` and the rest of the parent runtime types.

---

## 2. Component Overview

```
                       ┌──────────────────────────────┐
                       │         CommsManager         │
                       │   Enable() / Disable()       │
                       └──────────────┬───────────────┘
                                      │ owns lifetime
                                      ▼
  ┌─────────────────────────────────────────────────────────────────────┐
  │                            CommsConfig                              │
  │  (immutable: iface, McastPorts, control source, ROIP, latencies…) │
  └──────────────────────────────┬──────────────────────────────────────┘
                                 │ Start() builds runtime
                                 ▼
  ┌─────────────────────────────────────────────────────────────────────┐
  │                           CommsRuntime                              │
  │                                                                     │
  │   Encoder / Decoder (codec)         BroadcastStream                 │
  │                                     (device.AudioStream =           │
  │                                      *audio.BroadcastEncoder        │
  │                                      OR *webaudio.Bridge surrogate) │
  │                                                                     │
  │   Ports []*PortChannel              WebBridge   *webaudio.Bridge    │
  │   ┌─────────────────────────┐       WebEvtSrc  *control.WebEvent…   │
  │   │ PortChannel [0]         │       BroadcastTap (atomic ptr        │
  │   │   Sender  / RTCPSend    │                    chan []float32)    │
  │   │   Receiver              │       Broadcasting   (atomic.Bool)    │
  │   │   RTPSess (rtp.Session) │       RemoteRxActive (atomic.Bool)    │
  │   │   Jitter                │       FECAdapter *FECAdapter          │
  │   │   PlaybackStream        │                                       │
  │   │   PlaybackBuffer (beep) │                                       │
  │   │   RxGate (HalfDuplex)   │                                       │
  │   │   SendEnabled / RecvEn  │                                       │
  │   └─────────────────────────┘                                       │
  │   ┌─────────────────────────┐   ActiveChannel (atomic.Int32)        │
  │   │ PortChannel [1] … [N-1] │   Events    *talkgroup.Registry       │
  │   └─────────────────────────┘   Announcer *announce.Player          │
  │       one per McastPortConfig   GPIOSel   *gpio.Selector            │
  └──────────┬─────────────────────────────────┬────────────────────────┘
             │                                 │
             ▼                                 ▼
       UDP multicast            ┌─────────────────────────────┐
       (per port:               │           Service           │
        RTP+RTCP)                │  Cfg + Rt; published via    │
                                │  SetDefault → Default()     │
                                │  used by HTTP handlers      │
                                └─────────────────────────────┘
```

`CommsConfig` owns the static configuration. `CommsRuntime` owns the live
resources, all behind interfaces so unit tests can inject fakes. The shared
`BroadcastEncoder` captures mic audio once and `sendToAllPorts` fans the
encoded frame out to every send-enabled `PortChannel`. Each `PortChannel`
has its own RTP receive socket, jitter buffer, malgo playback stream,
and `HalfDuplexGate` so multiple talk groups operate independently.

`Service` is the public handle handlers reach for. It is published via
`SetDefault` once `Start` finishes building the runtime, and cleared on
shutdown so handlers can defensively call `Default()` before comms is
enabled. `CommsManager` sits one layer above and owns the start/stop
lifetime — `Enable()` calls `Validate` synchronously, then runs `Start`
in a background goroutine; `Disable()` cancels the context and waits.

The talk group control plane funnels every selection source — the
`SelectTalkGroup` RPC, the web UI, and the Raven's GPIO hardware selector —
through one choke point, `Service.SelectTalkGroup`, which flips the per-port
atomics exclusively (one group RX+TX, all others off) and fires
`rt.Events`, a `talkgroup.Registry`. The voice announcer and the
`StreamTalkGroupEvents` RPC are plain registry consumers. See
[§10](#10-talk-group-control-plane).

`FECAdapter` is a damped control loop that observes the per-port
jitter-buffer gap-run histogram every 2 s and adjusts the Opus
encoder's `packetLossPerc` setting in response to observed channel
loss. It runs as a single goroutine spawned from `Run()` alongside
`halfDuplexDecayLoop`, writes the encoder knob via
`codec.AudioEncoder.SetPacketLossPerc`, and exposes its state via
`FECAdapter.Snapshot`. See §3 for the state machine and §7 for how
the receive pipeline feeds it.

---

## 3. Key Types

### CommsConfig

The single struct callers populate. Treat it as immutable after `Start`.

```
CommsConfig
├── Log                       zerolog.Logger
├── Interrupt                 chan os.Signal
├── Enable                    bool
│
├── Iface                     string                e.g. "br-ahwlan"
├── McastPorts                []McastPortConfig     one entry per talk group
├── RtpID                     string                → SSRC seed
│
├── ControlSource             string  "openvlm" | "roip" | "web" | "nanoptt" |
│                                     "none" | "bs22" | "bluealsa_xevent"
│
├── BluetoothInputDevice      string                audio device spec
├── BluetoothOutputDevice     string
├── BluetoothAudioDeviceHint  string                fallback for both above
│
├── EnableNanoPTT             bool
├── NanoPTTDevicePath         string                evdev glob
├── NanoPTTDeviceName         string                evdev device name
├── CommKey                   string                "any" or decimal EV_KEY
│
├── ROIPCOSGPIOMask           byte                  IR1 bit selecting COS
├── ROIPVOXThreshold          float32               RMS energy threshold
├── ROIPVOXHoldTime           time.Duration         silence → PTTUp
├── ROIPMaxTXDuration         time.Duration         max single TX
├── ROIPInputDevice           string
│
├── HalfDuplexThreshold       time.Duration         per-port RxGate window
├── PlaybackLatencyMs         int                   malgo playback period hint (ms)
├── CaptureLatencyMs          int                   malgo capture period hint (ms)
├── EncoderComplexity         int                   1..10; defaults to 10
├── PttStartDelayMs           int                   mic warmup floor; the
│                                                   actual settle is
│                                                   max(this, playback
│                                                   output latency +
│                                                   beep + margin) so
│                                                   the start tone
│                                                   cannot leak via
│                                                   speaker→mic coupling
├── MicGain                   float32               int16 gain w/ clipping
│
├── GPIOSelectorEnable        bool                  comms.gpioSelector.enable
│                                                   (honored on Raven only)
│
├── RoapiEnable               bool                  the setting; roapiActive()
│                                                   says whether ROAPI runs
├── RoapiMaxTalk              time.Duration         longest single talk
├── RoapiTalkgroup            int                   to start with, 0 = unset
├── RoapiPrepare              func() error          loads the access token, if
│                                                   devices need one
├── SaveRoapiTalkgroup        func(int) error       once a selection has stood
│                                                   for 3 s, and at stop
│
└── Debug, Loopback, Trace    bool
```

`NewComms(cfg CommsConfig) *CommsConfig` deep-copies `McastPorts` and
returns a pointer ready for `Start`. `applyDefaults` fills empty fields,
expands `BluetoothAudioDeviceHint` into the input/output specs, and
applies ROIP defaults (COS-primary, VOX fallback) once `ControlSource`
has been normalized.

### CommsRuntime

All exported fields. Lifetime is one `Start()` call.

```
CommsRuntime
├── Encoder           codec.AudioEncoder
├── Decoder           codec.AudioDecoder
│
├── BroadcastStream   device.AudioStream         *audio.BroadcastEncoder
│
├── WebBridge         *webaudio.Bridge           non-nil only in web mode
├── WebEvtSrc         *control.WebEventSource    non-nil only in web mode
│
├── BroadcastTap      atomic.Pointer[chan []float32]   ROIP VOX tap
│
├── LocalIP           atomic.Pointer[string]     atomically swappable
│
├── Ports             []*PortChannel             one per McastPortConfig
│
├── BeepBufferStart   []int16                    1000 Hz, frame-sized
├── BeepBufferStop    []int16                    600 Hz, frame-sized
│
├── Broadcasting      atomic.Bool                TX state
├── RemoteRxActive    atomic.Bool                cached half-duplex flag
│
├── ActiveChannel     atomic.Int32               1-based active talk group;
│                                                0 until selected/seeded
├── Events            *talkgroup.Registry        selection/direction event
│                                                fan-out (nil-safe Notify)
├── Announcer         *announce.Player           nil in web mode / decode
│                                                failure / minimal tests
├── GPIOSel           *gpio.Selector             nil off-Raven / disabled /
│                                                open failure
├── Roapi             *roapi.Engine              nil unless ROAPI is active
├── radio             *radioPath (private)       audio to and from the radio
│                                                device; nil with Roapi
├── txMu, txHolder    (private)                  who holds the transmission,
│                                                see §6
└── selectMu          sync.Mutex (private)       serializes SelectTalkGroup's
                                                 multi-port flip; never taken
                                                 on frame paths
```

`BroadcastTap` is a lock-free atomic pointer the ROIP control source
publishes when it begins VOX monitoring. `audio.BroadcastEncoder` reads
it on every capture callback and, when set, copies the frame into a
pooled `[]float32` and non-blockingly sends it to the tap channel. Other
control sources never enter that branch.

`BeepBufferStart` / `BeepBufferStop` are int16-native — the malgo
playback callback drains them with `copy(out, beep)` directly, no
float32 conversion.

`RemoteRxActive` is a cache populated by `MarkRemoteRx` (called from
every receive loop on a successful RTP parse) and cleared by
`halfDuplexDecayLoop` once every send-enabled port's `RxGate.Active()`
returns false. The PTT TX path reads it via `isReceivingRemote(rt)` in
O(1) without walking ports.

### PortChannel

One per `McastPortConfig` entry. Built by `buildSinglePortChannel`.

```
PortChannel
├── cfg              McastPortConfig            (private)
│
├── Sender           *rtp.SwappableSender       wraps DialUDP → mcast:port
├── RTCPSend         *rtp.SwappableSender       wraps DialUDP → mcast:port+1
├── Receiver         *rtp.SwappableReceiver     wraps ListenUDP(0.0.0.0:port)
├── RTPSess          rtp.Sender                 *rtp.Session in production
│
├── Jitter           *rtp.JitterBuffer
├── PlaybackStream   device.AudioStream         per-port malgo playback stream
├── PlaybackBuffer   chan []int16               TX-beep side channel
│
├── RxGate           control.HalfDuplexGate     embedded by value
├── ConsecutivePLC   int                        owned by playback callback
├── PlaybackUnderruns atomic.Int64
│
├── SendEnabled      atomic.Bool                runtime toggle
└── ReceiveEnabled   atomic.Bool                runtime toggle
```

`MarkRemoteRx(rt)` is the canonical "remote packet arrived" call: it
stamps `RxGate` and, when this port is currently send-enabled, primes
`rt.RemoteRxActive` so the next PTT attempt sees a busy channel without
waiting for the next decay tick.

A muted port never reaches `MarkRemoteRx`. `receiveLoop` instead stamps
the port's `mutedRxAt` when the discarded datagram looks like RTP (length
and version only, no parse). The link check reads the newest of `RxGate`
and `mutedRxAt` across ports, so peer audio on a muted talk group still
counts as a connection without making the channel busy.

`closePartial()` is the safe rollback path used by both the
`buildSinglePortChannel` defer and the bulk cleanup in `buildNetwork`
when a later port fails. It is nil-receiver-safe and tolerates any
combination of unset fields.

`SendEnabled` / `ReceiveEnabled` start from
`McastPortConfig.InitSendEnabled` / `InitReceiveEnabled` (falling back
to `Send` / `Receive` when those are nil); only port 0 is active on
first startup so `EnableTalkGroupSend` / `EnableTalkGroupReceive` can
activate any port at runtime without restarting goroutines or sockets.

### Service

The public handle the HTTP/RPC layer reaches for.

```go
type Service struct {
    Cfg *CommsConfig
    Rt  *CommsRuntime
}

func Default() *Service          // most-recently-published instance
func SetDefault(svc *Service)    // Start publishes; shutdown clears
```

Methods all tolerate a nil receiver and a nil `Service.Rt`:

- `SelectTalkGroup(channel int, src talkgroup.Source) error` — the exclusive
  selection choke point; see [§10](#10-talk-group-control-plane).
- `ActiveTalkGroup() int` — 1-based active group, 0 when unset/not running.
- `Events() *talkgroup.Registry` — the event registry (nil when down).
- `ActiveMulticastAddr()` — first port's address.
- `ActiveMulticastPort()` — the **active** group's port, falling back to
  the first configured port before any selection (this made the status
  RPC's `ActiveTalkgroup` truthful for the first time).
- `EnableTalkGroupSend(idx, bool)` / `EnableTalkGroupReceive(idx, bool)` —
  toggle one direction on one port; emit a `KindDirection` event when the
  stored value actually changed.
- `TalkGroupStates() ([]McastPortState, error)` — snapshot of every port.
- `WebEventSource() *control.WebEventSource` — non-nil only in web mode.
- `WebAudioBridge() *webaudio.Bridge` — non-nil only in web mode.

> **Public API delta from the refactor**: `Service.WebAudioBridge()`
> returns `*webaudio.Bridge`. The old return type was a parent-package
> `*comms.WebAudioBridge` that no longer exists. The single internal
> handler that calls it uses Go's type inference and compiles unchanged.

### CommsManager

Owns the start/stop lifecycle.

```go
type CommsManager struct { … }

func NewCommsManager(cfg *config.Config, logger zerolog.Logger, mixer *alsa.Volume) *CommsManager
func (m *CommsManager) Enable() error  // synchronous Validate; bg Start
func (m *CommsManager) Disable()       // cancels ctx and waits
func (m *CommsManager) IsRunning() bool
func (m *CommsManager) State() State // off, on (also in a restart) or failed; never waits
```

`Enable()` calls `cfg.Validate()` on the same goroutine so an unknown
`ControlSource` surfaces as an immediate error to the caller; only after
`Validate` passes does it spawn the background `Start` goroutine. The
manager is constructed unconditionally at process startup so the HTTP
handler can call `IsRunning()` even when comms is disabled.

### FECAdapter

Damped control loop over the Opus encoder's `packetLossPerc` knob.
Implemented in `fec_adapter.go`. One instance per `CommsRuntime`,
constructed inside `Start()` after the encoder and ports are built,
stored as `CommsRuntime.FECAdapter`, and run as a single goroutine
spawned from `Run()` alongside `halfDuplexDecayLoop`.

```go
type FECAdapter struct {
    log     zerolog.Logger
    encoder codec.AudioEncoder
    rt      *CommsRuntime
    floor   int              // operator-configured lower bound
    now     func() time.Time // injected for tests

    mu             sync.Mutex
    lossEWMA       float64
    currentLevel   int
    upgradeTicks   int
    downgradeTicks int
    silentTicks    int
    prev           []fecPortState // per-port counter memory

    // Atomic mirrors for lock-free Snapshot reads.
    snapLevel       atomic.Int32
    snapLossEWMA    atomic.Uint64 // math.Float64bits
    snapLastChange  atomic.Int64  // unix nanos
    snapTransitions atomic.Int64
    snapWriteErrors atomic.Int64
}
```

**Inputs** (read every 2 s from every `ReceiveEnabled` port):
`PortChannel.RxPushed` and the six `JitterBuffer.GapRuns{1, 2to5,
6to10, 11to20, 21to50, Over50}` atomic counters. The adapter
computes deltas against its own `prev` slice, estimates missing
frames by weighting each bucket by its midpoint (1, 3, 8, 15, 35,
75), derives a raw loss ratio, and updates an EWMA with α = 0.2.

**Output**: `codec.AudioEncoder.SetPacketLossPerc(level)`. The knob
moves through three hardcoded levels — 20, 30, 40 — clamped at or
above `floor`. The state machine uses asymmetric dwell (fast
upgrades, slow downgrades) and hysteresis bands to prevent
flapping:

```
   level=floor ── loss_ewma > 0.08 for ≥ 4s ──► level=30
       ▲                                          │
       │                 loss_ewma < 0.03 for ≥ 30s│
       │◄─────────────────────────────────────────┘
                                │
                                │ loss_ewma > 0.20 for ≥ 4s
                                ▼
                            level=40
                                │
                                │ loss_ewma < 0.10 for ≥ 30s
                                ▼
                            level=30
```

**Concurrency**: all mutable state is under `a.mu`. The `Snapshot`
path reads four atomic mirrors written at the end of every
`tick()` so snapshot callers never contend on the tick lock.
`Run` terminates on `ctx.Done()` and is safe to cancel from any
goroutine. See `fec_adapter_test.go` for the full state-machine
coverage matrix and the race-safety tests.

**Rationale for sender-side inference**: the adapter uses this
node's own RX loss as a proxy for its TX loss to peers. On
omnidirectional mesh links that assumption holds because link
quality is effectively reciprocal. See the Round 7 plan file in
`.claude/plans/` for the full analysis and the reasons we did not
implement RTCP RR ingestion.

### rtp.Session

Wraps a pion `Packetizer` and an interceptor chain. One session represents
one local SSRC (the node running this software). The RTCP path is one-way
outbound — `report.SenderInterceptor` fires every 5 s and writes Sender
Reports to a dedicated RTCP UDP socket. Inbound RTCP is not processed.

```
rtp.Session
├── log         zerolog.Logger
├── packetizer  pionrtp.Packetizer
├── rtpWriter   interceptor.RTPWriter
├── intercept   interceptor.Interceptor
└── ssrc        uint32
```

Concurrency: `Session.Send` is single-writer per session — each
`PortChannel` owns one session. Without ROAPI the only caller is the
`audio.BroadcastEncoder.encodeLoop` goroutine via `sendToAllPorts`. With
ROAPI the engine's goroutine is a second one (`sendDeviceFrame`), and
`rt.txMu` keeps the two apart: `headsetGate` takes it around each frame of
the encode loop. The shared `rt.Encoder` is protected the same way. Adding
another caller of `Send` without that lock is a bug; the invariant is
enforced by code review.

---

## 4. Startup Sequence

`Start()` runs sequentially in the caller's goroutine so failures surface
with a clear error and the deferred cleanup is straightforward.

```
Start(ctx)
  │
  ├─ 1. Guard:  !Enable → log and return nil
  │
  ├─ 2. applyDefaults()
  │       fills McastPorts from config.GetMulticastTalkGroups,
  │       expands BluetoothAudioDeviceHint, applies ROIP defaults
  │
  ├─ 3. cfg.prepareRoapi()
  │       ROAPI active → RoapiPrepare (access token, if devices need one;
  │                                    an error is logged)
  │       turned on but not available → one Warn
  │
  ├─ 3a. control.DetectAndSetALSACard(cfg.Log)        (openvlm/roip only;
  │       walks /sys via device.DiscoverCM108 →          skipped while
  │       ALSA_CARD, falls back to                       ROAPI is active)
  │       /proc/asound/card*/usbid scan
  │
  ├─ 4. Set log level (Trace → TraceLevel; Debug → DebugLevel)
  │       cfg.logInputDeviceList()                    (Debug, non-web)
  │
  ├─ 5. cfg.buildCodec()
  │       codec.NewOpusEncoder(48 kHz, mono, 32 kbps,
  │                            EncoderComplexity, packetLossPerc=20)
  │       codec.NewOpusDecoder(48 kHz, mono)
  │
  ├─ 6. Allocate beep buffers (int16-native)
  │       []int16 of audiopool.FrameSize each
  │       amplitude 0.2 * 32767 ≈ 6553
  │       beepStart: 1000 Hz; beepStop: 600 Hz
  │
  ├─ 7. cfg.buildNetwork()
  │       device.IfaceIPv4(Iface) → localIP, *net.Interface
  │       ssrc = rtp.SSRCFromID(RtpID || localIP)
  │       for each McastPortConfig:
  │         buildSinglePortChannel(mpc, localIP, ifi, ssrc)
  │           ├─ if Send:    DialUDP → Sender, RTCP +1, rtp.NewSession
  │           ├─ if Receive: ListenConfig (SO_REUSEPORT) →
  │           │              SetReadBuffer(1 MiB) → JoinMulticastGroup →
  │           │              NewJitterBuffer, PlaybackBuffer (depth 4,
  │           │              assigned here and never again)
  │           └─ on any error: pc.closePartial(), unwind
  │
  ├─ 8. Assemble CommsRuntime { Encoder, Decoder, Ports,
  │       BeepBufferStart, BeepBufferStop }; rt.LocalIP.Store(&localIP)
  │
  ├─ 8a. rt.FECAdapter = NewFECAdapter(rt, enc, cfg.PacketLossPerc, …)
  │       constructed after ports are populated so the adapter's
  │       prev slice is sized to len(rt.Ports). The constructor
  │       makes an initial SetPacketLossPerc(floor) call to scrub
  │       any stale value from a previous enable cycle.
  │
  ├─ 8b. cfg.startLinkWatch(rt)
  │       builds rt.Link = linkwatch.New(...) from cfg.LinkProbe; leaves
  │       it nil when no probe is wired (PTT and cues unchanged). Must
  │       run BEFORE SetDefault so RPC handlers and the bridge poll never
  │       see rt.Link written. Safe ahead of initAudioIO/startAnnouncer:
  │       OnRestored resolves rt.Announcer / rt.WebBridge when it fires,
  │       and both are set before Run starts the watcher goroutine.
  │
  ├─ 8c. cfg.setUpRoapi(rt)                           (ROAPI active only)
  │       second jitter buffer and decoder per port, rt.radio, rt.Roapi;
  │       restoreTalkgroup turns on the saved group and no other
  │
  ├─ 8d. cfg.seedActiveChannel(rt)
  │       derives the boot-time active group from the seeded per-port
  │       toggles (first port with both directions on), stores
  │       rt.ActiveChannel, and emits one KindSelected event tagged
  │       SourceInit — which the announcer ignores, so boot is silent
  │
  ├─ 8e. cfg.saveSelections(rt)                       (ROAPI active only)
  │       listener + one goroutine that writes comms.roapi.talkgroup; it ends
  │       at the end of Start, after SetDefault(nil)
  │
  ├─ 9. SetDefault(&Service{Cfg: cfg, Rt: rt})
  │       publishes the live instance for HTTP handlers
  │
  │     Steps 10 and 11 are skipped while ROAPI is active with a headset
  │     (headsetOptional): runHeadset does both, again and again.
  │
  ├─10. cfg.buildEventSource(rt)
  │       factory := controlLookup(ControlSource)     (control.Lookup)
  │       deps   := cfg.buildControlDeps(rt)          (per-backend payload)
  │       return factory(deps)                        // *control.X
  │
  ├─11. rt.audioCleanup = cfg.initAudioIO(ctx, rt)
  │       web → rt.WebBridge = webaudio.NewBridge(cfg.Log,
  │                func(p []byte) { cfg.sendToAllPorts(rt, p) })
  │       none → nothing
  │       else → retries cfg.startHardwareAudio(rt) up to
  │              audioInitAttempts times:
  │              builds audio.Init{Deps: …}, []audio.PortSlot (reusing
  │              each port's PlaybackBuffer, drained), calls
  │              audioInit.StartHardware(slots) →
  │                malgo.InitContext (ALSA probe log lines suppressed
  │                  via an in-handler string filter) +
  │                Init.BuildAudio (per-port playback + broadcast capture) +
  │                stream Start; returns cleanup func
  │              rt.BroadcastStream = broadcast
  │              defer cleanup()
  │
  ├─11a. cfg.startAnnouncer(ctx, rt)
  │       must run after initAudioIO: needs the per-port playback
  │       streams. Skipped with web and none. Decodes
  │       the embedded clips (announce.New), stores rt.Announcer,
  │       spawns player.Run(ctx), registers the KindSelected →
  │       Announce listener (SourceInit excluded). Best-effort:
  │       decode failure logs and disables announcements.
  │
  ├─11b. cfg.startGPIOSelector(ctx, svc)
  │       Raven-only (board.GPIOSelectorSupported) and honors
  │       GPIOSelectorEnable. Opens the selector lines, stores
  │       rt.GPIOSel, spawns svc.forwardSelections(events, log).
  │       Best-effort: open failure logs and degrades — RPC and
  │       web selection keep working.
  │
  └─12. cfg.Run(ctx, rt, src)   ← blocks until ctx canceled
```

Steps 8d and 8e come before SetDefault, so that no selection by a caller is
overwritten by the first group or missed by the saver.

Steps 7 and 8b sit ahead of SetDefault on purpose: the per-port
`PlaybackBuffer` and `rt.Link` are written once there and never again, so
readers need no synchronization. Hardware init, at startup and on in-run
recovery, reuses the same buffers.

The SetDefault call sits at step 9, before the event source is built, so
RPC handlers that race the start (e.g. an HTTP request hitting in the
window between Enable and Run) can still observe the live `Service` and
either succeed against the now-running ports or fail cleanly via the
nil-Rt branch.

---

## 5. Goroutine Topology

Once `Start` reaches step 12 the following goroutines are live:

```
  main goroutine
  └── Start() → Run()
        │
        ├── for each Receive-capable PortChannel:
        │     go cfg.receiveLoop(ctx, pc, rt)
        │           └── web mode only:
        │                 go cfg.webPlayoutLoop(ctx, pc.Jitter, rt)
        │
        ├── go cfg.halfDuplexDecayLoop(ctx, rt)
        │
        ├── go rt.FECAdapter.Run(ctx)
        │     └── 2 s ticker. Reads every ReceiveEnabled port's
        │         RxPushed + jitter.GapRuns_* atomics, updates an
        │         EWMA loss estimate, applies the state machine,
        │         and writes rt.Encoder.SetPacketLossPerc on a
        │         transition. Exits on ctx.Done.
        │
        ├── go rt.Link.Run(ctx)                (only when rt.Link != nil)
        │     └── 2 s ticker. Step() samples the neighbor probe,
        │         advances the Unknown/Connected/Isolated machine, and
        │         flushes a pending restored cue once Busy() is false
        │         (dropped after 30 s). OnRestored plays CueLinkRestored
        │         via playCue, or is left to the bridge in web mode.
        │         Exits on ctx.Done.
        │
        ├── go rt.Roapi.Run(ctx)               (only while ROAPI is active)
        │     └── the engine, see §14. Run waits for it before it returns.
        │
        └── for ev := range src.Events(ctx):
              PTTDown   → beginTransmission(rt)
              PTTUp     → endTransmission(rt)
              PTTToggle → toggle by current Broadcasting state
            While ROAPI is active with a headset, runHeadset is this loop.

  [announce.Player, spawned by startAnnouncer — hardware audio mode only]
  └── player.Run(ctx) — waits on the depth-1 latest-wins request slot;
      while a clip plays, a 20 ms ticker feeds one pre-decoded frame per
      tick into queueLocalAudioFrame. Ticker exists only mid-clip, so an
      idle announcer costs nothing. Exits on ctx.Done.

  [gpio.Selector, spawned by startGPIOSelector — Raven only]
  ├── watch goroutine — blocks on kernel edge wakeups, re-reads all five
  │   lines per edge, emits 1-based channels (latest-wins, depth 1).
  │   Closes the events channel on ctx.Done or after readErrorBreaker
  │   consecutive read failures.
  └── forwardSelections goroutine — ranges the events channel (already
      latest-wins on the producer side) and calls svc.SelectTalkGroup;
      the first emission is tagged SourceInit (silent boot-position
      adopt), the rest SourceGPIO. Exits when the events channel closes.

  [audio.BroadcastEncoder, spawned by NewBroadcastEncoder]
  └── encodeLoop goroutine — drains encCh, applies gain, EncodeS16,
      deps.Send(buf[:n])  →  cfg.sendToAllPorts → walks rt.Ports

  [rtp.Session-internal, started by interceptor chain]
  └── per session: report.SenderInterceptor RTCP SR timer (5 s)

  [control.*Source-internal, started by Events(ctx)]
  └── one of:
        OpenVLMSource   — blocks on hid.Device.Read
        ROIPSource      — HID poll + VOX state machine
        NanoPTTSource   — blocks on evdev.Device.ReadOne
        WebEventSource  — closes channel on ctx.Done
        idleSource      — no goroutine; closes channel on ctx.Done

  [malgo-internal, managed by the miniaudio audio thread]
  ├── per port: playback callback  (int16) — drains PlaybackBuffer beep
  │             then calls playoutOneFrame(pc, rt, pc.Jitter, out)
  └── one shared: broadcast capture callback (int16) — non-blocking
                  hand-off into BroadcastEncoder.encCh
```

Context cancellation drives every Go goroutine to return.
`SwappableReceiver.Close()` (called from the parent's deferred cleanup
via `pc.closePartial`) unblocks any in-flight `ReadFromUDP` so the
receive loop can exit. malgo streams are stopped/closed by the
`cleanup` returned from `audio.Init.StartHardware`. The pion interceptor
chain is shut down by `rtp.Session.Close` (called from `closePartial`).

---

## 6. Transmission Path

Capture is split across two stages decoupled by a bounded channel inside
`audio.BroadcastEncoder`:

1. **malgo capture callback** runs every 20 ms on the miniaudio audio
   thread (not a Go goroutine). It does no cgo work, no Opus encoding,
   no UDP I/O. Its only jobs are: optional VOX tap, copy the captured
   `[]int16` frame into a pooled slice, and non-blockingly enqueue it.
2. **encodeLoop goroutine** drains the channel and runs gain → Opus
   `EncodeS16` → `sendToAllPorts`. This stage has its own scheduling
   slack absorbed by the channel, so encoder spikes / GC pauses / UDP
   backpressure cannot starve the audio thread and cause ADC overruns.

```
malgo capture callback (audio thread, every 20 ms for as long as the capture
                        device runs)
  │
  │  in []int16  (frameSize = audiopool.FrameSize = 960)
  ▼
  optional VOX tap (deps.Tap is non-nil and *Tap is non-nil):
    fp := audiopool.Float32Pool.Get()
    convert int16 → float32 (÷ 32768)
    select { case *tapPtr <- fp: | default: audiopool.ReturnFloat32(fp) }
  │
  ▼
  framesCaptured.Add(1)                      ← counted with the gate closed, too
  │
  ▼
  TX gate (txEnabled) closed?  → return
  │
  ▼
  fp := audiopool.Int16Pool.Get(); copy(*fp, in)
  │
  ▼
  select {
    case encCh <- fp:                       ← non-blocking
    default: framesDropped.Add(1)            ← consumer >200 ms behind
             audiopool.Int16Pool.Put(fp)
  }
  return  — audio callback exits.

──── goroutine boundary (encCh, cap = broadcastEncoderChanDepth = 10) ───

encodeLoop goroutine
  │
  ▼
  for fp := range encCh:
    deps.Gate (ROAPI with a headset only): Acquire for this frame, Release
      after it; refused → drop
    │
    ▼
    apply MicGain in integer Q8, soft-knee limited
    │
    ▼
    deps.OnFrame(pcm) (ROAPI with a headset only): copy for the radio device
    │
    ▼
    bufPtr := audiopool.EncBufPool.Get()    (defer Put)
    n, err := deps.Encoder.EncodeS16(pcm, *bufPtr)
      err  → encodeErrors.Add(1); Debug log; drop
      ok   → framesEncoded.Add(1)
    │
    ▼
    deps.Send(buf[:n])  →  cfg.sendToAllPorts(rt, payload)
      for _, pc := range rt.Ports:
        if !pc.SendEnabled.Load() || pc.RTPSess == nil { continue }
        pc.RTPSess.Send(payload)
          │
          ├─ pion Packetizer → adds RTP header (V=2, PT=111, seq++,
          │   ts += FrameSamples=960, SSRC)
          └─ rtpWriter.Write(header, payload, nil) → interceptor chain →
             baseRTPWriter → SwappableSender.Write → UDP socket
```

`BroadcastEncoder.Stop()` logs cumulative per-cycle counters at Debug
level: `captured`, `encoded`, `dropped`, `encode_errors`. See
[README.md](README.md#per-cycle-cycle-stats) for the diagnostic decision
tree those values drive.

### SSRC derivation

```
RtpID set?  ──yes──► rtp.SSRCFromID(RtpID)
     │
     no
     ▼
hostname?   ──yes──► RtpID = hostname (in applyDefaults), then SSRCFromID
     │
     no
     ▼
fallback ──────────► rtp.SSRCFromID(localIP)
```

`rtp.SSRCFromID` is FNV-1a 32-bit.

### Who holds the transmission

`rt.txHolder` is `talkerNobody`, `talkerHeadset` (whatever the control source
stands for) or `talkerDevice` (the radio device, §14). `claimTx(t)` and
`releaseTx(t)` in [talker.go](talker.go) are the only writers of it and of
`rt.Broadcasting`, both under `rt.txMu`. The first to claim keeps it until it
releases, and neither can end the other's transmission. Audio callbacks read the
holder with `transmitting()` and never take the lock.

### beginTransmission state machine

```
PTTDown / (PTTToggle when not broadcasting)
  │
  ▼
[atomic] rt.Broadcasting.Load() == true ?  → log "already broadcasting"; return
  │
  ▼
isReceivingRemote(rt)?  → log "channel busy"; return  ← half-duplex
  │
  ▼
hardware && linkSettings().NoPeersBlock && !rt.hasDevice()
         && rt.Link.IsolatedNow()?
  │        (web mode is decided by the SendPTTEvent handler instead)
  ├─ yes → rt.Link.NotePTTBlocked(); log "PTT refused"
  │        playCue(CueNoPeers) ("Denied", no settle wait)
  │        return — Broadcasting stays false, TX gate never opens, so
  │        the matching PTTUp is a silent no-op
  └─ no  → continue                        ← fails open (nil watcher,
  │                                           probe error, recent RTP)
  ▼
rt.claimTx(talkerHeadset)?                   ← sets Broadcasting
  ├─ no  → log "the radio device has just started to transmit"; return
  │
  ▼
rt.WebBridge != nil?  → log "Begin web transmission"; return
  │                     (browser owns audio I/O in web mode)
  ▼
rt.Announcer.Cancel()                        ← nil-safe; stops a cue or talk
  │                                           group clip so it cannot
  │                                           overlap the beep or reach the
  │                                           mic (not on the refusal path)
  ▼
drainPlaybackBuffer(rt); with ROAPI, drop what waits to play of the
  │                      device's last talk
  ▼
queueBeep(rt, rt.BeepBufferStart)            ← into one port: a running
  │                                           stream, else one that it wakes
  │
  ▼
sleep cfg.transmitSettleWait(rt)             ← max(pttStartDelay,
                                                rt.PlaybackOutputLatency
                                                + 20 ms beep + 20 ms
                                                margin); holds mic
                                                closed until beep has
                                                cleared the speaker
  │
  ▼
rt.Broadcast() == nil?  → log Error; releaseTx; return
  │
  ▼
transmissionAllowed() == false ?  → stop quietly; return
  │                                 (changed while the tone settled)
  ▼
bs.SetTxEnabled(true)                        ← "TX gate opened"
```

### endTransmission state machine

```
PTTUp / (PTTToggle when broadcasting)
  │
  ▼
[atomic] rt.Broadcasting.Load() == false ?  → log "already idle"; return
  │
  ▼
rt.headsetMayEnd() == false ?  → log "the radio device is transmitting"; return
  │
  ▼
rt.WebBridge != nil?  → releaseTx; log "End web transmission"; return
  │
  ▼
bs.SetTxEnabled(false)                       (capture keeps running)
  │
  ▼
rt.Announcer.Cancel(); drainPlaybackBuffer(rt)
  │
  ▼
queueBeep(rt, rt.BeepBufferStop)             ← stop tone, into one port
  │
  ▼
rt.releaseTx(talkerHeadset)                  ← clears Broadcasting
```

---

## 7. Receive Path

Each receive-capable `PortChannel` owns its own `receiveLoop` goroutine.
A `halfDuplexDecayLoop` runs alongside them and clears
`rt.RemoteRxActive` when no port is within its half-duplex window.
Playout is driven by the per-port malgo playback callback (one Go-side
loop per port is unnecessary because the audio hardware clock drives the
consumer side).

The RX pipeline also feeds a closed-loop feedback path into the TX
encoder: `FECAdapter.Run` wakes every 2 s, reads the per-port
`PortChannel.RxPushed` and `JitterBuffer.GapRuns_*` atomic counters,
and writes the Opus encoder's `packetLossPerc` knob in response to
observed channel loss. See §3 for the state machine and
`docs/instrumentation-snapshot.md` for the `comms.fec_adapter`
snapshot field semantics.

```
cfg.receiveLoop(ctx, pc, rt)            (one per receive-capable port)
  │
  │  buf [1500]byte                     ← per-loop, reused across iterations
  │  cachedLocalIPStr / cachedLocalIP   ← parsed only when LocalIP changes
  │
  ▼
  pc.Jitter == nil ? allocate one (test self-sufficiency)
  │
  ▼
  rt.WebBridge != nil ?
    yes → go cfg.webPlayoutLoop(ctx, pc.Jitter, rt)
  │
  ▼
  for {
      select { case <-ctx.Done(): return; default: }
      n, src, err := pc.Receiver.ReadFromUDP(buf)
      err != nil ?
        ctx.Done       → return
        net.ErrClosed  → log Debug "recv socket swapped"; jitter.Reset()
        otherwise      → log Error; continue
      │
      ▼
      refresh cachedLocalIP if rt.LocalIP changed
      │
      ▼
      loopback drop:
        !cfg.Loopback && (src.IsLoopback || src.IP.Equal(cachedLocalIP))
        → continue
      │
      ▼
      pkt, err := rtp.ParseIncoming(buf[:n])
        err → log Debug "dropping non-RTP datagram"; continue
      │
      ▼
      [trace] log src/seq/ts/ssrc/payload_bytes
      │
      ▼
      !pc.ReceiveEnabled.Load() ? continue   ← runtime mute
      │
      ▼
      pc.MarkRemoteRx(rt)                    ← stamps RxGate, primes
                                                 RemoteRxActive cache
      │
      ▼
      jitter.PushWithSSRC(pkt.SSRC, pkt.SequenceNumber, pkt.Payload,
        func(oldSSRC, newSSRC uint32) {
          log "RTP SSRC changed; jitter buffer reset"
        })
        false → if Overflows mod 50 == 0, log Warn "jitter overflow"
  }
```

While ROAPI is active the port has a second buffer, `pc.radioJitter`, for the
radio device. The loop fills only the buffers that someone reads
(`rt.buffersRead`): `pc.Jitter` while there is a headset, `radioJitter` while a
device is connected.

### playoutOneFrame (called from per-port malgo playback callback)

The playback callback runs every audio period (~20 ms) per port. It is
the consumer of decoded PCM and is single-threaded with respect to its
own `pc.ConsecutivePLC` field — the production callback and tests must
not invoke `playoutOneFrame` concurrently for the same port.

```
playoutOneFrame(pc, rt, jitter, out []int16)
  │
  ├─ rt.radio != nil ?              (ROAPI active; replaces the next two)
  │     rt.playRadio(pc, jitter, out) true → return
  │       plays the radio device's voice on one port, or silence; see §14
  │
  ├─ cfg.isBroadcasting(rt) && pc.SendEnabled.Load() ?
  │     → zeroInt16(out); return    (half-duplex local echo silence)
  │
  ├─ !pc.ReceiveEnabled.Load() ?    → zeroInt16(out); return
  ├─ jitter == nil ?                → zeroInt16(out); return
  │
  ├─ payload, conceal := jitter.PopOrConceal(concealRecentWindow=200ms)
  │
  ├─ payload != nil:
  │     n, err := rt.Decoder.DecodeS16(payload, out)
  │     jitter.ReleasePayload(payload)        ← MUST release back to pool
  │     err → DecodeS16(nil, out) PLC fallback
  │            err again → zeroInt16(out); PlaybackUnderruns++; return
  │     n < len(out) → zero-fill remainder
  │     pc.ConsecutivePLC = 0; return
  │
  ├─ conceal:
  │     pc.ConsecutivePLC++
  │     if pc.ConsecutivePLC <= maxConsecutivePLC=10:
  │         DecodeS16(nil, out) PLC; return
  │     else:
  │         zeroInt16(out); return  (sustained loss → clean silence)
  │
  └─ default: zeroInt16(out)         (idle stream / not started)
```

The malgo playback callback drains `pc.PlaybackBuffer` (the beep +
announcement side channel) ahead of falling through to
`playoutOneFrame`, so a TX start/stop tone or an announcement frame
preempts exactly one frame of jitter-buffered audio.

### webPlayoutLoop (web mode only)

Web mode skips the malgo pipeline entirely. The browser drives audio
I/O via RPC streams to/from `webaudio.Bridge`.

```
cfg.webPlayoutLoop(ctx, jitter, rt)
  │
  notify := jitter.EnableNotify()             ← edge-triggered wakeup
  ticker := time.NewTicker(100ms)             ← safety poll
  │
  drain := func() {
    for {
      payload, _ := jitter.PopOrConceal(200ms)
      if payload == nil { return }
      rt.WebBridge.PushRxFrame(webChannel, payload)  // copies internally; webChannel = port's talk group
      jitter.ReleasePayload(payload)
    }
  }
  │
  for {
    select {
    case <-ctx.Done(): return
    case <-notify:     drain()                ← steady-state wakeup
    case <-ticker.C:   drain()                ← safety net only
    }
  }
```

### halfDuplexDecayLoop

```
cfg.halfDuplexDecayLoop(ctx, rt)
  │
  ticker := time.NewTicker(100ms)
  │
  for {
    <-ticker.C
    anyActive := false
    for _, pc := range rt.Ports:
      if !pc.SendEnabled.Load() { continue }
      if pc.RxGate.Active() { anyActive = true; break }
    if !anyActive { rt.RemoteRxActive.Store(false) }
  }
```

The loop only ever **clears** the cache. The set side is `MarkRemoteRx`
in `receiveLoop`, called the moment a packet arrives — so the start of
an incoming stream cannot be missed by a TX attempt that races the next
decay tick.

---

## 8. RTP Jitter Buffer

`internal/comms/rtp/jitter.go` provides a sequence-number-ordered buffer
backed by a fixed-size ring of slots. Allocations on the hot path are
zero (payload buffers come from a `sync.Pool`); SSRC tracking handles
talker rotations cleanly.

### Internal state

```
JitterBuffer
├── slots         [MaxDepth=24]jitterSlot     fixed-size ring
├── count         int                         live slot count
├── prebuffer     int                         min frames before playout
├── maxDepth      int                         drop threshold
├── expected      uint16                      next sequence to pop
├── ssrc          uint32                      tracked SSRC; reset on change
├── haveSSRC      bool
├── init, started bool
├── lastPush      time.Time                   for jitterIdleResetThreshold=2s
├── now           func() time.Time            test-injectable clock
├── notifyCh      chan struct{}               EnableNotify() wakeup
├── payloadPool   sync.Pool                   *[MaxOpusPayloadSize=1275]byte
├── Overflows     atomic.Int64                count of full-buffer drops
├── SSRCResets    atomic.Int64
├── IdleResets    atomic.Int64
└── mu            sync.Mutex
```

Slots are indexed by `seq % maxDepth`, eliminating the per-packet map
allocation the original implementation paid. The payload pool is sized
to RFC 6716 §3.2.1 maximum (1275 B) so an Opus frame copy never causes a
heap allocation.

### push semantics

`Push(seq, payload)` is a thin SSRC-less wrapper retained for tests.
Production callers use `PushWithSSRC(ssrc, seq, payload, onChange)`:

```
PushWithSSRC(ssrc, seq, payload, onSSRCChange)
  │
  jb.mu.Lock()
  │
  ├─ haveSSRC && init && ssrc != jb.ssrc:
  │     resetLocked()
  │     SSRCResets.Add(1)
  │     ssrcChanged = true
  │
  ├─ pushLocked(seq, payload):
  │     ├─ idle reset:
  │     │     if init && now-lastPush > 2s:
  │     │       resetLocked(); IdleResets.Add(1)
  │     ├─ !init → expected = seq, init = true
  │     ├─ seqLess(seq, expected) → return false  (stale)
  │     ├─ duplicate slot? → return false
  │     ├─ count >= maxDepth && slot empty → return false
  │     ├─ stale slot at idx → ReleasePayload, count--
  │     ├─ payloadPool.Get → buf := buf[:len(payload)]; copy(buf, payload)
  │     └─ slot.{seq, payload, valid} = …; count++; lastPush = now; → true
  │
  ├─ !ok && count >= maxDepth → Overflows.Add(1)
  ├─ ok                       → ssrc = ssrc; haveSSRC = true
  │
  jb.mu.Unlock()
  │
  ├─ ok && notifyCh != nil → non-blocking signal (coalesced)
  └─ ssrcChanged && onSSRCChange != nil → invoke callback
```

The callback is invoked **after** the lock is released so it cannot
deadlock against `EnableNotify` or any other jitter buffer call.

### Pop / conceal

`PopOrConceal(window)` is the production caller's entry point. It
returns `(payload, false)` for an in-order frame, `(nil, true)` when the
buffer wants the consumer to apply PLC (gap concealment), or `(nil,
false)` for genuine silence (idle stream or below prebuffer). It is a
thin wrapper around `popReadyLocked` + `shouldConcealLocked`.

`PopReady()` — returns the next in-order payload, or `(nil, false,
skippedMissing=true)` when the buffer has filled to half its depth and
is forced to advance past the missing slot.

`AdvancePast()` — discards the slot at `expected` and increments it,
maintaining the invariant of exactly one frame produced per playout
tick when the consumer applied a PLC frame externally.

### Edge-triggered notify

```
ch := jb.EnableNotify()  // returns a chan struct{} with depth 1
```

Each successful push fires a non-blocking signal on `notifyCh`. Coalesced
signals lose no data because the consumer drains every available payload
after each wake. Used by `webPlayoutLoop`; malgo-driven consumers do
not call `EnableNotify` and pay nothing on the push hot path beyond the
nil check.

### Sequence-number wrap

```
seqLess(a, b) = int16(a-b) < 0      // "a < b" in modulo-65536 space
```

---

## 9. Comm Event System

### PTTEvent

```go
type PTTEvent uint8

const (
    PTTDown   PTTEvent = iota  // hold-to-talk press   (openvlm GPIO HIGH, ROIP COS, web Push)
    PTTUp                       // hold-to-talk release (openvlm GPIO LOW,  ROIP silence, web Push)
    PTTToggle                   // press-to-toggle      (nanoptt key press)
)
```

### EventSource

```go
type EventSource interface {
    Events(ctx context.Context) <-chan PTTEvent
}
```

Implementations close the channel when `ctx` is canceled, causing `Run`
to exit its `select` loop cleanly.

### Backends

#### `control.OpenVLMSource` (default)

Reads HID input reports from an OpenVLM USB dongle. GPIO3 (IR1 bit 2)
maps to PTT state: HIGH → `PTTDown`, LOW → `PTTUp`. Unchanged from the
pre-refactor design except for the package move and the addition of a
`device.DiscoverCM108` Debug log on open.

```
opener := control.DefaultHIDOpener         (initializes hidapi + opens VID/PID)
src    := control.NewOpenVLMSource(log)
```

#### `control.ROIPSource` (Radio-over-IP bridge)

Same OpenVLM USB dongle, but operates **without** a manual PTT button —
it bridges an analog handheld radio into the multicast comms network.
Detection strategy:

1. **COS** (Carrier-Operated Squelch): the radio squelch output is
   wired to an OpenVLM GPIO pin. The HID report is polled; `cosGPIOMask`
   selects the IR1 bit. PTTDown on the HIGH→LOW squelch edge, PTTUp on
   LOW→HIGH.
2. **VOX fallback**: if the HID device is unavailable or `cosGPIOMask`
   is 0, an audio energy threshold (`audiopool.RMSEnergy`) is applied
   to the OpenVLM input stream. `ROIPVOXOnsetFrames=3` (60 ms) prevents
   false triggers. During active TX the broadcast tap (`rt.BroadcastTap`)
   feeds float32 frames into a channel so silence can be detected and
   `PTTUp` emitted after `voxHoldTime`.

Half-duplex is enforced throughout via the injected `isReceiving` /
`isBroadcasting` callbacks. `maxTXDuration` caps a single transmission.
The constructor takes primitives + callbacks instead of `*CommsConfig`
so the `control` package never imports the parent.

```go
src := control.NewROIPSource(
    log,
    cosMask, voxThresh, voxHold, maxTX, inputDevice,
    isReceiving, isBroadcasting, setTap, clearTap, nil,
)
```

#### `control.NanoPTTSource` (evdev key)

```
nanoPTTSource.Events(ctx)
  │
  for {
    ev := dev.ReadOne()
    if ev.Type != EV_KEY: continue
    match := pttKey == "any" || (parse decimal && ev.Code == kc)
    if !match: continue
    switch ev.Value:
      case 1: log "key press"; ch <- PTTToggle
      case 0: log "key release"  (no event emitted)
  }
```

Press-to-toggle only — there is no hold-to-talk variant. The `Run` loop
inspects current `Broadcasting` state and calls `beginTransmission` /
`endTransmission` accordingly.

#### `control.WebEventSource` (RPC)

```go
type WebEventSource struct {
    ch  chan PTTEvent  // depth 4, buffered
    log zerolog.Logger
}

func NewWebEventSource(log zerolog.Logger) *WebEventSource
func (w *WebEventSource) Events(ctx context.Context) <-chan PTTEvent
func (w *WebEventSource) Push(ev PTTEvent)              // RPC handler entry
```

`Push` is non-blocking: a full channel drops the event with a Warn log.
The constructed `*WebEventSource` is written into `rt.WebEvtSrc` via the
backend `Sink` callback so `Service.WebEventSource()` can return it to
HTTP handlers.

#### Web path: link-alert refusal

`CommsService.SendPTTEvent` is the one place web PTT is decided:
`beginTransmission` does not re-check in web mode. A press that would start
TX (`PTTDown`, or a `PTTToggle` while idle) with no mesh peers
(`svc.PTTBlockedNoPeers()`) is refused, returning `success=false` with
`blocked_reason = PTT_BLOCK_REASON_NO_PEERS` and never pushing the event.
Releases always pass through. The bridge reacts to that reason by
marking the client TX-blocked (its `TX_AUDIO` frames are dropped until
PTT up or the next PTT down clears the block) and sending WebSocket
opcode `0x0B 0x01` (no-peers) followed by the press number from the
client's `0x09 <press>` frame, so the browser can ignore a refusal that a
newer press has overtaken. While a client holds a press that was not
refused, the bridge ignores its further PTT down frames: re-deciding a
transmission already in progress could block the client and swallow its
release. It also
polls `GetLinkAlertsConfig` every 2 s and broadcasts `0x0B 0x02`
(link restored) to clients when `restored_cues` increases. While no
client is connected the poll re-baselines `restored_cues` and makes no
RPC, so a browser that connects later never hears a stale "Rise". In web
mode the device stays silent; the browser plays both cues.

Browser audio is not gated by the PTT state machine, so while no
transmission is open (`!Broadcasting`) the web bridge's send function drops
frames if the node is isolated and the block is on (`webAudioBlocked`:
`linkSettings().NoPeersBlock && rt.Link.Isolated()`, fail-open like the
press check and without requesting a cache refresh). A client that ignores
`blocked_reason` therefore sends nothing. An accepted transmission is never
cut off mid-sentence, as on hardware PTT.

#### `control.NewIdleSource` (none)

For a node with no headset. Its channel never carries an event and closes when
`ctx` ends. `cfg.hasLocalAudio()` is false for `none`, as for `web`, so no sound
card is looked for or opened and there is no announcer. `linkSettings` turns the
link alerts off.

#### Bluetooth sources

`bs22` and `bluealsa_xevent` get the button of a Bluetooth headset over D-Bus.
They are not described here.

### Registry

`internal/comms/control/source.go` exposes a name → factory map:

```go
type ControlDeps struct {
    Log     zerolog.Logger
    Backend any                  // backend-specific payload
}

type Factory func(ControlDeps) (EventSource, error)

func Register(name string, f Factory)
func Lookup(name string) (Factory, bool)
func Names() []string
```

The map is written only from `init()` functions (Go runtime serializes
init before any user goroutines start), so no mutex is needed.

`internal/comms/control_register.go` is the parent's `init()` that
populates the registry:

```go
control.Register("openvlm",  factory_openvlm)
control.Register("roip",     factory_roip)
control.Register("web",      factory_web)
control.Register("nanoptt",  factory_nanoptt)
control.Register("none",     factory_none)
control.Register("bs22",     factory_bs22)
control.Register("bluealsa_xevent", factory_bluealsa_xevent)
```

Each factory casts `ControlDeps.Backend` to its expected concrete type.
The parent's `buildControlDeps(rt)` populates the right payload struct
per `ControlSource`:

| Source | Backend struct | Carries |
|---|---|---|
| `openvlm` | `*openvlmBackend` | nothing (zero-size sentinel) |
| `roip`    | `*roipBackend`    | COS mask, VOX thresh/hold, maxTX, input device, `isReceiving`/`isBroadcasting`/`setTap`/`clearTap` closures bound to `rt` |
| `web`     | `*webBackend`     | `Sink func(*control.WebEventSource)` that writes the constructed instance into `rt.WebEvtSrc` |
| `nanoptt` | `*nanopttBackend` | `Cfg *CommsConfig` so the factory can call `cfg.findCommDevice()` |
| `none`    | none              | nothing: there is no button |
| `bs22`    | `*bs22Backend`    | BlueZ path of the selected headset, readiness callback |
| `bluealsa_xevent` | none      | nothing: the source connects to BlueALSA itself |

`cfg.Validate()` runs `control.Lookup(normalizeControlSource(cfg.ControlSource))`
synchronously from `CommsManager.Enable` so an unknown source name
fails fast at the API caller, not asynchronously inside the background
`Start` goroutine.

### Run dispatch

```
Run(ctx, rt, src)
  │
  for each receive-capable PortChannel: go receiveLoop(ctx, pc, rt)
  go halfDuplexDecayLoop(ctx, rt)
  events := src.Events(ctx)
  │
  for {
    select {
    case <-ctx.Done():        return
    case ev, ok := <-events:
      !ok                  → return
      PTTDown              → beginTransmission(rt)
      PTTUp                → endTransmission(rt)
      PTTToggle            → cfg.isBroadcasting(rt) ? endTransmission : beginTransmission
    }
  }
```

### Aux events and the hardware mixer

`AuxEvent` (`VolumeUpPressed`/`VolumeUpReleased`/`VolumeDownPressed`/
`VolumeDownReleased`) is `control`'s non-PTT counterpart to `PTTEvent`.
Any `EventSource` that also implements `control.AuxEventSource` exposes
an `AuxEvents()` channel; when `cfg.AuxHandler` is set, `Run` spawns
`runAuxPump` on the *parent* context (not the `Run`-scoped one, so it
keeps draining aux events already queued when the PTT channel closes)
to forward each event to `cfg.AuxHandler.Handle`. Production wiring sets
`AuxHandler` to a fresh `control/alsa.Controller`, which nudges a raw
ALSA mixer control by a relative step per VOL+/VOL− press and swallows
every error — a bad card can never take down the aux pump goroutine. A
parallel absolute-control path lives beside it: `control/alsa.Volume`
backs the `GetAudioMixer`/`UpdateAudioMixer` RPCs and
`CommsConfig.AudioMixerStartup`, the closure the manager wires to
re-apply persisted `comms.audio.*` levels after ALSA card detection
(step 3a in §4) and after every successful in-run audio recovery; with ROAPI
and a headset, each time `runHeadset` has opened the sound card instead. It is
given the logger to report to; nil means the mixer's own. See
[README.md § Volume control via ALSA](README.md#volume-control-via-alsa)
for the full candidate-list resolution, persistence, and
startup-behavior detail.

---

## 10. Talk Group Control Plane

Three features on one event spine (spec:
`docs/superpowers/specs/2026-08-20-talkgroup-control-plane-design.md`):
**F1** exclusive selection + listener registry + streaming RPC, **F2**
voice announcements, **F3** the Raven GPIO hardware selector.

### Event vocabulary (`talkgroup`, leaf package)

```go
type Source uint8  // SourceRPC = 1, SourceGPIO = 2, SourceInit = 3
type Kind   uint8  // KindSelected = 1, KindDirection = 2

type Event struct {
    At      time.Time
    Channel int  // 1-based talk group the event is about
    Prev    int  // previous active channel (KindSelected only, 0 if none)
    Kind    Kind
    Send    bool
    Receive bool
    Source  Source
}
```

`Registry` follows the BLOS status-worker pattern: ID-keyed listener map,
snapshot-under-lock, fire-unlocked, per-listener `recover`, and
`NoteDropped`/`Dropped` drop accounting. `Notify` is nil-receiver safe and
allocates only the listener-slice snapshot — events fire at human rate,
never on a frame path. The proto enums (`TalkGroupEventKind` /
`TalkGroupEventSource`) mirror these numeric values by construction so the
RPC handler casts directly; `TestTalkGroupEventToProto` pins every value.

### SelectTalkGroup — the choke point

All selection sources funnel through `Service.SelectTalkGroup(channel,
src)`. Two phases under `rt.selectMu`:

```
SelectTalkGroup(channel, src)
  │  validate channel (config.TalkGroupPort) + provisioned-port lookup
  │
  │  selectMu.Lock()
  ├─ phase 1 (flags only, no device I/O):
  │    disable send+receive flags on every other port FIRST,
  │    enable the target LAST — no transient two-active window,
  │    so TX can never leak cross-channel mid-flip
  │  prev := rt.ActiveChannel.Swap(channel)
  ├─ changed || prev != channel → rt.Events.Notify(KindSelected …)
  │    emitted UNDER selectMu so concurrent selections notify in
  │    swap order — the latest-wins announcer can never speak a
  │    superseded channel
  │  selectMu.Unlock()
  │
  └─ phase 2 (unlocked): applyReceivePlayback on each rx-changed port
       — malgo stream stop/start reconciliation happens outside the
       lock, honoring "no lock across blocking ops"
```

A selection that changes nothing emits no event. The direction toggles
(`EnableTalkGroupSend` / `Receive`) delegate to change-tracking helpers
(`setSend`, `setReceiveFlag` + `applyReceivePlayback`) and emit
`KindDirection` only on an actual change.

### Announcer (`announce`)

- Five Ogg-Opus clips ("talk group one" … "five", Piper
  `en_US-libritts_r-medium`, CC BY 4.0 — attribution in `clips/NOTICE`)
  are embedded and decoded ONCE at `startAnnouncer` into
  `audiopool.FrameSize` int16 frames (~480 KB resident bound). A minimal
  read-only Ogg walker (`ogg.go`) bridges to the raw-packet `codec`
  decoder; zero-length packets are skipped.
- `Announce(channel)` is non-blocking into a depth-1 latest-wins slot —
  a rapid selector spin announces only the final position. `Run` paces
  one frame per 20 ms into `queueLocalAudioFrame`.
- `Cue(c)` (link alert tones) and `Cancel()` share that slot.
  `beginTransmission` calls `Cancel` when a press goes on to transmit;
  a pending request also makes `Run` skip the next frame.
- `queueLocalAudioFrame` (transmit.go) refuses every frame while
  `rt.Broadcasting` is set, so no announcement or cue plays into the mic
  (a talk group selected mid-press is not spoken, during or after the
  press: `endTransmission` calls `Cancel` before `Broadcasting` clears).
  `playCue` returns early for the same reason. The start/stop beeps use `queueBeep`, which is not
  gated, and a refused press plays the Denied cue with `Broadcasting`
  false. Otherwise it picks one audible stream: (1) the active group's
  running playback stream, (2) the first running stream, (3) wake the
  first startable stream and arm the beep re-sleep timer. Sends are
  non-blocking; a refused or full send drops (counted), never wedges the
  player. 0 allocs/op (`BenchmarkAnnouncerEnqueue`).
- The registry listener plays `KindSelected` only and skips `SourceInit`
  — boot is silent. Web mode gets no announcer (browser owns the
  speaker); it consumes `StreamTalkGroupEvents` instead.

### GPIO selector (`gpio`)

- Raven-only (`board.GPIOSelectorSupported()`, model
  `BCM2711_RAVEN_USB`), operator-disable via `comms.gpioSelector.enable`.
- Five lines (`SelectorPins`, BCM GPIO 17, 27, 22, 24, 10 → talk
  groups 1–5, confirmed against the Raven schematic 2026-09-05),
  pull-up, active-low (switch common to GND: selected position reads
  LOW, the rest HIGH), both-edge kernel events with kernel-side
  debounce (cdev uAPI v2, `go-gpiocdev`, pure Go). No polling loop.
- On each debounced edge the watcher re-reads all five lines:
  exactly one low → emit that channel; zero or several low (rotary in
  transit, wiring fault) → hold the last selection (`held_glitches`
  counter). Delivery is latest-wins depth 1. Ten consecutive read
  failures trip a breaker: channel closes, selector disabled, RPC/web
  selection unaffected.
- The boot read is emitted first so the daemon adopts the physical
  switch position (forwarded as `SourceInit`, no announcement). A boot
  read with no single low line logs one warning with the raw values and
  emits nothing — the daemon keeps its configured channel; later edge
  glitches only bump the counter.
- `hardware.go` is the only file that imports the library; tests run
  against the `lineGroup` fake via the `openFn` seam.

### RPC surface

| RPC | Shape | Handler notes |
|---|---|---|
| `SelectTalkGroup` | unary | `talkgroup` constrained `gte:1, lte:32` via buf.validate; maps to `Service.SelectTalkGroup(…, SourceRPC)`; not-provisioned → `CodeInvalidArgument`, not running → `CodeFailedPrecondition`. |
| `StreamTalkGroupEvents` | server stream | Bounded chan (16) fed by `TalkGroupEventListener` — non-blocking send, drop-newest with `NoteDropped`, `defer Remove(id)`, pump loop vs `ctx.Done()`. |

### Instrumentation

`CommsSnapshot` carries `active_talkgroup`, `talkgroup_events_dropped`,
`announcer{plays,frame_drops}`, `gpio_selector{transitions,held_glitches}`
— all atomic loads, zero-alloc; field semantics and triage heuristics in
`docs/instrumentation-snapshot.md` (schema 1.5.0).

---

## 11. Interface Reference

Every hardware-touching operation is hidden behind one of these
interfaces. Each sub-package owns its own `mocks_test.go` (or similar)
with hand-written fakes — there is no shared mock package per the
codebase's "hand-written fakes only" rule.

### `codec.AudioEncoder` / `codec.AudioDecoder` (codec/opus.go)

```go
type AudioEncoder interface {
    EncodeS16(pcm []int16, out []byte) (int, error)
    Encode(pcm []int16, data []byte) (int, error)        // deprecated alias
    SetPacketLossPerc(perc int) error
    Close() error
}

type AudioDecoder interface {
    DecodeS16(data []byte, dst []int16) (int, error)
    Decode(data []byte, pcm []int16) (int, error)        // deprecated alias
    DecodeFloat32(data []byte, pcm []float32) (int, error)
    Close() error
}
```

- Production: `*opusEncoder` / `*opusDecoder` wrap `*opus.Encoder` /
  `*opus.Decoder` from `github.com/hraban/opus`.
- `DecodeS16(nil, dst)` triggers Opus Packet Loss Concealment.
- Hot path is int16-native; the float32 method is retained only for
  consumer-boundary callers (e.g. legacy web bridge code). New code
  should call `EncodeS16` / `DecodeS16`.
- `SetPacketLossPerc` is called at runtime by `FECAdapter` to move
  the encoder's LBRR bitrate allocation in response to observed
  channel loss. The `opusEncoder` implementation guards both
  `EncodeS16` and `SetPacketLossPerc` under a single mutex because
  the hraban/opus binding is not documented thread-safe between
  `Encode` and `opus_encoder_ctl`. Contention is effectively zero
  in production (one 50 Hz encode goroutine vs one ≤ 0.5 Hz
  adapter caller) and benchstat confirms no measurable impact on
  `EncodeS16` throughput.

### `device.AudioStream` (device/stream.go)

```go
type AudioStream interface {
    Start() error
    Stop() error
    Close() error
}

func NewMalgoStream(d *malgo.Device) AudioStream
```

- Production: unexported `*malgoStream` returned by `NewMalgoStream`.
- `*audio.BroadcastEncoder` also satisfies `device.AudioStream` via a
  compile-time `var _ device.AudioStream = (*BroadcastEncoder)(nil)`.

### `rtp.Sender` / `rtp.PacketWriter` / `rtp.PacketReader` (rtp/transport.go + rtp/session.go)

```go
type Sender interface {
    Send(payload []byte) error
}

type PacketWriter interface {
    Write(b []byte) (int, error)
}

type PacketReader interface {
    ReadFromUDP(b []byte) (int, *net.UDPAddr, error)
    Close() error
}
```

- Production `Sender`: `*rtp.Session` (one per `PortChannel`).
- Production `PacketWriter`: `*net.UDPConn` wrapped in
  `*rtp.SwappableSender`.
- Production `PacketReader`: `*net.UDPConn` wrapped in
  `*rtp.SwappableReceiver`.

### `rtp.SwappableSender` / `rtp.SwappableReceiver` (rtp/transport.go)

The atomic-swap wrappers. Both support runtime endpoint changes without
blocking the hot I/O path:

```go
// SwappableSender — fully lock-free Write
func (s *SwappableSender) Write(b []byte) (int, error)
func (s *SwappableSender) Swap(newW PacketWriter) PacketWriter
func (s *SwappableSender) SwapAndDeferClose(newW PacketWriter)
func (s *SwappableSender) Close() error

// SwappableReceiver — sync.RWMutex snapshot
func (r *SwappableReceiver) ReadFromUDP(b []byte) (int, *net.UDPAddr, error)
func (r *SwappableReceiver) Close() error
func (r *SwappableReceiver) Swap(newR PacketReader) PacketReader
```

`SwappableSender.Write` is fully lock-free — a single
`atomic.Pointer.Load` followed by the underlying `Write`. Because no
lock is held during I/O, the swapping side cannot prove all writers are
done with the previous pointer before it returns; instead,
`SwapAndDeferClose` schedules the underlying close after
`SwapCloseGrace = 50ms`. That window is far longer than the single
non-blocking `sendto(2)` on the hot path.

`SwappableReceiver` does take a brief `RLock` to snapshot the
implementation pointer, then releases it before blocking in
`ReadFromUDP`. Closing the previous reader after a `Swap` unblocks
any in-flight `ReadFromUDP` so `receiveLoop` can immediately read from
the new socket.

### `control.EventSource` (control/event.go)

```go
type EventSource interface {
    Events(ctx context.Context) <-chan PTTEvent
}
```

Implementations: `OpenVLMSource`, `ROIPSource`, `NanoPTTSource`,
`*WebEventSource`, `idleSource` (`none`), and the two Bluetooth sources.

A source that also implements `control.OpenReporter` says when its device is
open. `runHeadset` waits for that before it opens the sound card.

### `control.HIDDevice` / `control.HIDOpener` (control/openvlm.go)

```go
type HIDDevice interface {
    Read(b []byte) (int, error)
    Close() error
}

type HIDOpener func(vendorID, productID uint16) (HIDDevice, error)
```

- Production: `DefaultHIDOpener` initializes hidapi, opens the device,
  and wraps it in an unexported `hidDeviceWrapper` whose `Close` also
  calls `hid.Exit` so init/teardown stay balanced.
- Test: `NewOpenVLMSourceWithOpener(opener, log)` injects a mock that
  pre-loads HID report sequences.

### `control.Factory` / `control.ControlDeps` / Register / Lookup (control/source.go)

See [§9 Comm Event System](#9-comm-event-system) for the registry
discussion.

### `webaudio.SendFn` (webaudio/bridge.go)

```go
type SendFn func(opusData []byte)

func NewBridge(log zerolog.Logger, send SendFn) *Bridge
func (b *Bridge) InjectTxFrame(opusData []byte)        // RPC TX path
func (b *Bridge) PushRxFrame(ch byte, opusData []byte) // webPlayoutLoop RX (ch = 1-based talk group, 0 = unknown)
func (b *Bridge) RxFrames() <-chan Frame               // RPC RX channel; Frame carries Data(), Channel(), Release()
```

The parent binds `SendFn` to `cfg.sendToAllPorts(rt, …)` at construction
so `webaudio` never imports the parent and never sees a `*PortChannel`.

---

## 12. Extending the Package

### Adding a new control source

1. **Implement `control.EventSource`** in a new file under
   `internal/comms/control/`. Follow the existing patterns:

   ```go
   type MySource struct { /* … */ }

   func NewMySource(log zerolog.Logger /* + cfg */) control.EventSource {
       return &MySource{ /* … */ }
   }

   func (s *MySource) Events(ctx context.Context) <-chan control.PTTEvent {
       ch := make(chan control.PTTEvent, 4)
       go func() {
           defer close(ch)
           for {
               select {
               case <-ctx.Done():
                   return
               default:
               }
               // read your hardware event…
               select {
               case ch <- control.PTTDown:  // or PTTUp / PTTToggle
               case <-ctx.Done():
                   return
               }
           }
       }()
       return ch
   }
   ```

2. **Add a backend payload struct** in [control_register.go](control_register.go)
   if your factory needs anything from the parent runtime (port list,
   atomic flags, etc.). Populate it inside `buildControlDeps`:

   ```go
   type mySourceBackend struct {
       // whatever closures / config the factory needs
   }

   case "my_source":
       deps.Backend = &mySourceBackend{ /* … */ }
   ```

3. **Register the factory** in the same file's `init()`:

   ```go
   control.Register("my_source", func(deps control.ControlDeps) (control.EventSource, error) {
       b, ok := deps.Backend.(*mySourceBackend)
       if !ok || b == nil {
           return nil, errors.New("comms: my_source missing backend deps")
       }
       return control.NewMySource(deps.Log /* , b.X */), nil
   })
   ```

4. **Add the canonical name** to `normalizeControlSource` in
   [device.go](device.go) so unknown casing/whitespace folds into it.

5. **Decide what else the name means**: `hasLocalAudio` in
   [config.go](config.go) if the source comes without a sound card, and
   `RoapiAvailable` in [device.go](device.go) if it works with ROAPI. By
   default it has a sound card and no ROAPI.

6. **Add any new `CommsConfig` fields** required by the source and copy
   them in `NewComms`.

7. **Write tests** under `internal/comms/control/my_source_test.go` —
   white-box (`package control`) so it can reach unexported state.

`cfg.Validate()` will refuse to enable a source whose name is not in the
registry, so the `Enable` API surface fails fast for typos.

### Switching to hold-to-talk semantics with a new source

The `Run` loop already handles `PTTDown` and `PTTUp` separately. To add
hold-to-talk, emit `PTTDown` on the press edge and `PTTUp` on the
release edge instead of `PTTToggle`. No changes to `Run`,
`beginTransmission`, or `endTransmission` are required.

### Replacing the codec

Implement `codec.AudioEncoder` / `codec.AudioDecoder`, then wire the
constructor through `buildCodec` in [comms.go](comms.go). The rest of
the pipeline — capture/playback callbacks, RTP session, jitter buffer,
and playout — is codec-agnostic.

### Selecting or toggling talk groups at runtime

```go
svc := comms.Default()

// Exclusive select: channel 3 RX+TX, all others off; emits KindSelected.
if err := svc.SelectTalkGroup(3, talkgroup.SourceRPC); err != nil { /* … */ }

// Fine-grained escape hatch: one direction on one port; emits
// KindDirection when the value actually changed.
if err := svc.EnableTalkGroupSend(idx, true); err != nil { /* … */ }
if err := svc.EnableTalkGroupReceive(idx, false); err != nil { /* … */ }
states, _ := svc.TalkGroupStates()
```

New selection *sources* (a rotary encoder, a button matrix, a schedule)
should call `SelectTalkGroup` with their own `talkgroup.Source` value —
never flip the port atomics directly — so every registry consumer
(announcer, stream RPC, future listeners) sees an identical event stream.
New event *consumers* just call `svc.Events().Add(fn)`; callbacks must be
non-blocking (bounded buffer + `NoteDropped`, see `TalkGroupEventListener`
in the handlers package for the canonical shape).

The atomic toggles are checked by `sendToAllPorts` (TX side),
`receiveLoop` (RX side, via `pc.ReceiveEnabled`), and
`halfDuplexDecayLoop` (which only watches send-enabled ports for
half-duplex purposes). No goroutines or sockets are restarted.

> **Endpoint swap plumbing** (`replaceNetwork` + `SwapAndDeferClose`)
> still exists in [network.go](network.go) for future use. The previous
> public `UpdateMulticastEndpoint` API was removed during the refactor;
> if you need to reintroduce it, the lock-free swap path is intact.

---

## 13. Testing Strategy

The package and every sub-package are fully testable without real
hardware because every external dependency is hidden behind one of the
interfaces in [§11](#11-interface-reference). Each sub-package keeps its
own hand-written fakes in a sibling `_test.go` file (no shared mock
package, no mock framework).

### Test file map

| Area | Package | Main test files |
|---|---|---|
| Top-level orchestration | `comms` | [comms_test.go](comms_test.go), [transmit_test.go](transmit_test.go), [receive_test.go](receive_test.go), [manager_test.go](manager_test.go), [service_test.go](service_test.go), [lifecycle_test.go](lifecycle_test.go), [snapshot_test.go](snapshot_test.go), [register_close_test.go](register_close_test.go), [control_register_test.go](control_register_test.go), [../openmanet/start_integration_test.go](../openmanet/start_integration_test.go) (the daemon's start, tag `integration`), [multiport_test.go](multiport_test.go), [integration_test.go](integration_test.go), [talker_test.go](talker_test.go), [headset_test.go](headset_test.go), [event_test.go](event_test.go), [bench_test.go](bench_test.go), [select_bench_test.go](select_bench_test.go), [localaudio_bench_test.go](localaudio_bench_test.go), [mocks_test.go](mocks_test.go) |
| ROAPI in the runtime | `comms` | [radio_test.go](radio_test.go), [roapi_runtime_test.go](roapi_runtime_test.go), [roapi_available_test.go](roapi_available_test.go) |
| ROAPI, the whole path | `comms_test` | [roapi_e2e_test.go](roapi_e2e_test.go) (tag `integration`), [export_test.go](export_test.go), [testutil/roapidevice](../testutil/roapidevice/) |
| ROAPI engine | `roapi` | [roapi/engine_test.go](roapi/engine_test.go), [roapi/uplink_test.go](roapi/uplink_test.go), [roapi/downlink_test.go](roapi/downlink_test.go), [roapi/framequeue_test.go](roapi/framequeue_test.go) |
| Talk group announcements | `announce` | [announce/announce_test.go](announce/announce_test.go), [announce/ogg_test.go](announce/ogg_test.go) |
| Broadcast encoder + Init | `audio` | [audio/encoder_test.go](audio/encoder_test.go), [audio/mocks_test.go](audio/mocks_test.go) |
| Pools + RMS energy | `audiopool` | [audiopool/audiopool_test.go](audiopool/audiopool_test.go) |
| Opus wrapper | `codec` | [codec/opus_test.go](codec/opus_test.go) |
| PTT backends + gate | `control` | [control/openvlm_test.go](control/openvlm_test.go), [control/roip_test.go](control/roip_test.go), [control/web_event_source_test.go](control/web_event_source_test.go), [control/idle_test.go](control/idle_test.go), [control/source_test.go](control/source_test.go), [control/half_duplex_gate_test.go](control/half_duplex_gate_test.go) |
| Device discovery | `device` | [device/cm108_test.go](device/cm108_test.go), [device/alsa_test.go](device/alsa_test.go) |
| GPIO hardware selector | `gpio` | [gpio/selector_test.go](gpio/selector_test.go) (fake `lineGroup` via `openFn` seam — every test runs hardware-free) |
| RTP session, jitter, transport | `rtp` | [rtp/session_test.go](rtp/session_test.go), [rtp/jitter_test.go](rtp/jitter_test.go), [rtp/transport_test.go](rtp/transport_test.go), [rtp/fuzz_test.go](rtp/fuzz_test.go), [rtp/mocks_test.go](rtp/mocks_test.go) |
| Talk group events | `talkgroup` | [talkgroup/registry_test.go](talkgroup/registry_test.go), [talkgroup/registry_bench_test.go](talkgroup/registry_bench_test.go) |
| Web audio bridge | `webaudio` | [webaudio/bridge_test.go](webaudio/bridge_test.go) |

### Mock injection pattern

Tests assemble a `CommsRuntime` directly from the exported struct fields
rather than calling `Start`:

```go
mpc := comms.McastPortConfig{Address: "224.0.0.1", Port: 5007, Send: true, Receive: true}
pc  := &comms.PortChannel{
    cfg:            mpc,
    Sender:         rtp.NewSwappableSender(&mockWriter{}),
    Receiver:       rtp.NewSwappableReceiver(newMockReader(/* … */)),
    RTPSess:        &mockRTPSender{},
    Jitter:         rtp.NewJitterBuffer(rtp.PrebufferPackets, rtp.MaxDepth),
    PlaybackBuffer: make(chan []int16, 4),
}
pc.SendEnabled.Store(true)
pc.ReceiveEnabled.Store(true)

rt := &comms.CommsRuntime{
    Decoder:         &mockDecoder{fillValue: 8192},
    Encoder:         &mockEncoder{},
    BroadcastStream: &mockStream{},
    Ports:           []*comms.PortChannel{pc},
    BeepBufferStart: make([]int16, audiopool.FrameSize),
    BeepBufferStop:  make([]int16, audiopool.FrameSize),
}
localIP := "10.0.0.1"
rt.LocalIP.Store(&localIP)

cfg := &comms.CommsConfig{Log: zerolog.Nop(), Loopback: true}
```

`mockWriter`, `mockReader`, `mockEncoder`, `mockDecoder`, `mockStream`,
and `mockRTPSender` live in [mocks_test.go](mocks_test.go) and are
mutex-protected for race-detector cleanliness. Helper variants
(`safeMockWriter`, `trackingReader`, `errClosingReader`) handle the
concurrency-heavy tests in [register_close_test.go](register_close_test.go)
and the swap tests in [rtp/transport_test.go](rtp/transport_test.go).

### cancelAfterDrain pattern for receiveLoop tests

`mockReader` pre-loads packets and blocks (then errors on `Close`) when
exhausted. `cancelAfterDrain` polls the reader's queue in a goroutine
and cancels the context once it is empty, allowing `receiveLoop` to exit
cleanly:

```
test goroutine        cancelAfterDrain goroutine     receiveLoop goroutine
     │                       │                              │
     │ go receiveLoop(ctx)   │                              │
     │──────────────────────────────────────────────────►   │
     │                       │ poll len(reader.packets)     │
     │                       │──────────────────────────►   │ ReadFromUDP → pkt
     │               empty   │                              │ (push to jitter)
     │                       │ cancel(); reader.Close()     │
     │                       │                              │ ReadFromUDP → error
     │                       │                              │ ctx.Done() → return
     │◄───────────────────────────────────────────────────  │ (exited)
```

### Concurrency tests

Tests that fire many goroutines use `safeMockWriter` (mutex-protected
counters) so the race detector reports genuine races in production code
rather than races inside an unsynchronized fake. The
[rtp/transport_test.go](rtp/transport_test.go) swap tests fire ~1000
concurrent writers against a `SwappableSender`, swap mid-flight, and
assert the sum of writes seen by both impls equals the goroutine count.

### Testing OpenVLM without hardware

`OpenVLMSource` accepts a `HIDOpener` function via
`NewOpenVLMSourceWithOpener`. Tests provide a factory returning a mock
`HIDDevice` pre-loaded with deterministic GPIO3 sequences:

```go
opener := func(_, _ uint16) (control.HIDDevice, error) {
    return &mockHIDDevice{reports: [][]byte{
        {0, 0x00, 0x04, 0, 0},  // IR1 bit 2 HIGH → PTTDown
        {0, 0x00, 0x00, 0, 0},  // IR1 bit 2 LOW  → PTTUp
    }}, nil
}
src := control.NewOpenVLMSourceWithOpener(opener, zerolog.Nop())
```

`mockHIDDevice` lives in [control/openvlm_test.go](control/openvlm_test.go)
and is reused by [control/roip_test.go](control/roip_test.go) (which
exercises both the COS and VOX paths against the same mock).

### Testing transmission timing

`beginTransmission` calls `time.Sleep(cfg.transmitSettleWait(rt))`
once. The settle wait is the greater of `cfg.pttStartDelay()` (default
50 ms; configurable via `PttStartDelayMs`; set to a negative value to
skip entirely) and `rt.PlaybackOutputLatency + 20 ms beep + 20 ms
margin`. The second term keeps the start tone from leaking into the
transmitted RTP stream via acoustic or device sidetone coupling between
the speaker and the mic. Tests that need to observe the post-sleep
state either set `PttStartDelayMs = -1` (which short-circuits both
contributions) or wait long enough to step over the configured floor.
The sleep is a deliberate hardware-settle window, not a synchronization
primitive.

### Testing Run() dispatch

A pre-seeded `PTTEvent` channel is closed after injection so `Run`
returns immediately via the `!ok` branch:

```go
evCh := make(chan control.PTTEvent, 1)
evCh <- control.PTTDown
close(evCh)
src := &mockEventSource{ch: evCh}

ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
defer cancel()
go cfg.Run(ctx, rt, src)
// assert rt.Broadcasting and mock stream call counts
```

---

## 14. Radio over API

ROAPI lets one external radio device exchange voice with the mesh and with the
headset. [docs/roapi.md](../../docs/roapi.md) is the protocol, and the
[README](README.md#radio-over-api-roapi) says how the node behaves. This section
is about how the parts fit together.

```
 device ── StreamAudio (HTTP/2) ── handlers.RoapiService
                                        │ Session: Deliver / Next
                                        ▼
                                   roapi.Engine          one goroutine
                                        │ Deps
        ┌───────────────┬───────────────┼────────────────┬─────────────────┐
        ▼               ▼               ▼                ▼                 ▼
   Claim/Release      Send            Mesh            Headset           Speaker
   claimTx,        sendDevice-     meshSource      headsetSource     headsetSpeaker
   releaseTx       Frame           one per port    radio.mic         radio.speaker
        │               │               │                ▲                 │
        ▼               ▼               ▼                │                 ▼
     txHolder     Encoder, then    pc.radioJitter,  hearMicrophone,   playRadio, in
                  sendToAllPorts   pc.radioDecoder  the encoder's     the playback
                                                    OnFrame hook      callback
```

### Division of work

- **`handlers.RoapiService`** ([server/handlers/roapi.go](../openmanet/server/handlers/roapi.go))
  translates between the messages of the RPC and those of the engine, and ends
  the stream. It decides nothing about talks. The stream has a route of its own
  in the API server, which skips the login. It asks for the device token only
  while `comms.roapi.requireToken` and `auth.enable` are on: once when the call
  comes in, and again after the hello, when the handler has its engine. The save
  that turns the setting on then restarts comms, so no session without a token
  outlives it.
- **`roapi.Engine`** holds the sessions, the talk rules, the limits and the
  counters. `Engine.Run` is the only goroutine that touches the state of a talk
  and the only caller of `Deps`, every `Source` and the `Speaker`, so no talk rule
  needs a lock. While a device is connected it wakes every 20 ms, and without
  one not at all.
- **[radio.go](radio.go)** gives the engine what it needs of the runtime. The
  engine never imports `comms`.

### From the device

The engine asks `Deps.Claim` once per talk. Each frame then goes through
`sendDeviceFrame` (encode with `rt.Encoder`, `sendToAllPorts`) and into
`radio.speaker`. `playRadio` takes it out again in the playback callback of
`rt.radioPort()`, the active talk group's port if receive is on there. The voice
plays to its end after the talk, and mesh audio that arrives on that port in the
meantime is dropped, as it is during the talk.

### To the device

The engine takes one frame from each source for every 20 ms that have passed, at
most five at once after a stall. The first source with real voice gets the talk.
Frames that Opus made up for lost packets keep a talk going for less than
200 ms and never start one.

`meshSource` has a jitter buffer and a decoder of its own per port, because the
speaker reads `pc.Jitter` at another pace, or not at all when there is no headset.
`headsetSource` reads `radio.mic`, which `hearMicrophone` fills on the encode
loop after the gain and right before Opus. It only copies, so the device can never
delay the headset's way to the mesh.

What nobody reads is not filled: `radio.deviceOn` and `radio.headsetOn` say who
listens, and a change empties the buffers first. `RxPushed` and the FEC adapter
follow `pc.Jitter` while there is a headset, and otherwise `radioJitter`.

### The headset comes and goes

`Run` calls `runHeadset` instead of `runEventLoop` when `headsetOptional()` is
true: ROAPI is active and the source has a sound card. Each round builds a new
`headset` with a new source, waits until the button's device is open
(`control.OpenReporter`), opens the sound card, and waits for the microphone's
first frame. Closing it ends only the headset's transmission. The next round
begins `audioRecoveryInterval` (10 s) later. After the first failure the source,
the sound code and the mixer's startup re-apply log at debug level (`quietLog`),
or a node without a headset would fill its log.

### Shutdown

`Run` cancels the engine and waits for it. The engine ends an open talk, gives
the transmission back, and ends the session with `ErrStopped`, which the device
sees as `Unavailable`. When the daemon stops, `stopAPI` ends comms before the
API server, whose shutdown would otherwise wait 10 s for the open stream.

### Tests of the whole path

[roapi_e2e_test.go](roapi_e2e_test.go) runs the real manager, `Run`, Opus and API
server on fake time (`testing/synctest`). Only the edges are fakes.
[testutil/roapidevice](../testutil/roapidevice/) is a device that follows
[docs/roapi.md](../../docs/roapi.md): a change of the protocol changes it as well.
