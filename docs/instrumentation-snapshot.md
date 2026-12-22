# Instrumentation Snapshot

openmanetd can periodically capture a JSON "snapshot" of every runtime
counter and metric it maintains and write it to disk. An operator can
pull the latest file off a device to troubleshoot audio glitches, goroutine
leaks, jitter buffer pressure, and other runtime issues — or hand the file
directly to an LLM for triage.

This document is the field reference for the snapshot format. The
authoritative schema is the Go type `internal/instrumentation.Envelope`;
this markdown is the human- and LLM-readable companion. Field names here
match the JSON keys exactly.

## Enabling snapshots

Set the following keys in `/etc/openmanetd/config.yml` and restart the
daemon:

```yaml
instrumentation:
  enable: true          # start the periodic worker at boot (default: false)
  intervalSecs: 60      # capture period in seconds (default: 60)
  snapshotDir: /tmp     # directory the worker writes snapshot files into
```

When `enable` is `false` (the default) the snapshot worker is never
started, the registry is not constructed, and the daemon pays no runtime
cost beyond a handful of function pointers.

When enabled, the worker writes one file per tick named
`openmanetd-snapshot-<unix-nanos>.json`. The first snapshot is written
immediately at daemon boot so operators don't have to wait a full interval.

**The worker does not rotate or clean up old files.** `/tmp` on most
OpenMANET target devices is a tmpfs mount, so unbounded snapshot
accumulation consumes RAM. Pick an interval that matches your deployment
(e.g. 300 for once-per-five-minutes on a node left to run overnight) and
clean up old files manually when you're done capturing.

## Top-level envelope

Every snapshot is a single JSON object with this shape:

```json
{
  "schema_version": "1.8.0",
  "captured_at_start": "2026-04-09T12:34:56.789012345Z",
  "captured_at_end":   "2026-04-09T12:34:56.789013101Z",
  "daemon": { ... },
  "runtime": { ... },
  "sections": [
    { "name": "comms",       "data": { ... } },
    { "name": "blos",        "data": { ... } },
    { "name": "sysupgrade",  "data": { ... } },
    { "name": "audio_mixer", "data": { ... } },
    { "name": "wireless",    "data": { ... } }
  ]
}
```

| Field | Type | Meaning |
|---|---|---|
| `schema_version` | string | Semver of the envelope schema. Bump minor for additive fields, major for breaking changes. The current value is `1.8.0`. |
| `captured_at_start` | RFC3339 timestamp | Wall-clock time when the capture loop began reading counters. |
| `captured_at_end` | RFC3339 timestamp | Wall-clock time when the capture loop finished. The difference `captured_at_end - captured_at_start` bounds the counter-read skew window; in practice this is microseconds, but it can stretch into milliseconds when the `wireless` section's cache is cold (the first `Refresh` after the 5 s TTL walks netlink under the registry mutex). |
| `daemon.version` | string | openmanetd build version. Empty until the build system populates it. |
| `daemon.hostname` | string | The result of `os.Hostname()` at daemon startup. |
| `daemon.pid` | int | Unix process ID. |
| `daemon.started_at` | RFC3339 timestamp | When the instrumentation registry was constructed (approximately daemon startup). |
| `runtime` | object | Go runtime stats. See **Runtime** below. |
| `sections` | array of `{name, data}` | Per-subsystem counter payloads. See **Sections** below. |

## Runtime

Go runtime statistics collected via `runtime.ReadMemStats` and
`runtime.NumGoroutine`. A rising `num_goroutine` across successive
snapshots typically indicates a goroutine leak; cross-reference with
`/debug/pprof/goroutine` if pprof is enabled.

| Field | Type | Unit | Meaning |
|---|---|---|---|
| `num_goroutine` | int | count | Total live goroutines at capture time. |
| `mem_alloc_bytes` | uint64 | bytes | Bytes of allocated heap objects (same as `runtime.MemStats.Alloc`). |
| `mem_sys_bytes` | uint64 | bytes | Total memory obtained from the OS. |
| `heap_inuse_bytes` | uint64 | bytes | Bytes in in-use spans. |
| `stack_inuse_bytes` | uint64 | bytes | Bytes used by stack spans. |
| `num_gc` | uint32 | count | Number of completed GC cycles since process start. |
| `last_gc_unix_nano` | int64 | unix-nanoseconds | Time of the most recent GC cycle, 0 if none. |
| `gc_pause_last_ns` | uint64 | nanoseconds | Duration of the most recent GC stop-the-world pause. |

## Sections

Each section is `{ "name": "<producer>", "data": <producer-defined> }`.
A producer is a named subsystem in the daemon; the snapshot framework
makes no assumptions about the shape of its `data`. Sections are
documented below in the order they are registered.

### `comms` — audio and RTP pipeline

The comms subsystem owns multicast audio over RTP with Opus encoding.
Counters are updated from real-time audio threads via `sync/atomic`,
so reading them does not stall the TX or RX paths.

```json
{
  "enabled": true,
  "broadcasting": false,
  "remote_rx_active": false,
  "control_source": "openvlm",
  "active_talkgroup": 2,
  "talkgroup_events_dropped": 0,
  "broadcast_encoder": { ... },
  "web_bridge": { ... },
  "fec_adapter": { ... },
  "announcer": { ... },
  "gpio_selector": { ... },
  "link_watch": { ... },
  "roapi": { ... },
  "ports": [ ... ]
}
```

| Field | Type | Meaning |
|---|---|---|
| `enabled` | bool | `true` when the comms runtime is published. When `false`, the runtime counters in this section are zero and should be read as "subsystem off", not "subsystem broken". `control_source` can still name the configured source, and `link_watch.state` reads `unknown`. |
| `broadcasting` | bool | `true` while this node holds the transmission: from the PTT press at the node (also while the start tone plays, before the TX gate opens) to its release, or while a talk of the radio device (ROAPI) is granted. It does not say which; `broadcast_encoder.tx_enabled` is true only for the node's own microphone. |
| `remote_rx_active` | bool | `true` when the half-duplex cache reports a remote packet was received recently on a send-enabled port; TX is blocked while this is set, and the radio device's request to talk is refused (`roapi.refused_busy`). |
| `control_source` | string | Active PTT control source: `openvlm`, `nanoptt`, `bs22`, `bluealsa_xevent`, `roip`, `web`, or `none` (no headset: no PTT button and no sound card). |
| `active_talkgroup` | int | 1-based talk group currently active; 0 = never selected or comms down. See **comms.talkgroup** below. |
| `talkgroup_events_dropped` | uint64 | Talk group events shed by bounded-buffer stream subscribers. See **comms.talkgroup** below. |
| `broadcast_encoder` | object | TX-side audio encoder counters. |
| `web_bridge` | object | Web-mode RX bridge counters. |
| `fec_adapter` | object | Adaptive Opus FEC control-loop state. See **comms.fec_adapter** below. |
| `announcer` | object | Voice-announcement player counters. See **comms.talkgroup** below. |
| `gpio_selector` | object | Hardware talk group selector counters. See **comms.talkgroup** below. |
| `link_watch` | object | Mesh link watcher behind the no-peers PTT block and restored cue. See **comms.link_watch** below. |
| `roapi` | object | Radio over API: the bridge to an external radio device. See **comms.roapi** below. |
| `ports` | array | Per-talk-group counters. |

#### `comms.broadcast_encoder`

This is the node's own microphone only. Voice from a radio device
(ROAPI) does not pass through it.

**The counters reset each time the TX gate opens (`SetTxEnabled(true)`),
so they are not lifetime totals.** The encode counters and the peaks then
describe the current or most recent PTT cycle. The capture counters
(`frames_captured`, `capture_gap_max_ns`, `capture_late_count`,
`last_capture_ns`) keep moving while the gate is closed, for as long as
the sound card is open.

The whole object is zero while no sound card is open: with the `web` and
`none` sources, after audio failed to start, and, with ROAPI active,
while the headset (its PTT button or its sound card) is missing. The
daemon log says which part is missing.

| Field | Unit | Meaning |
|---|---|---|
| `frames_captured` | count | Audio frames delivered by the capture callback since the TX gate last opened (since the sound card opened, if it never has), including those after the gate closed. Expected rate: 50/sec at a 20 ms frame cadence. |
| `frames_dropped` | count | Captured frames the audio callback could not hand off to the encode goroutine because the encode channel was full. **Any non-zero value during active TX means the encode loop is behind.** |
| `capture_peak` | PCM magnitude (0–32768) | Maximum absolute sample before gain among queued TX frames in the current PTT cycle. |
| `pre_encode_peak` | PCM magnitude (0–32768) | Maximum absolute sample after gain, immediately before Opus encoding, in the current PTT cycle. |
| `frames_encoded` | count | Successfully Opus-encoded and forwarded frames. While `tx_enabled` is true in a healthy cycle, `frames_encoded ≈ frames_captured - frames_dropped`. After the gate closes `frames_captured` goes on rising and the two part. With ROAPI, headset frames that are still waiting when the radio device takes the transmission (a quick change of talker) are refused: they appear only in `frames_captured`, so the relation does not hold then either. |
| `encode_errors` | count | Opus `EncodeS16` failures. Should stay at 0. |
| `capture_gap_max_ns` | nanoseconds | Maximum observed inter-arrival gap between successive capture callbacks. Values substantially larger than 20,000,000 (20 ms) indicate audio-thread preemption. |
| `capture_late_count` | count | Number of capture callbacks whose arrival was late relative to the previous callback. |
| `encode_dur_max_ns` | nanoseconds | Maximum single-frame encode duration in the current cycle. Compare to the 20,000,000 ns frame budget — values near the budget imply a hot CPU. |
| `encode_dur_sum_ns` | nanoseconds | Sum of encode durations. |
| `encode_dur_count` | count | Number of encode durations summed. Use `encode_dur_sum_ns / encode_dur_count` for the mean. |
| `last_capture_ns` | unix-nanoseconds | Timestamp of the most recent capture callback. 0 means no callback since the last gate reset. |
| `tx_enabled` | bool | Reflects the `txEnabled` atomic gate. When `false` the encoder pipeline is dormant. |
| `over_budget_warned` | bool | Set the first time the encoder observes an encode duration that exceeds the 20 ms frame budget in the current cycle. |

#### `comms.web_bridge`

Counts frames flowing from the per-port jitter buffer into the web-mode
audio bridge that ships them to browser clients.

| Field | Unit | Meaning |
|---|---|---|
| `rx_push_in` | count | Monotonic count of frames offered to the bridge (every `PushRxFrame` invocation). Frames only reach the bridge while at least one consumer is attached — see `rx_gated_no_consumer`. |
| `rx_push_drop` | count | Monotonic count of frames discarded by the bridge: the *oldest* queued frame evicted when the ~200 ms channel is full (drop-oldest — the consumer resumes on fresh audio, never more than ~200 ms behind live), plus any stale frames flushed when the first consumer attaches. Compute `rx_push_drop / rx_push_in` — sustained ratios above ~1% mean the browser client is not draining RX fast enough. |
| `rx_gated_no_consumer` | count | Monotonic count of frames the playout drain discarded without offering to the bridge because no RPC stream was attached. Rising while `consumers` is 0 is normal idle web mode (an unattended node receiving traffic), not loss. |
| `consumers` | gauge | Number of `StreamAudioRx` RPC streams currently attached. When 0, `rx_push_in` stops advancing by design and `rx_gated_no_consumer` advances instead. |

#### `comms.fec_adapter`

Adaptive Opus FEC control loop. A single damped goroutine reads the
per-port `jitter.gap_runs_*` histogram every 2 s, maintains an EWMA
estimate of the channel loss ratio, and writes the Opus encoder's
packet-loss percentage to one of three levels (20, 30, 40) subject to
an operator-configured floor. The assumption is that this node's RX
loss is a good proxy for its own TX loss (true on omnidirectional
mesh links), so no inter-node feedback protocol is needed. See
`internal/comms/fec_adapter.go` for the state machine.

It reads the buffers that `ports[*].jitter` reports, except while ROAPI
is active and no headset is there (`none` source, or a missing headset).
Then it reads the radio device's jitter buffers, which are not in the
snapshot, so `loss_ewma` and `current_level` can move while every
`jitter.gap_runs_*` stands still. The two kinds of buffer count gaps
differently, see `jitter.gap_runs_1`: where the speaker's buffers are
read, `loss_ewma` can stay at 0 on a link that loses packets.

| Field | Unit | Meaning |
|---|---|---|
| `current_level` | perc (0-100) | The `packetLossPerc` the Opus encoder is currently set to. Always one of { `floor`, 30, 40 }. |
| `loss_ewma` | ratio (0.0-1.0) | The exponentially-weighted moving average of the observed loss ratio the controller is acting on. α = 0.2 at 2 s ticks gives a ~10 s response time. |
| `last_change_unix_nano` | unix-nanoseconds | Wall-clock timestamp of the most recent level change; 0 until the adapter has moved off its initial level. |
| `transitions` | count | Monotonic count of level changes since the adapter started. Rising rapidly means the network is flapping and the hysteresis bands may need widening. |
| `write_errors` | count | Monotonic count of `SetPacketLossPerc` calls that the Opus encoder rejected. Should stay at 0 in production; non-zero means something is wrong with the encoder state. |
| `floor` | perc (0-100) | The operator-configured lower bound from `comms.packetLossPerc`. The adapter will never drop below this value; it is also the initial level at startup. |

#### `comms.talkgroup` — selection, announcer, and hardware selector

Exclusive talk group selection (`SelectTalkGroup`, RPC- or hardware-driven),
the voice-announcement player that reads selection changes back to the
operator, and the Raven 5-position GPIO selector. `announcer` and
`gpio_selector` read as all-zero when the corresponding subsystem isn't
wired in (the `web` and `none` sources for the announcer, a non-Raven board or
`comms.gpioSelector.enable: false` for the selector) — zero here means
"not present", not "broken".

| Field | Unit | Meaning |
|---|---|---|
| `active_talkgroup` | channel number | 1-based talk group currently active; 0 = never selected or comms down. |
| `talkgroup_events_dropped` | count | Talk group events shed by bounded-buffer stream subscribers. A rising value with an active `StreamTalkGroupEvents` client means that client reads too slowly. |
| `announcer.plays` | count | Voice announcement playbacks started since comms start. |
| `announcer.frame_drops` | count | Announcement and cue frames that were not queued: the playback buffer was full, no playback stream could take them (for example with a missing headset under ROAPI), or the node was transmitting, for the headset or for a radio device (nothing is queued during TX). |
| `announcer.cue_plays` | count | Link alert cues (no-peers / restored) started since comms start. |
| `gpio_selector.transitions` | count | Accepted hardware selector position changes. **Includes the one boot-time selection** — the selector emits the initial switch position at start, which counts as a transition, so a fresh daemon shows `transitions >= 1` even before the operator has touched the switch. |
| `gpio_selector.held_glitches` | count | Selector edge wakeups where zero or multiple pins were active and the previous selection was held. |

#### `comms.link_watch`

The link watcher polls batman-adv neighbours every 2 s. It refuses PTT
while the node has no live neighbour and plays a "restored" cue after a
long outage. While a radio device is connected (ROAPI), PTT is not
refused, because the device hears the node; the device's own talks are
never refused for this. With comms down or no watcher wired it reads
`state: "unknown"` and zeros. The watcher is rebuilt on every comms
start, so every counter here and `last_outage_ns` restart from zero
after any comms restart.

| Field | Unit | Meaning |
|---|---|---|
| `state` | string | `unknown` (no successful probe yet, or comms is down or no watcher is wired), `connected` (at least one live neighbour), or `isolated` (no live neighbour; PTT is refused when the no-peers block is on and no radio device is connected). |
| `live_neighbors` | count | Direct neighbours seen within the peer timeout at the last good probe. |
| `reachable_nodes` | count | Mesh nodes reachable through those neighbours at the last good probe. |
| `transitions` | count | State changes since the current comms start. Rapid growth means a flapping link. |
| `probe_errors` | count | Neighbour probes that failed (for example `batctl` missing or erroring, or a batctl cache older than the peer timeout because a refresh is wedged). The state is held across a failure, and PTT is never refused on one. |
| `ptt_blocked` | count | PTT presses refused because the node was isolated. |
| `restored_cues` | count | Restored cues played since the current comms start. |
| `restored_dropped` | count | Restored cues abandoned before they played: the channel stayed busy for more than 30 s after the link returned, the link dropped again while the cue waited, or the restored tone was turned off meanwhile. |
| `last_outage_ns` | nanoseconds | Duration of the most recent completed outage; 0 if none yet. |

#### `comms.roapi`

Radio over API (ROAPI) lets one external radio device exchange voice with
the mesh, and with the headset at the node, over one stream. A **talk** is
one transmission. The **device's talk** goes from the radio device to the
mesh and the headset. A **node talk** goes to the device: a talk group of
the mesh, or the headset.

The object is all zero, with `enabled: false`, when there is no ROAPI
engine: comms is off, `comms.roapi.enable` is false, or the control source
or `comms.bluetoothPtt.enable` rules ROAPI out (the log warns about that).
The counters start at zero at every comms start, so a restart of comms
resets them. A frame is 20 ms of audio, 50 a second.

| Field | Unit | Meaning |
|---|---|---|
| `enabled` | bool | `true` while comms runs with ROAPI active. It says nothing about a device. |
| `connected` | bool | `true` while a device holds the session: from just before the node sends it `Ready` until the session ends. One device at a time. |
| `sessions` | count | Times a device took the session. It includes a device that was then turned away for asking for a talk group that does not exist, or whose `Ready` could not be sent. Rising steadily means a device that keeps reconnecting. The log says why a session ended (`roapi: device left`); one that ended before `Ready` shows only at debug level (`roapi: stream refused`, or `roapi: device refused` for a second device). |
| `sessions_refused` | count | Devices turned away because another device held the session. A refusal before that point is **not** counted: no token or a wrong one, no `Hello` or a bad one, comms off or ROAPI not available, or the engine stopping. |
| `device_talks` | count | Talks that the device was granted. A second request during a granted talk is not a new talk. |
| `mesh_talks` | count | Node talks of a talk group of the mesh that the node started to the device. |
| `headset_talks` | count | Node talks of the headset that the node started to the device. |
| `refused_busy` | count | The device's requests to talk refused because the mesh was talking (`remote_rx_active`), the node was still sending the device a talk, or the node held the transmission. |
| `refused_time_limit` | count | Requests refused because an earlier talk ran into the time limit and the device has sent no `TalkEnd` since. Rising means the device's radio has not gone quiet, or its program does not report that it has. |
| `refused_not_permitted` | count | Requests refused because no talk group on the node has sending turned on. |
| `frames_from_device` | count | Audio frames received from the device, including those that were dropped afterwards. |
| `frames_to_device` | count | Audio frames queued for the device, including those that `dropped_queue_full` removed again. |
| `dropped_not_granted` | count | Frames from the device outside a granted talk, or with another talk's number. A few after a refused or stopped talk are frames that were already on the way. |
| `dropped_rate` | count | Frames from the device that came faster than real time: more than 25 at once, or more than 50 a second for long enough to use up that allowance. |
| `dropped_size` | count | Frames from the device that were not 1920 bytes (20 ms of 16-bit, 48 kHz, mono). Any value means the device's program is wrong. |
| `dropped_queue_full` | count | Frames for the device thrown away, oldest first, because 10 (200 ms) were already waiting to be sent to it. |
| `dropped_headset` | count | Times a frame of the device's talk cost the headset audio: no playback stream could play it (receive is off on every talk group, or no stream runs), or 10 were already waiting and the oldest went. Not counted without a headset (`none` source, or a missing headset). |
| `encode_errors` | count | Frames from the device that Opus could not encode, so they did not reach the mesh. A failure to send the encoded packet is **not** counted anywhere; it is logged at debug level (`comms: RTP send failed`). |
| `time_limits` | count | Talks that the engine stopped at the time limit (`comms.roapi.maxTalkSeconds`, default 60 s), the device's and node talks together. With a device connected the headset also has its own limit of the same length, which can end a headset talk first; that is not counted here (log: `comms: talk of the headset has reached its limit`). |

A talk of the device that ends because no audio came for 500 ms has no
counter.

#### `comms.ports[*]`

One entry per configured multicast talk group. The slice order mirrors
`CommsRuntime.Ports`.

With ROAPI active the radio device has a jitter buffer of its own per
port, next to the speaker's. `jitter.*` and `playback_underruns` are
always about the speaker's. `rx_pushed` and `rx_push_rejected` follow the
speaker's buffer while the headset is there. Without a headset they follow
the device's buffer while a device is connected, and with neither nothing
is pushed: `rx_pkts` rises while `rx_pushed` does not. That is not loss;
there is nobody to hear the packet.

| Field | Unit | Meaning |
|---|---|---|
| `address` | string | Multicast group address (e.g. `239.0.0.1`). |
| `port` | int | UDP port. |
| `qos_dscp` | int (0-63) | DSCP the kernel actually holds on this port's RTP sender socket, read back once at socket build time (RTCP carries the same marking). 46 = EF (default, WMM AC_VI on the mesh), 48 = CS6 (AC_VO). 0 = unmarked: `comms.dscp: 0`, a receive-only port, or a marking failure — see the QoS heuristic below. |
| `qos_so_priority` | int | Kernel `SO_PRIORITY` read-back for the same socket. `256 + qos_dscp>>3` (e.g. 261 for EF) when fully applied — the 802.1d passthrough range that pins the WMM access class on the first hop. A value of 0-6 with a nonzero `qos_dscp` means the `SO_PRIORITY` setsockopt failed (missing CAP_NET_ADMIN) and the socket runs TOS-only; batman-adv still derives the class from the IP header on every hop. |
| `send_enabled` | bool | Runtime toggle — if `false`, the TX path skips this talk group. |
| `receive_enabled` | bool | Runtime toggle — if `false`, incoming RTP is not pushed into the jitter buffer. |
| `playback_underruns` | count | Packets for the speaker that could neither be decoded nor be covered by PLC (packet loss concealment), so silence was played. A packet that fails to decode but is covered is not counted. |
| `rx_pkts` | count | Monotonic count of successful `ReadFromUDP` returns on this port's receive socket (packets the kernel handed userspace). |
| `rx_loopback` | count | Packets dropped by the loopback filter (own-IP suppression) before reaching the RTP parser. |
| `rx_parse_errs` | count | Packets that failed `rtp.ParseIncoming`. Sustained nonzero deltas indicate a non-RTP sender aliasing the port. Only counted while the port is receive-enabled — muted ports discard packets before parsing, so a muted port always shows a zero delta here regardless of traffic. |
| `rx_pushed` | count | Packets that `PushWithSSRC` accepted into the jitter buffer. In a healthy stream on a receive-enabled port, `rx_pushed ≈ rx_pkts - rx_loopback - rx_parse_errs`, except with ROAPI while neither a headset nor a device is there (see above). Accepted does not mean played: while the node or the radio device transmits, what arrives may be thrown away unplayed. |
| `rx_push_rejected` | count | Packets that `PushWithSSRC` rejected as stale-cursor, duplicate, overflow, or oversized (payload larger than the RFC 6716 1275-byte frame cap — a conforming Opus sender never produces these). A sustained nonzero delta with `jitter.ssrc_resets` flat indicates a consumer-side cursor-advance bug, sender reordering, or a non-Opus sender aliasing the port. |
| `web_popped_skipped` | count | `webPlayoutLoop` observed the jitter buffer advancing past a missing sequence number (only happens when the buffer is half-full of out-of-order packets). Zero on the portaudio playout path. |
| `jitter.overflows` | count | Incoming packets rejected because the jitter buffer was full. Sustained non-zero deltas across snapshots mean the receiver is behind the sender or the network is bursting. |
| `jitter.ssrc_resets` | count | Mid-stream SSRC transitions the jitter buffer handled by resetting. High values (multiple per minute) suggest multiple talkers or sender restarts. |
| `jitter.idle_resets` | count | Gap-driven buffer resets (same SSRC, silence longer than the idle threshold). |
| `jitter.gap_runs_1` | count | Contiguous sequence-gap runs of length 1 frame (~20 ms) observed at the jitter buffer's skip-missing branch. Each run is counted exactly once at the skip point, not once per skipped frame. **The speaker's buffer reaches that branch only when 16 or more packets wait behind the missing one.** With fewer, speaker playout covers a missing frame and moves on without counting it, so zero in all `gap_runs_*` does not show that nothing was lost. (The radio device's buffers, which the FEC adapter reads without a headset, count a gap as soon as one packet waits behind it.) |
| `jitter.gap_runs_2_5` | count | Gap runs of 2–5 frames (40–100 ms). |
| `jitter.gap_runs_6_10` | count | Gap runs of 6–10 frames (120–200 ms). |
| `jitter.gap_runs_11_20` | count | Gap runs of 11–20 frames (220–400 ms). |
| `jitter.gap_runs_21_50` | count | Gap runs of 21–50 frames (420 ms–1 s). Runs longer than 31 cannot occur at the current `MaxDepth` of 32. |
| `jitter.gap_runs_over_50` | count | Gap runs of 51+ frames (>1 s). Will only fire if `MaxDepth` is raised above 50. |
| `rx_gate.last_mark_unix_nano` | unix-nanoseconds | Timestamp of the most recent Mark call; 0 = never marked. |
| `rx_gate.threshold_ns` | nanoseconds | Half-duplex receive window. Default is 400 ms. |
| `rx_gate.active` | bool | `true` iff `last_mark_unix_nano` is within `threshold_ns` of now. |

### `blos` — BLOS / Tailscale overlay

```json
{
  "running": true,
  "connected_since_unix_ns": 1713614400000000000,
  "backend_state": "Running",
  "peer_count": 4,
  "rx_bytes_total": 1048576,
  "tx_bytes_total": 524288,
  "rx_bps_60s": 1234.5,
  "tx_bps_60s": 678.9,
  "events_dropped": 0
}
```

| Field | Type | Unit | Meaning |
|---|---|---|---|
| `running` | bool | — | `true` when the BLOS manager reports the Tailscale overlay is active. `false` covers both "disabled by config" and "enabled but stopped". |
| `connected_since_unix_ns` | int64 | unix-nanoseconds | Wall-clock time of the first transition to BackendState="Running" in the current enable cycle. 0 when the backend has not reached Running since the last enable. Subtract from `captured_at_start` to compute uptime. |
| `backend_state` | string | — | Mirrors the Tailscale backend state at snapshot time: one of `NoState`, `NeedsLogin`, `NeedsMachineAuth`, `Stopped`, `Starting`, `Running`. Empty when the status worker has never produced a reading. |
| `peer_count` | uint32 | count | Number of Tailscale peers visible to the local node at snapshot time (len of `status.Peer`). |
| `rx_bytes_total` | uint64 | bytes | Sum of `PeerStatus.RxBytes` across all peers — cumulative bytes received since `tailscaled` last started. |
| `tx_bytes_total` | uint64 | bytes | Sum of `PeerStatus.TxBytes` across all peers. |
| `rx_bps_60s` | float64 | bytes/sec | RX rate averaged over the last 60 seconds of samples held by the status worker's rate ring. Zero until the ring has at least two samples. |
| `tx_bps_60s` | float64 | bytes/sec | TX rate averaged over the same 60-second window. |
| `events_dropped` | uint64 | count | Cumulative count of BLOS stream events the daemon dropped because a registered listener's bounded channel was full. A non-zero-and-growing value across successive snapshots indicates a slow consumer of the `StreamBLOSEvents` RPC. |

### `sysupgrade` — firmware upgrade manager

```json
{
  "phase": "idle",
  "last_error": "",
  "current_release_tag": "",
  "current_asset_name": "",
  "capable_reason": "ok",
  "last_check_unix": 1745596800,
  "downloaded_bytes": 0,
  "total_bytes": 0,
  "child_pid": 0,
  "in_progress": false,
  "capable": true
}
```

| Field | Type | Unit | Meaning |
|---|---|---|---|
| `phase` | string | — | Current high-level state: `idle`, `checking`, `downloading`, `verifying`, `ready`, `upgrading`, `failed`, or `unspecified` (only on the zero value). |
| `last_error` | string | — | Most recent error message; empty on the happy path. Populated when `phase` is `failed` or after a transient `checking` failure. |
| `current_release_tag` | string | — | Release tag currently being downloaded/installed, e.g. `v1.8.0`. Empty when no upgrade is in flight. |
| `current_asset_name` | string | — | Asset filename of the in-flight upgrade, e.g. the matching sysupgrade image. Empty when no upgrade is in flight. |
| `capable_reason` | string | — | Short human-readable reason corresponding to `capable`: `ok`, `no /sbin/sysupgrade`, `rootfs is ext4, not squashfs`, `no /overlay mount`, etc. |
| `last_check_unix` | int64 | unix-seconds | Wall-clock time of the most recent successful github fetch, or 0 if the daemon has not contacted github in the current run and the on-disk cache is empty. |
| `downloaded_bytes` | int64 | bytes | Bytes written to the destination file so far during a download. Resets to 0 when the manager returns to `idle`. |
| `total_bytes` | int64 | bytes | Expected size of the asset being downloaded. -1/0 when not yet known. |
| `child_pid` | int32 | pid | PID of the detached sysupgrade child once it has been launched via setsid+nohup. 0 before the runner returns; once non-zero the daemon has handed off control. |
| `in_progress` | bool | — | True while a per-upgrade goroutine or detached sysupgrade child is alive. Useful as a one-field check before deciding whether `phase` is meaningful. |
| `capable` | bool | — | True when all sysupgrade preconditions are satisfied (binary present, squashfs root, /overlay mounted). |

### `audio_mixer` — hardware mixer cache

Last daemon-side reading of the sound card's ALSA mixer (speaker/mic
volume, AGC), cached atomically on every startup apply, `GetAudioMixer`,
and `UpdateAudioMixer`. This is a cache, not live hardware: changes made
out-of-band (alsamixer, VOL+/VOL− buttons) appear only after the next API
read.

| Field | Type | Meaning |
|-------|------|---------|
| `speaker_volume_pct` | int | Last known playback volume percent (0–100). -1 = never read or control absent. |
| `mic_volume_pct` | int | Last known capture volume percent (0–100). -1 = never read or control absent. |
| `agc_known` | bool | Whether the Auto Gain Control switch has been observed at all. When false, `agc_enabled` is meaningless. |
| `agc_enabled` | bool | Last known Auto Gain Control state. When true, the CM108B adjusts capture gain itself and manual mic volume changes may appear ineffective. |

### `wireless` — mesh station rates

Every mesh-point wifi interface with the stations the driver currently
knows (`iw station dump` data via nl80211), read through the same
TTL-bounded wireless cache the API handlers use. Values are therefore at
most `DefaultWirelessCacheTTL` (5 s) old, and the netlink refresh that
fills them is shared with — not added to — the API's own polling. The
section is registered only when the mesh management workers are running
(`alfred.enable`); on a daemon without them the section is absent.

```json
{
  "interfaces": [
    {
      "name": "mesh1",
      "stations": [
        {
          "mac": "9c:ef:d5:f9:80:4d",
          "signal_dbm": -61,
          "signal_avg_dbm": -63,
          "tx_bitrate_kbps": 86700,
          "tx_phy": "he",
          "tx_width_mhz": 40,
          "tx_mcs": 7,
          "tx_nss": 2,
          "rx_bitrate_kbps": 72200,
          "rx_phy": "ht",
          "rx_width_mhz": 20,
          "rx_mcs": 7,
          "rx_nss": 1,
          "tx_retries": 12,
          "tx_failed": 3,
          "inactive_ms": 1500
        }
      ]
    },
    { "name": "mesh0", "stations": [] }
  ]
}
```

| Field | Type | Unit | Meaning |
|---|---|---|---|
| `error` | string | — | Present only when the wifi interface list could not be read (nl80211 failure); `interfaces` is then empty. |
| `interfaces[*].name` | string | — | Linux interface name of a mesh-point (802.11s) interface. AP and station interfaces are not listed. |
| `interfaces[*].error` | string | — | Present only when the station dump for this interface failed; `stations` is then empty and the other interfaces are still reported. |
| `interfaces[*].stations[*].mac` | string | — | Peer MAC, lowercase colon-separated. Empty when the driver returned an address that is not 6 bytes. |
| `…stations[*].signal_dbm` | int32 | dBm | Signal of the last received PPDU from this peer (`NL80211_STA_INFO_SIGNAL`). |
| `…stations[*].signal_avg_dbm` | int32 | dBm | Driver-averaged signal (`NL80211_STA_INFO_SIGNAL_AVG`); the value the mesh admission floor (`mesh_rssi_threshold`) is compared against. |
| `…stations[*].tx_bitrate_kbps` | int32 | kbit/s | Rate the local radio last transmitted to this peer with. When the driver reports no rate attributes this is the plain station bitrate and `tx_phy` is empty. |
| `…stations[*].tx_phy` | string | — | Modulation family of the TX rate: `legacy` (802.11a/b/g), `ht` (n), `vht` (ac), `he` (ax), `eht` (be), or `""` when unknown. S1G/HaLow rates report width 1–16 with `legacy` or `ht` depending on which attributes the driver emits; `mcs` is −1 until the parser learns the S1G attributes. |
| `…stations[*].tx_width_mhz` | int32 | MHz | Channel width the TX rate used: 1/2/4/8/16 (S1G), 20/40/80/160/320; 160 for 80+80. 0 when unknown. |
| `…stations[*].tx_mcs` | int32 | index | MCS of the TX rate. -1 for legacy rates and when not reported. HT indexes are per-stream (`MCS = HT_MCS % 8`, `NSS = HT_MCS/8 + 1`): an HT40 2SS MCS15 link renders as `tx_mcs: 7` with `tx_nss: 2`, while `iw station dump` prints `MCS 15`. |
| `…stations[*].tx_nss` | int32 | count | Spatial streams of the TX rate. -1 when not reported. |
| `…stations[*].rx_bitrate_kbps`, `rx_phy`, `rx_width_mhz`, `rx_mcs`, `rx_nss` | as TX | as TX | The same five fields for the rate the peer last used towards this radio. |
| `…stations[*].tx_retries` | int64 | count | Cumulative frames the driver retransmitted to this peer (`NL80211_STA_INFO_TX_RETRIES`). |
| `…stations[*].tx_failed` | int64 | count | Cumulative frames that exhausted retries to this peer (`NL80211_STA_INFO_TX_FAILED`). |
| `…stations[*].inactive_ms` | int64 | milliseconds | Time since the driver last saw traffic from this peer. |

## Interpretation heuristics for LLM triage

When a snapshot is provided for analysis, apply the following rules of
thumb in order and flag anything that fits.

1. **Encoder behind the budget.** If `comms.enabled` is true and
   `comms.broadcast_encoder.frames_dropped > 0` while
   `comms.broadcast_encoder.tx_enabled` is true, the encode goroutine
   cannot keep up with the 20 ms per-frame budget. Check
   `encode_dur_max_ns` against `20_000_000`. If close or over, the
   daemon is CPU-bound; if well under, the drop is from a transient
   scheduling stall on the encode goroutine.
2. **Capture thread preemption.** `comms.broadcast_encoder.capture_late_count > 0`
   or `capture_gap_max_ns ≫ 20_000_000` means the audio callback thread is
   being preempted. Look for CPU spikes or co-scheduled work.
3. **Mean encode time.** Compute `encode_dur_sum_ns / encode_dur_count`.
   A mean above ~5 ms on a full-sized device is a warning; above ~10 ms
   is a red flag.
4. **Jitter buffer pressure.** `comms.ports[*].jitter.overflows > 0`
   sustained across two snapshots means the receiver is dropping frames
   — either the sender is too fast or the network is bursting.
5. **SSRC churn.** `ssrc_resets` increasing by more than ~1 per minute
   suggests multiple talkers or a sender restart.
6. **Web RX starvation.** `rx_push_drop / rx_push_in > 1%` across two
   snapshots means the browser client is not draining received audio
   fast enough.
7. **Goroutine leak.** `runtime.num_goroutine` rising monotonically
   across successive snapshots is almost always a leak. Cross-reference
   with `/debug/pprof/goroutine` if pprof is enabled.
8. **GC pressure.** `runtime.gc_pause_last_ns > 20_000_000` (20 ms)
   means the most recent GC pause straddled an audio frame boundary and
   may have caused a stutter.
9. **RX push rejection.** `comms.ports[*].rx_push_rejected` increasing
   across two snapshots while `jitter.ssrc_resets` and `jitter.idle_resets`
   stay flat means packets are being rejected by the jitter buffer as
   stale-cursor — typically a sign of a consumer-side cursor-advance bug
   or severe sender reordering. Cross-reference with
   `comms.ports[*].rx_pkts` (did the kernel actually deliver the packets?)
   and `comms.ports[*].web_popped_skipped` (did `webPlayoutLoop` advance
   the cursor past a gap?).
10. **RX loss topology.** The `jitter.gap_runs_*` buckets distinguish
    isolated packet loss from contiguous burst loss. Read them with the
    limits under `jitter.gap_runs_1`: on a node with a speaker they count
    only gaps with 16 or more packets waiting behind, and without a
    headset under ROAPI they stand still. A distribution
    weighted in `gap_runs_1` and `gap_runs_2_5` indicates short,
    recoverable losses — Opus in-band FEC (LBRR) and RFC 2198-style
    redundant payloads can mitigate these. A distribution weighted in
    `gap_runs_11_20` and higher indicates long contiguous bursts
    (>200 ms) that no bounded-latency FEC scheme can recover; this is
    typical of WiFi broadcast/multicast on interference-prone links
    and usually means the mitigation has to be masking (longer jitter
    buffer, PLC) rather than recovery. Always read these buckets
    alongside `rx_pkts` so you know the absolute scale. **Note:** the
    FEC adapter (see `comms.fec_adapter`) already consumes these
    buckets every 2 s and raises `packet_loss_perc` in response to the
    gaps that they count. On a node that plays through a sound card that
    is less than what was lost, so a low level does not show a clean
    link.
11. **FEC adapter pegged at max.** `comms.fec_adapter.current_level
    == 40` sustained across multiple snapshots with a non-zero
    `transitions` count means the controller has raised the level
    and has not been able to drop it back down. Cross-reference
    `comms.ports[*].jitter.gap_runs_*`: if the higher-length buckets
    (`11_20`, `21_50`, `over_50`) are contributing most of the loss,
    the controller is doing the right thing but FEC has hit its
    useful ceiling — consider widening the jitter buffer or
    diagnosing the RF environment. If only the short buckets (`1`,
    `2_5`) are contributing, the controller is behaving correctly
    for a lossy-but-recoverable channel, and the level follows the gaps
    that are counted. A non-zero `comms.fec_adapter.write_errors`
    delta across snapshots means the encoder rejected a
    `SetPacketLossPerc` call — that should never happen in production
    and indicates the codec is in a bad state.
12. **Comms disabled but expected.** If the user reports a broken PTT
   workflow but `comms.enabled == false`, the subsystem was either
   disabled in config or failed to start. Check daemon logs for the
   corresponding startup error.
13. **Sysupgrade hung.** `sysupgrade.phase == "upgrading"` and
   `sysupgrade.child_pid > 0` mean the runner has detached the
   sysupgrade child and the daemon is waiting on a reboot. If the
   snapshot worker is still emitting captures with the same PID
   minutes later, the device did not reboot — check the per-asset
   log file under `/tmp/openmanetd/sysupgrade/<asset>.log` on the
   device. `phase == "failed"` with `last_error` mentioning
   `checksum` means the GitHub asset is corrupted or the wrong file
   was matched; `last_error` mentioning `insufficient` indicates
   `/tmp` ran out of space (a 50 MiB image on a 256 MiB tmpfs is
   tight). Cross-reference `sysupgrade.capable` and
   `sysupgrade.capable_reason` to confirm the device should ever
   have been able to flash in the first place.
14. **Voice QoS marking state.** For every Send-enabled port,
   `comms.ports[*].qos_dscp` should equal the configured `comms.dscp`
   (default 46) and `qos_so_priority` should equal `256 + qos_dscp>>3`
   (261 at the default). `qos_dscp == 0` on a Send-enabled port while
   `comms.dscp` is nonzero means the marking setsockopt failed at
   startup — voice is riding best-effort; check daemon logs for
   "QoS marking". A nonzero `qos_dscp` with `qos_so_priority` in 0-6
   means TOS-only marking (`SO_PRIORITY` was refused, typically missing
   CAP_NET_ADMIN): batman-adv hops still classify correctly from the IP
   header, but a socket egressing a wlan directly would not. If voice
   latency under load is the complaint and these fields read 0, fix
   marking before tuning anything else — an unmarked voice stream
   queues behind bulk traffic in the WMM best-effort class on every
   hop.
15. **"No audio heard" triage order.** Before suspecting the jitter
   buffer or playback path, check `audio_mixer.speaker_volume_pct` — a
   value at or near 0 means the hardware mixer is turned down. -1 means
   the daemon has never touched the mixer (no `comms.audio` config and
   no API call), so the hardware may be at any level. With ROAPI, check
   for a missing headset (heuristic 23), and note that the speaker does
   not play the mesh while the radio device transmits (where the port has
   sending on).
16. **"Mic too quiet / too hot" with `agc_enabled: true`.** The CM108B's
   AGC overrides manual capture gain; toggle AGC off via
   `UpdateAudioMixer` before tuning `mic_volume_pct`.
17. **Selector wiring health.** A steadily rising
   `comms.gpio_selector.held_glitches` with flat
   `comms.gpio_selector.transitions` indicates a stuck or miswired
   selector (multiple pins grounded, or a floating line) — the
   operator's switch turns are being ignored. Occasional held-glitches
   during transitions are normal rotary behavior (the wiper bridges two
   contacts briefly as it turns). Cross-check `comms.active_talkgroup`
   against the physical switch position; remember `transitions` starts
   at 1 on a fresh boot (the selector emits the initial position as a
   transition), so `transitions == 1` with zero held-glitches since
   boot is healthy, not stuck.
18. **Announcement audibility.** `comms.announcer.plays` rising with
   `comms.announcer.frame_drops` near zero is healthy. A burst that
   coincides with a transmission is expected (talk group changed during
   TX). Sustained `frame_drops` while idle means
   the playback buffer is contended — check whether the active port's
   stream is running (`comms.ports[*].receive_enabled`), and with ROAPI
   whether the headset is missing (heuristic 23).
19. **2.4 GHz link fell back to HT.** On a `mesh1` (batmesh1) station,
   `wireless.interfaces[*].stations[*].tx_phy` of `"ht"` or
   `tx_width_mhz` of 20 while `signal_dbm` is above −70 means the HE40
   configured by setup did not negotiate: the peer lacks HE, the two
   radios disagree on width, or `noscan` is missing on one side. Expect
   roughly a third of the ~100 Mbps ceiling the batmesh1 tuning targets.
   Compare `htmode` on both nodes before touching anything else. A
   `mesh0` (HaLow) station at 1–16 MHz is normal whichever of
   `legacy`/`ht` it reports.
20. **Rate/RSSI mismatch.** `tx_mcs ≤ 2` with `signal_dbm > −70` on an
   `he` or `ht` link means rate control is backing off for interference
   or retries, not distance. Read `tx_retries` and `tx_failed` deltas
   across two snapshots: rising `tx_failed` with a strong signal points
   at a hidden node or a co-channel neighbor, not at range.
21. **Admission floor at work.** A station with `signal_avg_dbm` below
   the configured `mesh_rssi_threshold` (−80 by default) that persists
   across snapshots is a peering that predates the threshold write;
   `inactive_ms` growing without bound means the peer is gone and the
   plink will time out on its own.
22. **Link watcher disagrees with the mesh.** `comms.link_watch.ptt_blocked`
   rising while the Topology page lists neighbours is a detector problem,
   not a radio one: check `probe_errors` (probe failing) and
   `live_neighbors` (0 despite visible neighbours). `restored_dropped > 0`
   means a restore cue was skipped: the channel stayed busy for 30 s after
   the restore, or the link dropped again (or the tone was turned off)
   before it could play. `transitions` climbing quickly with a small
   `last_outage_ns` is a flapping link.
23. **Headset missing under ROAPI.** `comms.roapi.enabled` true with
    `control_source` `openvlm` or `nanoptt`, and
    `comms.broadcast_encoder.last_capture_ns` at 0 (or not advancing)
    across snapshots, means no sound card is delivering: the node runs
    without its headset and tries again after a wait of 10 s. The bridge
    between radio and mesh goes on. The log line
    `comms: no headset; the node goes on without one` says why.
24. **Radio device audio faults.** Compare deltas of `comms.roapi.*`.
    Rising `dropped_rate` means the device sends faster than real time.
    Rising `dropped_queue_full` means its link or program is too slow to
    take what the node sends. Rising `dropped_headset` means the headset
    plays slower than the radio talks (or the frames arrive in bursts of
    more than the 10 that can wait), or no talk group has receive on.
    Rising `refused_busy` while nobody is heard on the mesh points at the
    node's own PTT being held, or at a node talk that the device is still
    receiving.

## Skew note

The snapshot framework reads each atomic counter one at a time. Between
the first atomic load and the last, the system keeps running — so
derived values that combine multiple counters (e.g. `encode_dur_sum_ns /
encode_dur_count`) may be off by one frame. The window is bounded
exactly by `captured_at_end - captured_at_start`, typically a few
microseconds — though it can reach milliseconds on a cold `wireless`
cache, where the first `Refresh` after the 5 s TTL walks netlink under
the registry mutex. The skew concerns counters that are compared with each
other inside one snapshot. A monotonic counter that differs between two
snapshots has really moved, also by 1.

No lock is added for capture, to keep the audio hot paths untouched.
Where a value already lives behind a mutex (`comms.roapi.connected`), the
capture takes it for a few field reads.

## Reusability

The `internal/instrumentation` package is self-contained and imports
only the Go standard library and zerolog. It can be lifted wholesale
into another repository — only the producer-side `Snapshotter` adapters
(in `internal/comms` and `internal/blos`) need to be adapted to the new
domain. See the package GoDoc for the contract.

For silent transmissions, compare `comms.broadcast_encoder.capture_peak` and `pre_encode_peak`. Low values in both locate the problem before Opus; a strong capture peak with a low pre-encode peak points to gain attenuation. Strong pre-encode peaks with quiet decoded packets require encoder/transport investigation. These peaks do not measure speech intelligibility and reset at the next PTT cycle.
