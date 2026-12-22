package roapi

import "time"

const (
	// quietAfter is how long a source must go without voice for its talk to be over, both
	// by its frames and by the clock. That ends the talk, or the mute if the talk was cut
	// off before.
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
	heard  time.Time // when the last voice came out of the source
	// quiet adds up the frames without voice since then. A frame that was not asked for
	// does not count, so the time that the engine stalls is not taken for quiet. A late
	// tick asks for several frames at once, so by the clock less time may have passed.
	quiet  time.Duration
	talker Talker
	// muted keeps a source from opening a talk. It is set when a talk is cut off, by
	// the time limit or by the headset, and lasts until that talk is over: the device
	// should not get the rest of a sentence as a talk of its own, and a source that
	// never stops should not hold the radio.
	//
	// A muted source is asked for every frame that is due, whoever else talks, and it is
	// never told to drop what it holds. After a Discard a source has no voice for a
	// while, which would look like the end of the talk.
	muted bool
}

// over reports whether v has been without voice for long enough that its talk has ended.
func (v *voice) over(now time.Time) bool {
	return v.quiet >= quietAfter && now.Sub(v.heard) >= quietAfter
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

// discardWaiting drops everything that the sources hold, except for muted ones.
func (d *downlink) discardWaiting() {
	for i := range d.voices {
		if !d.voices[i].muted {
			d.voices[i].source.Discard()
		}
	}
}

// listen takes one frame from v and decides what it means for the talk.
func (l *loop) listen(v *voice, now time.Time) {
	d := &l.downlink

	// Everyone waits for the end of the device's talk, and a talk group for the end of
	// any other talk too. Asking for the frame would decode sound that nobody is going
	// to hear, so only a muted source is asked.
	waits := l.uplink.granted || d.talking != nil && d.talking != v && v.talker != TalkerHeadset
	if waits && !v.muted {
		v.source.Discard()

		return
	}

	kind := v.source.Next(d.pcm[:])

	v.quiet += frameInterval
	if kind == FrameVoice {
		v.quiet, v.heard = 0, time.Now()
	}

	switch {
	case v.muted:
		if v.over(now) {
			v.muted = false
			v.source.Discard() // as at any end of a talk, see closeNodeTalk
		}
	case d.talking == v && v.over(now):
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
	if l.stalled {
		return // the device may not know of the talk
	}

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

// cutNodeTalk ends a talk that would have gone on, if there is one, and mutes its source.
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
	// take the first frames of a quick reply for old ones. If the talk was cut off, it
	// goes on, and its source has to wait for this until the mute ends.
	if !d.talking.muted {
		d.talking.source.Discard()
	}

	d.talking = nil

	l.send(NodeMessage{Kind: KindTalkEnd, TalkID: d.id, Reason: reason})
	l.engine.setTalker(l.session, TalkerNobody)
}
