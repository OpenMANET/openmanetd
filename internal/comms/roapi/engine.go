package roapi

import (
	"context"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

const (
	// frameInterval is the length of one frame, and the engine's tick.
	frameInterval = 20 * time.Millisecond
	// heartbeatEvery is how often the node sends a heartbeat, whatever else it sends. If it
	// did so only in a quiet moment, a device that has stopped reading could keep the slot for
	// as long as something else goes out to it.
	heartbeatEvery = 5 * time.Second
	// silentAfter is how long the engine waits for any message from the device
	// before it gives the device up.
	silentAfter = 15 * time.Second
	// stalledAfter is how long a message may wait for a device that takes none before the
	// engine gives the device up. The stream handler takes one more than the device does,
	// the one that it cannot send. What counts is the message, not the reading: the
	// connection's buffers can take what the node sends in many seconds of a talk, or in
	// hours without one. unansweredAfter is for a device that has stopped reading meanwhile.
	stalledAfter = 15 * time.Second
	// unansweredAfter is how long a heartbeat of the node may go without an answer before
	// the engine gives the device up. Only the device can say that it still reads.
	unansweredAfter = 15 * time.Second
	// inboundDepth is how many messages from the device may wait for the engine.
	// It is short on purpose: a slow engine then holds the device's stream back
	// instead of collecting old audio.
	inboundDepth = 16
)

// Engine carries voice between one device, the mesh and the headset. Run does the
// work; every other method may be called from any goroutine at any time, also
// before Run started and after it returned.
//
// What the goroutines share is small: the current session, the closed flag, and each
// session's end and talker, all under mu, plus the two channels and the counters.
// mu is never held during a call into Deps or a channel operation. Everything else
// belongs to Run and lives in loop.
type Engine struct {
	inbound  chan delivery
	wake     chan struct{} // tells Run to call follow; one slot covers any number of changes
	current  *Session      // the device that holds the slot, nil without one; protected by mu
	deps     Deps
	counters counters

	mu      sync.Mutex // protects current and stopped, and err, talker and activated of every Session
	stopped bool       // Run is over or about to be, or Stop was called; no new session
}

// delivery is one message from a device, with the session it came in on.
type delivery struct {
	session *Session
	message DeviceMessage
}

// New returns an engine that does nothing until Run is called.
func New(d Deps) *Engine {
	return &Engine{
		deps:    d,
		inbound: make(chan delivery, inboundDepth),
		wake:    make(chan struct{}, 1),
	}
}

// Run serves devices until ctx is done. It blocks. When it returns, the session has
// ended with ErrStopped, Connected(false) was called if Connected(true) was, and
// every later Connect fails with ErrStopped. Call it once.
func (e *Engine) Run(ctx context.Context) {
	l := newLoop(e)
	defer l.stop()

	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-e.wake:
			l.follow()
		case d := <-e.inbound:
			l.follow()
			l.hear(d)
		case <-l.ticker.C:
			now := time.Now() // before hearWaiting, see there

			l.follow()
			l.hearWaiting(l.session)
			l.tick(now)
		case <-l.silence.C:
			l.fallSilent()
		}
	}
}

// Stop ends the session, if there is one, with ErrStopped, and every later Connect fails
// with it too, so that no device waits for an engine that is not there. It is for an engine
// whose Run has returned, where it finds nothing left to do, or never started. To stop one
// that runs, end the ctx of Run: only then does the device get the end of a talk before
// the end of its session.
func (e *Engine) Stop() {
	if last := e.refuseNew(); last != nil {
		last.end(ErrStopped)
	}
}

// Connect gives the slot to a device. It fails with an *InUseError while another
// device holds it, and with ErrStopped once the engine stopped. The caller must
// Close the session when the device's stream ends.
func (e *Engine) Connect(d Device) (*Session, error) {
	s := &Session{engine: e, out: newOutbox(), done: make(chan struct{}), since: time.Now(), device: d}

	if err := e.occupy(s); err != nil {
		e.deps.Log.Debug().Err(err).Str("device", d.Name).Str("address", d.Address).Msg("roapi: device refused")

		return nil, err
	}

	e.wakeUp()

	return s, nil
}

// Status reports who is connected and who talks.
func (e *Engine) Status() Status {
	e.mu.Lock()
	defer e.mu.Unlock()

	s := e.current
	if s == nil {
		return Status{}
	}

	return Status{Device: s.device, ConnectedFor: time.Since(s.since), Talker: s.talker, Connected: true}
}

// MaxTalk is the longest one talk may last, in either direction.
func (e *Engine) MaxTalk() time.Duration { return e.deps.MaxTalk }

// occupy makes s the current session if the slot is free.
func (e *Engine) occupy(s *Session) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.stopped {
		return ErrStopped
	}

	if e.current != nil {
		e.counters.sessionsRefused.Add(1)

		return &InUseError{Name: e.current.device.Name}
	}

	e.current = s
	e.counters.sessions.Add(1)

	return nil
}

// vacate records why s ended and frees the slot. It returns false when s had
// ended before.
func (e *Engine) vacate(s *Session, reason error) bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	if s.err != nil {
		return false
	}

	s.err = reason
	e.current = nil // an open session is always the current one

	return true
}

func (e *Engine) markActivated(s *Session) {
	e.mu.Lock()
	defer e.mu.Unlock()

	s.activated = true
}

func (e *Engine) setTalker(s *Session, t Talker) {
	e.mu.Lock()
	defer e.mu.Unlock()

	s.talker = t
}

// serving returns the current session, nil without one, and whether it is activated.
func (e *Engine) serving() (s *Session, activated bool) {
	e.mu.Lock()
	defer e.mu.Unlock()

	return e.current, e.current != nil && e.current.activated
}

// refuseNew lets no new session in and returns the last one, nil without one.
func (e *Engine) refuseNew() *Session {
	e.mu.Lock()
	defer e.mu.Unlock()

	e.stopped = true

	return e.current
}

func (e *Engine) wakeUp() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// loop is the state that belongs to the goroutine in Run. Nothing else touches it,
// so it needs no lock.
type loop struct {
	engine   *Engine
	session  *Session     // the session being served; may have ended or been replaced already
	ticker   *time.Ticker // runs only while active, so an idle node does not wake 50 times a second
	silence  *time.Timer  // runs while there is a session; restarts with every message from it
	beats    heartbeats   // the node's, and which of them the device has answered
	uplink   uplink       // the device's talk
	downlink downlink     // the node's talk; there is none while the device's is granted
	active   bool         // the session is activated, and Connected(true) was called for it
	stalled  bool         // a message did not fit: the session has ended, and its device gets nothing more
}

func newLoop(e *Engine) *loop {
	l := &loop{
		engine:   e,
		ticker:   time.NewTicker(frameInterval),
		silence:  time.NewTimer(silentAfter),
		downlink: newDownlink(&e.deps),
	}
	l.ticker.Stop()
	l.silence.Stop()

	return l
}

// follow catches up with Connect, Activate and Close. The old session is finished
// completely before anything of the new one is looked at, so a device that
// reconnects at once cannot get mixed up with its own past.
func (l *loop) follow() {
	current, activated := l.engine.serving()

	if l.session != current {
		if l.session != nil {
			l.leave(errClosed)
		}

		l.enter(current)
	}

	if activated && !l.active {
		l.activate()
	}
}

// enter starts serving s, which may be nil.
func (l *loop) enter(s *Session) {
	l.session = s

	if s != nil {
		l.silence.Reset(silentAfter)
	}
}

// activate lets the session's talks begin.
func (l *loop) activate() {
	l.active = true

	// Whatever the sources hold is from before the device was there. Nothing fills
	// them while no device is connected, so once is enough.
	l.downlink.discardWaiting()
	l.engine.deps.Connected(true)

	l.downlink.asked = time.Now() // before the ticker starts, so that its first tick finds a frame due
	l.beats.sent = l.downlink.asked
	l.ticker.Reset(frameInterval)

	l.logDevice().Msg("roapi: device connected")
}

// logDevice begins the log line for the session's device. The device chose its name and
// version, so they are fields and never part of the message.
func (l *loop) logDevice() *zerolog.Event {
	d := l.session.device

	return l.engine.deps.Log.Info().Str("device", d.Name).Str("version", d.Version).Str("address", d.Address)
}

// hear takes one message from a device.
func (l *loop) hear(d delivery) {
	if d.session != l.session {
		return // left over from a session that has ended
	}

	// Any message shows that the device is alive, whatever it says.
	l.silence.Reset(silentAfter)

	switch d.message.Kind {
	case KindTalkStart:
		l.startDeviceTalk(d.message.TalkID)
	case KindAudio:
		l.carryDeviceAudio(d.message)
	case KindTalkEnd:
		l.endDeviceTalk(d.message.TalkID)
	case KindHeartbeat:
		l.beats.answer(d.message.HeartbeatID)
	default:
		// A kind that means nothing coming from a device.
	}
}

// hearWaiting takes the messages that wait already and reports whether any of them
// came from s.
//
// After a stall of the engine, a timer and messages that arrived in good time are
// ready together, and select picks at random. A rule about how long the device sent
// nothing must therefore call this before it judges. It must also judge by the time
// before the call: the stall can happen in here, and what arrives during it is not
// heard until the next call.
func (l *loop) hearWaiting(s *Session) (heard bool) {
	for range len(l.engine.inbound) {
		d := <-l.engine.inbound
		heard = heard || d.session == s

		l.follow()
		l.hear(d)
	}

	return heard
}

// fallSilent ends the session whose 15 s have run out, unless a message from it
// waits. The timer belongs to the session that the loop serves. One that has
// replaced it since, and shows up among the messages, must not pay for it.
func (l *loop) fallSilent() {
	silent := l.session

	if !l.hearWaiting(silent) && l.session == silent {
		l.leave(ErrDeviceSilent)
	}
}

// tick runs every 20 ms while a device is active. The messages that waited in inbound
// at the time now have been heard. There were at most inboundDepth of them: whatever
// else a fast device has sent by then is held back in Deliver, or still on its way. The
// clock of heartbeats leaves the time to hear that too.
func (l *loop) tick(now time.Time) {
	if !l.active {
		return // the session ended between the tick and follow
	}

	if l.session.out.waitingFor() >= stalledAfter {
		l.leave(ErrDeviceStalled)

		return
	}

	due := l.downlink.framesDue(now)
	l.beats.clock += time.Duration(due) * frameInterval

	if l.beats.waitingFor() >= unansweredAfter {
		l.leave(ErrHeartbeatUnanswered)

		return
	}

	l.limitDeviceTalk(now)
	l.carryNodeVoice(now, due)

	if now.Sub(l.beats.sent) >= heartbeatEvery {
		l.send(NodeMessage{Kind: KindHeartbeat, HeartbeatID: l.beats.next(now)})
	}
}

// send queues any message but audio for the device. If there is no room, because the
// device reads too slowly or not at all, its session ends, and the next follow cleans up
// after it.
func (l *loop) send(m NodeMessage) {
	if l.stalled || l.session.out.push(m) {
		return
	}

	l.stalled = true
	l.session.end(ErrDeviceStalled)
}

// leave finishes the session that the loop serves. The reason only counts if the
// session is still open.
func (l *loop) leave(reason error) {
	// Talks end before the session does. For a talk from the node the order matters:
	// its TalkEnd reaches the device only if it is queued before the session ends. If it
	// does not fit, the reason is ErrDeviceStalled and not the one given, which is right:
	// the device has not read maxControls messages.
	l.closeDeviceTalk()
	l.closeNodeTalk(ReasonNone)
	l.session.end(reason)
	l.silence.Stop()

	if l.active {
		l.active = false
		l.ticker.Stop()
		l.engine.deps.Connected(false)
		l.logDevice().AnErr("reason", l.session.Err()).Msg("roapi: device left")
	}

	l.session = nil
	l.beats = heartbeats{} // the next device starts with a clean slate
	l.uplink = uplink{}
	l.downlink = newDownlink(&l.engine.deps)
	l.stalled = false
}

// stop is the end of Run.
func (l *loop) stop() {
	l.engine.refuseNew()

	if l.session != nil {
		l.leave(ErrStopped)
	}

	l.engine.Stop() // ends a session that connected, but that the loop never got to serve
}
