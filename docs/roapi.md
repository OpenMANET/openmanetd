# Radio over API (ROAPI)

This is the protocol for device authors. With this page and the proto files you
can write a client without reading openmanetd's source.

The proto files are in the
[OpenMANET protobufs](https://github.com/OpenMANET/protobufs) repository, under
`openmanet/roapi/v1/`:

- `roapi_service.proto`: the service `openmanet.roapi.v1.RoapiService`
- `roapi.proto`: the messages

Words used here: the **node** is the OpenMANET radio that runs openmanetd. The
**device** is your program and the radio it drives. A **talk** is one stretch of
voice from one talker.

## What it is for

ROAPI turns a node into a gateway between another radio network and the mesh. An
example client is `uvpro`, which drives a handheld radio.

- When the device's radio hears someone, the mesh hears them.
- When someone talks on the mesh, the device transmits it.
- A headset at the node keeps working. The headset, the device and the mesh all
  hear each other.

One device can be connected at a time. One talker is carried at a time.

## Connecting

A session is one call of `RoapiService.StreamAudio`, a two-way stream. The device
sends `StreamAudioRequest` messages and receives `StreamAudioResponse` messages.

**Address.** The node's API port, 8087 by default. From a program on the node use
`http://127.0.0.1:8087`. From elsewhere use the node's address. The path of the
call is `/openmanet.roapi.v1.RoapiService/StreamAudio`.

**Transport.** HTTP/2 without TLS (h2c). Two-way streams do not work over
HTTP/1.1, so your client must speak HTTP/2 from the first byte ("prior
knowledge"). To a call over HTTP/1.1 the node answers HTTP 505, which connect-go
reports as `Unknown`, and closes the connection. If it requires a token and yours is
wrong, it answers 401 first. It accepts the Connect and gRPC protocols, so a
ConnectRPC or gRPC library generated from the proto files works.

- **Set no time limit on the call**, neither a deadline nor a timeout of the HTTP
  client. It would end the session in the middle of whatever goes on.
- **Give the session a connection of its own.** When a session is over and your
  end still takes no data about 1.5 s later, the node closes the whole connection,
  with every other call on it.
- The node does not compress what it sends on this stream, because that would cost
  it far more CPU time than all else it does with the audio. It understands a
  device that compresses, but turn compression off if you can.
- **The connection must carry about 820 kbit/s towards whoever listens**: 50 frames
  a second of about 1950 bytes each, and the TCP and IP headers. The other direction
  is nearly idle, because one talker is carried at a time. On a slower connection
  the voice falls further behind with every second of a talk, and heartbeats and
  their answers fall behind with it. Once they are about 15 s late, the node ends
  the session.

Without TLS, the token and the audio are not encrypted by the connection itself.

**Token.** By default the node asks for none: any device that can reach the node's
API port can connect, listen and talk. Whoever runs the node can require an access
token with "Require access token" on the Settings page, or with
`comms.roapi.requireToken` in the config file. Then send it as a request header:

```
Authorization: Bearer <token>
```

- **Let the user of your program enter a token, but do not insist on one.** A node
  that asks for none ignores the header, so a device can always send what it has.
- The node creates the token when comms starts with ROAPI on and a token required.
  It is in the file `roapi.token`, next to openmanetd's `config.yml`
  (`/etc/openmanetd/roapi.token` on a node). Only root can read it. The file
  holds the token and a line break, which is not part of the token.
- A program on the node reads that file. For a device elsewhere, an
  administrator copies the token over by hand.
- **Read the token file at every connection attempt**, if your program runs on the
  node. The token can be replaced, and the file does not exist until a token is
  required.
- The token works for `StreamAudio` and nothing else. While it is required,
  `StreamAudio` accepts nothing else: a normal login is refused.
- If authentication is turned off on the node (`auth.enable: false`), no token
  is needed, whatever the setting says.
- Saving the setting on the Settings page restarts comms, which ends a session. A
  device that connected without a token has to come back with one. After a change in
  the config file, restart openmanetd. Until then a token that is newly required may
  not be loaded yet, and every device is refused.
- To replace the token, delete the file and restart openmanetd.
- If the node cannot create the file, its log says why, and devices are refused
  while the token is required. Make the file by hand then: one line of at least
  32 printable ASCII characters without spaces, in a file of at most 4096 bytes.
  Restart openmanetd afterwards. The node never replaces a file that is there.
- A power cut while the node makes the token can leave a file
  `roapi.token.tmp-…` beside it. It can hold the token; delete it.

**First message.** Send `hello` at once. The node waits 5 s for it. It answers
with `ready`.

**Reconnecting.** When the session is lost or refused, unkey your radio, then try
again after 1 s. Double the wait after each failure, up to 30 s, and start at 1 s
again after a session that opened. Do this after every error, whatever its code.
Most causes go away by themselves or are put right on the node, and the node
cannot tell you when.

## The messages

Each direction is one message type that holds a `oneof`. Ignore any message you
do not know. The node does the same.

### Device to node (`StreamAudioRequest`)

| Field | Type | Contents | Meaning |
|---|---|---|---|
| `hello` | `Hello` | `name`, `version`, `format`, `talkgroup` | Always first, exactly once |
| `talk_start` | `DeviceTalkStart` | `talk_id` | Your radio is hearing someone |
| `audio` | `Audio` | `talk_id`, `sequence`, `data` | One 20 ms frame |
| `talk_end` | `DeviceTalkEnd` | `talk_id` | Your radio stopped hearing them |
| `heartbeat` | `Heartbeat` | `id` | Answer to the node's heartbeat with that `id`. With `id` 0: you have sent nothing else for 5 s |

`Hello` fields:

| Field | Rule |
|---|---|
| `name` | 1 to 32 characters. Shown on the node, and to a second device that is refused |
| `version` | Up to 32 characters. May be empty |
| `format` | `AUDIO_FORMAT_PCM_S16LE_48K_MONO_20MS` |
| `talkgroup` | 0 to 32. See below |

`talkgroup` 0 means "whatever the node has active". **Send 0 unless your device
has a talk group selector of its own.** Any other value selects that group on the
node at every connection, and replaces the choice the operator made. A group that
is not provisioned on the node is refused with `InvalidArgument`.

### Node to device (`StreamAudioResponse`)

| Field | Type | Contents | Meaning |
|---|---|---|---|
| `ready` | `Ready` | `active_talkgroup`, `max_talk` | The session is open |
| `talk_result` | `TalkResult` | `talk_id`, `granted`, `reason` | Answer to your `talk_start` |
| `talk_stopped` | `TalkStopped` | `talk_id`, `reason` | The node ended your talk early |
| `talk_start` | `NodeTalkStart` | `talk_id`, `talkgroup` | Voice from the node begins: key the radio |
| `audio` | `Audio` | `talk_id`, `sequence`, `data` | One 20 ms frame |
| `talk_end` | `NodeTalkEnd` | `talk_id`, `reason` | That voice ended: unkey |
| `heartbeat` | `Heartbeat` | `id` | Comes every 5 s, whatever else the node sends. Send it back at once |

`max_talk` is the longest one talk may last, in either direction. The node
enforces it, so your device does not have to.

Voice from the node is either a mesh talker or the headset at the node. Both look
the same to you. For a headset talk, `talkgroup` is the node's active group.

### Numbering

- `talk_id` is chosen by the side that talks. It counts up from 1 in each
  session. Your numbers and the node's numbers are separate.
- `sequence` counts the frames of one talk, starting at 0. The node does not check
  yours: it takes your frames in the order they arrive.
- The `id` of the node's heartbeats counts up from 1 in each session. Your own
  heartbeats have no number: their `id` is 0, or the one that you answer.

### Reasons (`TalkReason`)

| Value | Meaning |
|---|---|
| `TALK_REASON_UNSPECIFIED` | Granted or ended normally |
| `TALK_REASON_CHANNEL_BUSY` | Someone else holds the channel |
| `TALK_REASON_TIME_LIMIT` | The talk reached the time limit |
| `TALK_REASON_AUDIO_STOPPED` | No audio arrived from you for 500 ms |
| `TALK_REASON_NOT_PERMITTED` | No talk group on the node has sending turned on. Also stops your talk if sending is turned off during it |

## Audio format

The same in both directions:

- 16-bit signed PCM, little-endian
- 48,000 samples per second, mono
- 20 ms per frame: 960 samples, **1920 bytes** in `data`

The node drops a frame of any other length. The session stays open, unless the
whole message is larger than 16 KiB. Send frames as your radio delivers them, one
every 20 ms.

The node's microphone gain is not applied to your audio: your device sets its own
level.

`format` has only this value in this version. A `hello` with an unspecified or
unknown format is refused with `InvalidArgument`.

## A talk in each direction

Your radio hears a handheld:

```
device                                     node
  |-- hello{name, format, talkgroup:0} ---->|
  |<---- ready{active_talkgroup, max_talk} -|
  |                                         |
  |  radio starts receiving                 |
  |-- talk_start{talk_id:1} --------------->|
  |-- audio{talk_id:1, sequence:0} -------->|
  |<------ talk_result{talk_id:1, granted} -|
  |-- audio{talk_id:1, sequence:1} -------->|
  |              ... every 20 ms ...        |
  |  radio goes quiet                       |
  |-- talk_end{talk_id:1} ----------------->|
```

You may send audio straight after `talk_start`, without waiting for
`talk_result`. Nothing is clipped, because the node decides on `talk_start`
before it reads the audio.

Someone talks on the mesh:

```
device                                     node
  |<------- talk_start{talk_id:1, talkgroup}|
  |  key the radio                          |
  |<------------ audio{talk_id:1, sequence:0}
  |<------------ audio{talk_id:1, sequence:1}
  |              ... every 20 ms ...        |
  |<--------------------- talk_end{talk_id:1}
  |  unkey the radio                        |
```

The node ends its talk when the talker has had no voice for 200 ms, or at the
time limit. At the time limit, `talk_end` has the reason `TALK_REASON_TIME_LIMIT`.

When `talk_end` arrives, unkey at once and drop the frames that you have not
played. When a talk ends by itself, this loses no voice: the node sends
`talk_end` at least 200 ms after the last voice, so a queue shorter than that has
played it all, as long as your connection delivers both without extra delay. A
talk that is cut off, by the time limit, by the headset taking over or by the end
of the session, can lose what your queue still holds.

In a pause shorter than 200 ms the node may send no audio. `sequence` does not
skip then. Stay keyed: the talk goes on until `talk_end`.

Frames do not arrive exactly 20 ms apart. After a delay on the node, up to 5 come
at once. Keep a queue that is shorter than 200 ms, and play them at the normal
speed.

If you or your connection are slow, the node keeps at most 10 audio frames (200 ms)
for you and drops the oldest, so `sequence` may skip. The buffers of the connection
come on top of that, and they can hold many seconds of audio. All other messages are
never dropped. If more than 64 of them would have to wait, or the node could not pass
you a message for 15 s, it takes it that you have stopped reading and ends the
session. While those buffers take everything, it notices by your missing answers to its
heartbeats, 20 s after you stopped reading at the latest.

## Refused and ended sessions

The node refuses a session with:

| Situation | Result |
|---|---|
| Wrong or missing token, if the node requires one | HTTP 401, which a Connect or gRPC library reports as `Unauthenticated`. Only the latter, if the node began to require it between your call and your `hello` |
| Comms is off, ROAPI is off, or ROAPI is not available with the control source | `FailedPrecondition`, saying which |
| Comms is on, but could not start or ended by itself | `FailedPrecondition`, `"comms has failed: the node's log has the reason"` |
| Another device is connected | `ResourceExhausted`, `"in use by <name>"` |
| First message is not `hello`, is larger than 16 KiB, or `hello` is invalid | `InvalidArgument` |
| No `hello` within 5 s | `DeadlineExceeded` |
| Comms is starting, also when it restarts | `Unavailable`, `"comms is starting"` |
| Comms is stopping | `Unavailable` |

It ends an open session with:

| Situation | Result |
|---|---|
| Comms stops or restarts | `Unavailable` |
| You sent nothing for 15 s, or the node could not pass you a message for 15 s | `DeadlineExceeded` |
| You have not answered a heartbeat for 15 s | `DeadlineExceeded`, `"a heartbeat had no answer for 15 s: send each one back at once with its id"` |
| A message is larger than 16 KiB | `ResourceExhausted` |
| A message breaks a rule of the proto files, or is cut off | `InvalidArgument` |
| You closed your side of the stream | No error |

Comms restarts when its settings are saved on the node, so expect to reconnect.
Until it runs again, a new call gets `Unavailable`.

The node waits only 1 s for you to take its last messages and the reason. After
that it resets the stream, and you get an error of your library, such as
`Internal`, instead of the reason.

## Rules a device must follow

A radio left keyed blocks its channel for everyone. These rules prevent that.

### Keying your radio

1. **Unkey at once when `talk_end` arrives**, and drop the frames that you still
   hold.
2. **Unkey when the stream ends**, for any reason.
3. **Unkey when no audio has arrived for 500 ms** during a talk from the node. If
   the same talk then goes on, you may key again, but not while your radio is
   receiving. You may also ignore the rest of it.
4. **If your radio was already receiving when a talk from the node started,
   refuse the whole talk.** Do not key later in that talk. There is no message for
   this: send the node nothing about it.
5. **Never send the node audio that came from the node.** If your radio hears its
   own transmission, or a repeat of it, do not pass it back.

### Talking to the node

- **If `talk_result` refuses you as busy** (`TALK_REASON_CHANNEL_BUSY`) and your
  radio is still hearing someone, **send `talk_start` again every 200 ms**, each
  time with a new `talk_id`. A handheld user who starts just before the channel
  goes quiet is then heard late rather than not at all. The node drops the audio
  of a refused talk, so send the audio of the granted `talk_id` from then on.
- **A `talk_start` during a granted talk** is granted too and continues that talk.
  Its `talk_id` replaces the earlier one, and `audio` and `talk_end` must carry it
  from then on. A `talk_end` with the earlier number does not end the talk, which
  then holds the channel until 500 ms have passed without audio. The time limit
  goes on from the first `talk_start` that was granted.
- **`TALK_REASON_NOT_PERMITTED`** means the node cannot send at all. The operator
  has to turn sending on for a talk group. It refuses a `talk_start`, or comes in
  `talk_stopped` when sending is turned off while you talk. The node does not tell
  you when sending is on again, so send a `talk_start` the next time your radio
  hears someone.
- **After `talk_stopped`**, the node no longer uses the audio of that talk.
- **After `TALK_REASON_AUDIO_STOPPED`**, you may send `talk_start` again at once,
  with a new `talk_id`, if your radio still hears someone. The stopped talk needs
  no `talk_end`.
- **After a time limit, send `talk_end` only when your radio has gone quiet.** Do
  not send it just because the node stopped your talk. Until the node gets
  `talk_end`, or you open a new session, it refuses every new talk from you with
  `TALK_REASON_TIME_LIMIT`. Any `talk_end` lifts the block, whatever its
  `talk_id`. The block keeps a stuck squelch from holding the mesh. A repeater that
  keeps its signal up across several speakers is cut off until it drops.

### Keeping the session alive

- **Send every `heartbeat` of the node back at once, with the same `id`.** One comes
  every 5 s, also while someone talks. The node cannot see whether your program still
  reads, so this tells it. It ends the session when a heartbeat has had no answer for
  15 s. An answer counts for all earlier heartbeats too.
- **Send `heartbeat` with `id` 0 when you have sent nothing else for 5 s**, no answer
  either.
- **Drop the session when you have received nothing for 15 s**, then reconnect.
  The node does the same to a silent device. Close the connection too, and do not
  rely on canceling the call. With Go's `net/http` and ConnectRPC, a canceled call
  can go on waiting for the node as long as you send nothing.

## Who may talk

- First come, first served. Your radio carries one talker at a time: you, or one
  voice from the node.
- Your `talk_start` is refused as busy while the mesh is talking on a talk group
  that has sending on, while the headset is transmitting, or while a talk from the
  node is on: from its `talk_start` until its `talk_end`, pauses included.
- After a mesh talk, the channel stays busy for about 0.4 to 0.5 s from the last
  packet, but your `talk_end` comes about 200 ms after the last voice. A
  `talk_start` straight after `talk_end` can therefore be refused as busy although
  nobody talks. Send it again as described above.
- While you talk, the node sends you no voice. Mesh audio that arrives in that
  time is thrown away, not saved for later.
- Among voices on the node's side, the first to speak keeps your radio until it
  ends. The others are dropped, not queued. A headset talk can take over from a
  talk group that the node only receives. You then get `talk_end` and a new
  `talk_start`.
- After a node talk hits the time limit, or a headset talk takes over from a talk
  group, that talker is not sent to you again until they have had no voice for
  200 ms. You do not get the rest of a talk that was cut off.
- If the node's talk group changes while you talk, the rest of your talk goes to
  the new group.

The node's tones, announcements and link alerts are never sent to you.

## Limits

| Limit | Value |
|---|---|
| Devices connected | 1 |
| `hello` must arrive within | 5 s |
| Audio frames from the device | 50 a second, with a burst of 25. More are dropped |
| Length of one talk, either direction | 60 s, set on the node (10 to 600 s). `ready.max_talk` gives the value |
| Your talk ends without audio for | 500 ms |
| The node's talk ends without voice for | 200 ms |
| Heartbeat | from the node every 5 s, from you after 5 s of sending nothing else |
| Session dropped | after 15 s of receiving nothing, of not being able to pass you a message, or of waiting for your answer to a heartbeat |
| Audio frames queued for a slow device | 10 (200 ms), the oldest dropped |
| Other messages queued for a slow device | 64, then the session ends |
| Size of one message from the device | 16 KiB, then the session ends |
| Taking the last messages when a session is over | 1 s, then the stream is reset |

## Who is connected

`RoapiService.GetRoapiStatus` returns whether a device is connected, its name,
version and address, how long it has been connected, and who is talking now. It
names the talker only while a device is connected; otherwise it says
`TALKER_NOBODY`, whoever talks. The call is for the node's web page and takes the
normal login, not the device token.

## Node settings

These are in the node's `config.yml`.

| Key | Default | Meaning |
|---|---|---|
| `comms.roapi.enable` | `false` | Turns ROAPI on. Also on the Settings page. Saving it restarts comms |
| `comms.roapi.requireToken` | `false` | Whether a device needs the [access token](#connecting). Also on the Settings page while ROAPI is on. Saving it there restarts comms. Takes the same values as `bluetooth.managed` below, and any other value counts as `true` too |
| `comms.roapi.maxTalkSeconds` | `60` | Longest talk, kept within 10 to 600 |
| `comms.roapi.talkgroup` | none | Written by the node: the last selected talk group, restored when comms starts. It is written once a selection has stood for 3 s, and when comms stops |
| `bluetooth.managed` | `true` | Whether openmanetd controls the node's Bluetooth adapters. `false`, `no`, `off` or `0` turns this off, `true`, `yes`, `on` or `1` on, in any case. Any other value counts as `true`, and the log warns about it |

Comms itself must be on.

Whether ROAPI is available depends on the control source:

| Control source | With ROAPI on |
|---|---|
| `openvlm`, `nanoptt` | Headset, device and mesh |
| `none` | Device and mesh only. For a gateway with no headset |
| `web`, `roip`, `bs22`, `bluealsa_xevent` | Not available |

ROAPI is also not available when `comms.bluetoothPtt.enable` is `true`, whatever
the control source. Where it is not available, comms runs as usual, logs one
warning and refuses devices. The setting is kept, so changing the control source
back is enough.

### A device that uses the node's Bluetooth adapter

openmanetd normally powers off any Bluetooth adapter it did not turn on itself.
If your program uses the node's adapter, set:

```yaml
bluetooth:
  managed: false
comms:
  roapi:
    enable: true
```

With `managed: false`, openmanetd never touches an adapter. It does not power one
on either, so **your program must power the adapter on itself** each time it
starts. A Bluetooth headset cannot be used on the node in that case. Pairing is a
manual step with `bluetoothctl`.
