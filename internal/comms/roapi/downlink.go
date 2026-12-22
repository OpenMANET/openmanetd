package roapi

import "time"

const (
	// quietAfter is how long a source must go without voice to count as quiet. That
	// ends its talk, and it ends its mute.
	quietAfter = 200 * time.Millisecond
	// maxCatchUp is how many frames one tick takes from each source at most.
	maxCatchUp = 5
)

// downlink is the node's side of a session: the voice of the mesh and of the node's
// headset, on its way to the device. Every session gets a new one.
type downlink struct {
	asked    time.Time // the sources have been asked for their sound up to this time
	started  time.Time // when the talk opened
	talking  *voice    // whose talk it is, one of voices; nil without a talk
	voices   []voice   // the headset, if there is one, then the talk groups
	id       uint32    // the number of the talk, kept after its end
	sequence uint32    // the number of the talk's next frame
	pcm      [FrameSamples]int16
}

// voice is a source and what the engine knows about it.
type voice struct {
	source Source
	// quiet adds up the frames without voice since the last one with voice. A frame
	// that was not asked for does not count, so a stall of the engine cannot make a
	// source look quiet.
	quiet  time.Duration
	talker Talker
	// muted keeps a source from opening a talk. It is set when a talk is cut off, by
	// the time limit or by the headset, and lasts until the source has been quiet: the
	// device should not get the rest of a sentence as a talk of its own, and a source
	// that never stops should not hold the radio.
	muted bool
}

func newDownlink(deps *Deps) downlink {
	voices := make([]voice, 0, 1+len(deps.Mesh))

	if deps.Headset != nil {
		voices = append(voices, voice{source: deps.Headset, talker: TalkerHeadset})
	}

	for _, s := range deps.Mesh {
		voices = append(voices, voice{source: s, talker: TalkerMesh})
	}

	return downlink{voices: voices}
}

// carryNodeVoice asks the sources for the sound since the last tick and passes the
// voice of one of them on.
func (l *loop) carryNodeVoice(now time.Time) {
	due := l.downlink.framesDue(now)

	if l.uplink.granted {
		l.downlink.discardAll()

		return
	}

	l.limitNodeTalk(now)

	for range due {
		for i := range l.downlink.voices {
			l.listen(&l.downlink.voices[i], now)
		}
	}
}

// framesDue returns how many frames to take from each source now. It follows the clock,
// because the ticker drops ticks when the engine is late, and one frame per tick would
// leave the rest of the talk late by as much. What maxCatchUp leaves out after a long
// stall is given up.
func (d *downlink) framesDue(now time.Time) int {
	due := max(0, now.Sub(d.asked)/frameInterval) // now is older than a session that began in this tick
	if due > maxCatchUp {
		d.asked = now

		return maxCatchUp
	}

	d.asked = d.asked.Add(due * frameInterval)

	return int(due)
}

// discardAll drops everything that the sources hold. What a muted source did in the
// meantime is not known, so its wait for quiet begins again.
func (d *downlink) discardAll() {
	for i := range d.voices {
		d.voices[i].source.Discard()
		d.voices[i].quiet = 0
	}
}

// listen takes one frame from v and decides what it means for the talk.
func (l *loop) listen(v *voice, now time.Time) {
	d := &l.downlink

	// A talk group that has to wait for the end of someone else's talk. Asking it for
	// the frame would decode sound that nobody is going to hear.
	if d.talking != nil && d.talking != v && v.talker != TalkerHeadset && !v.muted {
		v.source.Discard()

		return
	}

	kind := v.source.Next(d.pcm[:])

	v.quiet += frameInterval
	if kind == FrameVoice {
		v.quiet = 0
	}

	switch {
	case v.muted:
		v.muted = v.quiet < quietAfter
	case d.talking == v && v.quiet >= quietAfter:
		l.closeNodeTalk(ReasonNone)
	case d.talking == v:
		if kind != FrameNone {
			l.sendNodeAudio()
		}
	case kind == FrameVoice:
		l.cutNodeTalk(ReasonNone) // if there is a talk, v is the headset, which may replace it
		l.openNodeTalk(v, now)
		l.sendNodeAudio()
	}
}

// openNodeTalk begins a talk of v. The caller knows that there is none.
func (l *loop) openNodeTalk(v *voice, now time.Time) {
	d := &l.downlink
	d.talking, d.started = v, now
	d.id++
	d.sequence = 0

	if v.talker == TalkerHeadset {
		l.engine.counters.headsetTalks.Add(1)
	} else {
		l.engine.counters.meshTalks.Add(1)
	}

	l.engine.setTalker(l.session, v.talker)
	l.send(NodeMessage{Kind: KindTalkStart, TalkID: d.id, Talkgroup: v.source.Talkgroup()})
}

// sendNodeAudio queues the frame in pcm for the device.
func (l *loop) sendNodeAudio() {
	d, counters := &l.downlink, &l.engine.counters

	if l.session.out.pushAudio(d.id, d.sequence, &d.pcm) {
		counters.droppedQueueFull.Add(1)
	}

	counters.framesToDevice.Add(1)

	d.sequence++
}

// limitNodeTalk cuts off a talk that by now has reached the time limit.
func (l *loop) limitNodeTalk(now time.Time) {
	d := &l.downlink
	if d.talking == nil || now.Sub(d.started) < l.engine.deps.MaxTalk {
		return
	}

	l.engine.counters.timeLimits.Add(1)
	l.engine.deps.Log.Warn().Bool("headset", d.talking.talker == TalkerHeadset).Dur("limit", l.engine.deps.MaxTalk).
		Msg("roapi: talk to the device stopped at the time limit")
	l.cutNodeTalk(ReasonTimeLimit)
}

// cutNodeTalk ends a talk that would have gone on, and mutes its source.
func (l *loop) cutNodeTalk(reason Reason) {
	if l.downlink.talking != nil {
		l.downlink.talking.muted = true
		l.closeNodeTalk(reason)
	}
}

// closeNodeTalk ends the node's talk and does nothing without one. Every end of a talk
// goes through here, so the device gets exactly one TalkEnd for each.
func (l *loop) closeNodeTalk(reason Reason) {
	d := &l.downlink
	if d.talking == nil {
		return
	}

	// Concealment has moved the source past the end of the talk. Without this, it would
	// take the first frames of a quick reply for old ones.
	d.talking.source.Discard()
	d.talking = nil

	l.send(NodeMessage{Kind: KindTalkEnd, TalkID: d.id, Reason: reason})
	l.engine.setTalker(l.session, TalkerNobody)
}
