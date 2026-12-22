package comms

import (
	"fmt"
	"sync/atomic"

	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/openmanet/openmanetd/internal/comms/rtp"
	"github.com/openmanet/openmanetd/internal/config"
)

// This file joins the radio device behind ROAPI to the node's audio: the voice of the
// mesh and of the headset on its way to the device, and the device's voice on its way to
// the headset. Its voice for the mesh takes sendDeviceFrame.

// How many frames wait before a queue plays. The microphone delivers steadily, so a frame
// can go on at once. The device's voice comes over a network.
const (
	micStartFrames     = 1
	speakerStartFrames = 3
)

// radioPath is the audio state that exists only while ROAPI is active; rt.radio is nil
// otherwise. Each receive-capable port has a jitter buffer and a decoder for the device
// as well, see PortChannel.
type radioPath struct {
	mic     *roapi.FrameQueue // headset to device; filled on the encoder's goroutine, read by the engine
	speaker *roapi.FrameQueue // device to headset; filled by the engine, read by the playback callbacks

	// Who listens. What nobody reads is not filled: a jitter buffer without a reader
	// overflows and loses its place, and a queue without one keeps old sound.
	deviceOn  atomic.Bool // written by setDeviceOn
	headsetOn atomic.Bool // written by setHeadsetOn
}

// newRadioPath builds the audio state for ROAPI, with neither a device nor a headset yet.
// It gives each receive-capable port its second jitter buffer and decoder, so it must run
// before the receive loops.
func (*CommsConfig) newRadioPath(rt *CommsRuntime) (*radioPath, error) {
	for _, pc := range rt.Ports {
		if pc.Receiver == nil {
			continue
		}

		dec, err := newPortDecoder()
		if err != nil {
			return nil, err
		}

		pc.radioDecoder = dec
		pc.radioJitter = rtp.NewCatchUpBuffer(rtp.PrebufferPackets, rtp.MaxDepth)
	}

	return &radioPath{
		mic:     roapi.NewFrameQueue(micStartFrames),
		speaker: roapi.NewFrameQueue(speakerStartFrames),
	}, nil
}

// setUpRoapi builds what ROAPI needs in rt, if it is active: the audio paths and the
// engine. It also restores the saved talk group. Run starts the engine.
//
// It must run before SetDefault: from then on handlers read rt.radio and rt.Roapi without
// a lock, and a device can connect. Until Run it waits for the engine. Should Start end
// before that, stopRoapi ends the session.
func (cfg *CommsConfig) setUpRoapi(rt *CommsRuntime) error {
	if !cfg.roapiActive() {
		return nil
	}

	radio, err := cfg.newRadioPath(rt)
	if err != nil {
		return fmt.Errorf("comms: failed to set up Radio over API: %w", err)
	}

	rt.radio = radio
	rt.Roapi = roapi.New(roapi.Deps{
		Log:       cfg.Log,
		Headset:   cfg.headsetSource(rt),
		Speaker:   cfg.headsetSpeaker(rt),
		Mesh:      cfg.meshSources(rt),
		MeshBusy:  func() bool { return cfg.isReceivingRemote(rt) },
		CanSend:   func() bool { return cfg.deviceMaySend(rt) },
		Claim:     func() bool { return rt.claimTx(talkerDevice) },
		Release:   func() { rt.releaseTx(talkerDevice) },
		Send:      func(pcm []int16) error { return cfg.sendDeviceFrame(rt, pcm) },
		Connected: rt.setDeviceOn,
		MaxTalk:   cfg.RoapiMaxTalk,
	})
	rt.deviceConnected = func() bool { return rt.Roapi.Status().Connected }

	cfg.restoreTalkgroup(rt)

	return nil
}

// stopRoapi ends the session of a radio device with roapi.ErrStopped and refuses every
// later one. After Run there is nothing left to do, because the engine has done it.
func (rt *CommsRuntime) stopRoapi() {
	if rt.Roapi != nil {
		rt.Roapi.Stop()
	}
}

// setDeviceOn says whether a device listens. It first drops what waits for one, so that
// a device never hears what was said before it came.
func (rt *CommsRuntime) setDeviceOn(on bool) {
	for _, pc := range rt.Ports {
		if pc.radioJitter != nil {
			pc.radioJitter.Flush()
		}
	}

	rt.radio.mic.Clear()
	rt.radio.deviceOn.Store(on)
}

// setHeadsetOn does the same for the headset and what waits for its speaker.
func (rt *CommsRuntime) setHeadsetOn(on bool) {
	for _, pc := range rt.Ports {
		if pc.Jitter != nil {
			pc.Jitter.Flush()
		}
	}

	rt.radio.speaker.Clear()
	rt.radio.headsetOn.Store(on)
}

// buffersRead says which of a port's two jitter buffers have a reader: Jitter, which the
// speaker or the browser plays, and radioJitter. Without ROAPI there is only Jitter, and
// it is filled whether anyone reads it or not.
//
// RxPushed and the FEC adapter follow Jitter while it is read, and otherwise radioJitter.
func (rt *CommsRuntime) buffersRead() (jitter, radioJitter bool) {
	if rt.radio == nil {
		return true, false
	}

	return rt.radio.headsetOn.Load(), rt.radio.deviceOn.Load()
}

// canSend reports whether voice from this node can reach the mesh: transmitting is
// allowed, and at least one talk group has sending turned on.
func (cfg *CommsConfig) canSend(rt *CommsRuntime) bool {
	if !cfg.transmissionAllowed() {
		return false
	}

	for _, pc := range rt.Ports {
		if pc.SendEnabled.Load() && pc.RTPSess != nil {
			return true
		}
	}

	return false
}

// deviceMaySend is canSend for the engine, which ends the device's talk when it turns
// false. SelectTalkGroup turns every other talk group off before it turns the new one on.
// With selectMu held that moment cannot be seen, so a talk goes on in the new group.
func (cfg *CommsConfig) deviceMaySend(rt *CommsRuntime) bool {
	rt.selectMu.Lock()
	defer rt.selectMu.Unlock()

	return cfg.canSend(rt)
}

// ─── Mesh to device ──────────────────────────────────────────────────────────

// meshSource is the voice of one talk group for the device. Only the engine's goroutine
// uses it, and with it the port's radioDecoder.
type meshSource struct {
	cfg       *CommsConfig
	port      *PortChannel
	talkgroup int
	concealed int // frames in a row without a packet
}

// meshSources returns one source for each receive-capable talk group.
func (cfg *CommsConfig) meshSources(rt *CommsRuntime) []roapi.Source {
	sources := make([]roapi.Source, 0, len(rt.Ports))

	for _, pc := range rt.Ports {
		if pc.radioJitter == nil {
			continue
		}

		// 0, no talk group, for a port outside the plan.
		talkgroup, _ := config.TalkGroupChannel(pc.cfg.Port)
		sources = append(sources, &meshSource{cfg: cfg, port: pc, talkgroup: talkgroup})
	}

	return sources
}

// Talkgroup implements roapi.Source.
func (s *meshSource) Talkgroup() int { return s.talkgroup }

// Next implements roapi.Source.
func (s *meshSource) Next(pcm []int16) roapi.FrameKind {
	jitter := s.port.radioJitter

	if !s.port.ReceiveEnabled.Load() {
		jitter.Flush() // or it would play when receive is turned on again

		return roapi.FrameNone
	}

	// The engine makes up for a stall only in part, so stalls add up to a backlog. This
	// is the one place where a source drops voice of its own accord. Left alone, the
	// buffer would overflow and give nothing but concealment, which ends the talk.
	jitter.CatchUp()

	// Nothing counts a packet that cannot be decoded. PlaybackUnderruns is the speaker's.
	kind, _ := s.cfg.decodeOrConceal(s.port.radioDecoder, jitter, &s.concealed, pcm)

	return kind
}

// Discard implements roapi.Source.
func (s *meshSource) Discard() { s.port.radioJitter.Flush() }

// ─── Headset to device ───────────────────────────────────────────────────────

// hearMicrophone queues one frame of the headset's talk for the device. It is the
// encoder's OnFrame hook and runs with txMu held, so it only copies.
func (r *radioPath) hearMicrophone(pcm []int16) {
	if r.deviceOn.Load() {
		r.mic.Put(pcm)
	}
}

// headsetSource is the voice of the headset for the device.
type headsetSource struct {
	cfg *CommsConfig
	rt  *CommsRuntime
}

// headsetSource returns nil when ROAPI is off or the control source has no headset.
func (cfg *CommsConfig) headsetSource(rt *CommsRuntime) roapi.Source {
	if rt.radio == nil || !cfg.hasLocalAudio() {
		return nil
	}

	return &headsetSource{cfg: cfg, rt: rt}
}

// Talkgroup implements roapi.Source.
func (s *headsetSource) Talkgroup() int { return int(s.rt.ActiveChannel.Load()) }

// Next implements roapi.Source. The headset is heard on the radio under the same
// condition as the device is on the mesh.
func (s *headsetSource) Next(pcm []int16) roapi.FrameKind {
	if !s.cfg.canSend(s.rt) {
		s.Discard()

		return roapi.FrameNone
	}

	if !s.rt.radio.mic.Get(pcm) {
		return roapi.FrameNone
	}

	return roapi.FrameVoice
}

// Discard implements roapi.Source.
func (s *headsetSource) Discard() { s.rt.radio.mic.Clear() }

// ─── Device to headset ───────────────────────────────────────────────────────

// headsetSpeaker plays the device's voice in the headset.
type headsetSpeaker struct{ rt *CommsRuntime }

// headsetSpeaker returns nil when ROAPI is off or the control source has no headset.
func (cfg *CommsConfig) headsetSpeaker(rt *CommsRuntime) roapi.Speaker {
	if rt.radio == nil || !cfg.hasLocalAudio() {
		return nil
	}

	return &headsetSpeaker{rt: rt}
}

// Put implements roapi.Speaker. While no stream plays the device, for example because
// receive is off for every talk group, the frame is dropped, and what waited with it.
// Without a headset there is nobody to play it for, and that does not count as dropped.
func (s *headsetSpeaker) Put(pcm []int16) (dropped bool) {
	queue := s.rt.radio.speaker

	if !s.rt.radio.headsetOn.Load() {
		return false
	}

	dropped = queue.Put(pcm)

	// Looked up after the Put. When receive goes off in between, dropUnheardRadio may
	// have cleared the queue before this frame came.
	if s.rt.radioPort() == nil {
		queue.Clear()

		return true
	}

	return dropped
}

// Finish implements roapi.Speaker.
func (s *headsetSpeaker) Finish() { s.rt.radio.speaker.Finish() }

// radioPort returns the port whose stream plays the device's voice: the active talk
// group's if it is running and receive is on, otherwise the first such port, the order
// that announcements use. It returns nil when there is none. Playback callbacks call it
// for every frame, so it takes no lock and allocates nothing.
func (rt *CommsRuntime) radioPort() *PortChannel {
	activePort := -1

	if ch := int(rt.ActiveChannel.Load()); ch > 0 { // an error for 0 would allocate
		if port, err := config.TalkGroupPort(ch); err == nil {
			activePort = port
		}
	}

	var first *PortChannel

	for _, pc := range rt.Ports {
		if !pc.playbackRunning.Load() || !pc.ReceiveEnabled.Load() {
			continue
		}

		if pc.cfg.Port == activePort {
			return pc
		}

		if first == nil {
			first = pc
		}
	}

	return first
}

// dropUnheardRadio drops what waits for the headset's speaker once receive is off for
// every talk group. It would otherwise play when receive is turned on again. While one is
// still on, it plays there.
func (rt *CommsRuntime) dropUnheardRadio() {
	if rt.radio == nil {
		return
	}

	for _, pc := range rt.Ports {
		if pc.ReceiveEnabled.Load() {
			return
		}
	}

	rt.radio.speaker.Clear()
}

// playRadio decides what the port plays while ROAPI is active. It returns false when that
// is the mesh, and otherwise fills out with the device's voice or with silence.
//
// It runs in the playback callback: no lock that anyone holds while they wait for the
// callback, and never txMu. Only the holder counts, and not Broadcasting, because the two
// can disagree for a moment. A frame that is on its way when the headset claims
// the transmission comes before the start tone, so the wait for the tone covers it.
func (rt *CommsRuntime) playRadio(pc *PortChannel, jitter *rtp.JitterBuffer, out []int16) bool {
	holder := rt.transmitting()

	// The device's voice goes on after its talk until the queue is empty. The mesh waits
	// no longer than that: what arrives meanwhile is dropped, as during the talk.
	if holder != talkerHeadset && rt.radioPort() == pc && rt.radio.speaker.Get(out) {
		jitter.Flush()

		return true
	}

	if pc.ReceiveEnabled.Load() && (holder == talkerNobody || !pc.SendEnabled.Load()) {
		return false
	}

	// Without the Flush, the mesh would come out late after the talk, or not at all once
	// the buffer has overflowed. During the headset's talk everything stays as it is
	// without ROAPI.
	if holder == talkerDevice {
		jitter.Flush()
	}

	zeroInt16(out)

	return true
}
