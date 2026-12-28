package roapi

import (
	"encoding/binary"
	"time"
)

const (
	// audioStopsAfter is how long a granted talk may go without audio from the device.
	audioStopsAfter = 500 * time.Millisecond
	// frameBurst is how many frames from the device may arrive at once. It covers a
	// stream that was held up for as long as a talk survives without audio.
	frameBurst = 25
)

// uplink is the device's side of a session: its talk, which goes to the mesh and to
// the headset. The zero value is right for a new session.
type uplink struct {
	started   time.Time // when the talk was granted; a new id during the talk does not change it
	lastAudio time.Time // when audio last arrived in this talk; started until then
	limit     rateLimit
	id        uint32              // the device's number for the talk, kept after its end
	granted   bool                // the talk is on, and the device holds the transmission
	blocked   bool                // a talk ran into the time limit, and no TalkEnd has come since
	pcm       [FrameSamples]int16 // the frame being carried, reused for every one
}

// startDeviceTalk answers a TalkStart. During a granted talk it only gives the talk
// a new id. The time limit and the wait for audio go on, or a device could hold the
// mesh for good by starting over and over.
func (l *loop) startDeviceTalk(id uint32) {
	if !l.active {
		return // Ready has not been sent, and nothing may go out before it
	}

	if !l.uplink.granted {
		if reason := l.openDeviceTalk(); reason != ReasonNone {
			l.send(NodeMessage{Kind: KindTalkResult, TalkID: id, Reason: reason})

			return
		}
	}

	l.uplink.id = id
	l.send(NodeMessage{Kind: KindTalkResult, TalkID: id, Granted: true})
}

// openDeviceTalk takes the transmission for a new talk, or says why not. Claim comes
// last, because nothing may refuse the talk after it.
func (l *loop) openDeviceTalk() Reason {
	deps, counters := &l.engine.deps, &l.engine.counters

	switch {
	case l.uplink.blocked:
		counters.refusedTimeLimit.Add(1)

		return ReasonTimeLimit
	case !deps.CanSend():
		counters.refusedNotPermitted.Add(1)

		return ReasonNotPermitted
	case l.channelBusy() || !deps.Claim():
		counters.refusedBusy.Add(1)

		return ReasonBusy
	}

	now := time.Now()
	l.uplink.started, l.uplink.lastAudio = now, now
	l.uplink.granted = true

	counters.deviceTalks.Add(1)
	l.engine.setTalker(l.session, TalkerDevice)

	return ReasonNone
}

// channelBusy reports whether someone is being heard whom the device's talk would
// cut off: someone on the mesh, or whoever the node is sending to the device, until
// that talk's TalkEnd. The headset's transmission to the mesh needs no check here,
// because Claim fails while it lasts.
func (l *loop) channelBusy() bool {
	return l.downlink.talking != nil || l.engine.deps.MeshBusy()
}

// carryDeviceAudio passes one frame on to the mesh and to the headset.
func (l *loop) carryDeviceAudio(m DeviceMessage) {
	up, deps, counters := &l.uplink, &l.engine.deps, &l.engine.counters

	counters.framesFromDevice.Add(1)

	if !up.granted || m.TalkID != up.id {
		counters.droppedNotGranted.Add(1)

		return
	}

	if len(m.PCM) != FrameBytes {
		counters.droppedSize.Add(1)

		return
	}

	// A frame that comes too fast is dropped, but it still shows that the talk is on.
	up.lastAudio = time.Now()

	if !up.limit.allow(up.lastAudio) {
		counters.droppedRate.Add(1)

		return
	}

	for i := range up.pcm {
		up.pcm[i] = int16(binary.LittleEndian.Uint16(m.PCM[2*i:]))
	}

	// One lost frame is a gap of 20 ms and no reason to end the talk or to keep it
	// from the headset.
	if err := deps.Send(up.pcm[:]); err != nil {
		counters.encodeErrors.Add(1)
		deps.Log.Debug().Err(err).Msg("roapi: frame from the device not sent to the mesh")
	}

	if deps.Speaker != nil && deps.Speaker.Put(up.pcm[:]) {
		counters.droppedHeadset.Add(1)
	}
}

// endDeviceTalk handles a TalkEnd: the device's radio has gone quiet. That lifts the
// block after a time limit, whichever talk it names, but it ends only the talk it
// names, so that a late one cannot cut off the next talk.
func (l *loop) endDeviceTalk(id uint32) {
	l.uplink.blocked = false

	if id == l.uplink.id {
		l.closeDeviceTalk()
	}
}

// limitDeviceTalk stops a talk that by now has reached the time limit, that nobody hears
// any more because sending was turned off, or that has no more audio.
func (l *loop) limitDeviceTalk(now time.Time) {
	up := &l.uplink

	switch {
	case !up.granted:
	case now.Sub(up.started) >= l.engine.deps.MaxTalk:
		up.blocked = true

		l.engine.counters.timeLimits.Add(1)
		l.engine.deps.Log.Warn().Str("device", l.session.device.Name).Dur("limit", l.engine.deps.MaxTalk).
			Msg("roapi: device talk stopped at the time limit")
		l.stopDeviceTalk(ReasonTimeLimit)
	case !l.engine.deps.CanSend():
		l.stopDeviceTalk(ReasonNotPermitted)
	case now.Sub(up.lastAudio) >= audioStopsAfter:
		l.stopDeviceTalk(ReasonAudioStopped)
	}
}

// stopDeviceTalk ends the granted talk against the device's will and tells it why.
func (l *loop) stopDeviceTalk(reason Reason) {
	l.closeDeviceTalk()
	l.send(NodeMessage{Kind: KindTalkStopped, TalkID: l.uplink.id, Reason: reason})
}

// closeDeviceTalk ends the granted talk and does nothing without one. Every end of a
// talk goes through here, so the transmission is given back exactly once.
func (l *loop) closeDeviceTalk() {
	if !l.uplink.granted {
		return
	}

	l.uplink.granted = false
	l.downlink.discardWaiting() // the ticks did this so far, but the last one was up to 20 ms ago
	l.engine.deps.Release()

	if l.engine.deps.Speaker != nil {
		l.engine.deps.Speaker.Finish()
	}

	l.engine.setTalker(l.session, TalkerNobody)
}

// rateLimit is a token bucket for frames: it holds frameBurst tokens, each frame
// takes one, and one comes back every frameInterval, which makes 50 a second. It is
// stored as the time at which the bucket is full again, so the zero value is a full
// bucket.
type rateLimit struct{ full time.Time }

// allow takes a token. It returns false when there is none.
func (r *rateLimit) allow(now time.Time) bool {
	if r.full.Before(now) {
		r.full = now
	}

	if r.full.Sub(now) > (frameBurst-1)*frameInterval {
		return false
	}

	r.full = r.full.Add(frameInterval)

	return true
}
