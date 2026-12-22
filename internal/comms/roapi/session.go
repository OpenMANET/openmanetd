package roapi

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// maxControls is how many messages other than audio may wait for the device. They
// are never dropped, so this bounds their memory: with one more, the session ends as
// stalled, even before stalledAfter.
const maxControls = 64

// errClosed ends a session that its own handler closed.
var errClosed = errors.New("session closed")

// Session is one connected device, from Connect until Done is closed.
//
// The stream handler drives it: one goroutine calls Deliver with what the device
// sends, one goroutine calls Next for what goes to the device, and Close may be
// called at any time from any goroutine.
type Session struct {
	engine    *Engine
	out       *outbox
	done      chan struct{} // closed once err is set
	since     time.Time     // when the device connected
	err       error         // why the session ended, nil while it is open; protected by engine.mu
	device    Device
	talker    Talker // who is being carried; protected by engine.mu
	activated bool   // protected by engine.mu
}

// Activate says that Ready was sent: from now on the device counts as connected
// and talks may start.
func (s *Session) Activate() {
	// Ready is a message like any other, so the first heartbeat is due 5 s after it.
	s.out.restartQuiet()
	s.engine.markActivated(s)
	s.engine.wakeUp()
}

// Deliver hands the engine one message from the device. It waits while the engine
// is behind, which slows the device's stream down. It fails once the session has
// ended or ctx is done.
func (s *Session) Deliver(ctx context.Context, m DeviceMessage) error {
	// Checked first, because select picks at random when there is room as well.
	if err := s.Err(); err != nil {
		return err
	}

	select {
	case s.engine.inbound <- delivery{session: s, message: m}:
		return nil
	case <-s.done:
		return s.Err()
	case <-ctx.Done():
		return fmt.Errorf("deliver message: %w", ctx.Err())
	}
}

// Next waits for the next message to the device. After the session ended it still
// returns everything that was queued, and then the reason. The caller must Release
// each message. Only one goroutine may call it.
func (s *Session) Next(ctx context.Context) (NodeMessage, error) {
	for {
		// Read before the queue. The engine queues a talk's TalkEnd first and ends
		// the session after it, so nothing can be missed this way round.
		ended := s.Err()

		if m, ok := s.out.pop(); ok {
			return m, nil
		}

		if ended != nil {
			return NodeMessage{}, ended
		}

		select {
		case <-s.out.wake:
		case <-s.done:
		case <-ctx.Done():
			return NodeMessage{}, fmt.Errorf("wait for a message: %w", ctx.Err())
		}
	}
}

// Done is closed when the session has ended, for whatever reason.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err says why the session ended. It is nil while the session is open.
func (s *Session) Err() error {
	s.engine.mu.Lock()
	defer s.engine.mu.Unlock()

	return s.err
}

// Close ends the session and frees the slot at once: the next Connect succeeds,
// even if the engine has not cleaned up yet. Calling it again does nothing.
func (s *Session) Close() { s.end(errClosed) }

// CloseWith is Close for a handler that knows why the session is over. The reason is what
// Err returns and what the node logs, unless the session has ended for another one before.
func (s *Session) CloseWith(reason error) { s.end(reason) }

// end ends the session for the given reason. Only the first reason counts. It
// leaves the cleaning up to the engine goroutine, so any goroutine may call it.
func (s *Session) end(reason error) {
	if !s.engine.vacate(s, reason) {
		return
	}

	close(s.done)
	s.engine.wakeUp()
}

// audioBuffers recycles the PCM of audio messages to the device.
var audioBuffers = sync.Pool{ //nolint:gochecknoglobals // same pattern as audiopool
	New: func() any { return new([FrameBytes]byte) },
}

// Release gives the message's audio memory back. PCM must not be used after it.
// Call it exactly once; without audio it does nothing.
func (m NodeMessage) Release() {
	if m.buf != nil {
		audioBuffers.Put(m.buf)
	}
}

// outbox holds the messages on their way to the device, in order. The engine puts
// them in and never waits; Next takes them out.
type outbox struct {
	// wake tells Next that something was queued. One slot is enough: a wake-up
	// that is still waiting covers everything queued after it.
	wake chan struct{}

	quietSince   time.Time     // when a message was last queued or handed out; protected by mu
	waitingSince time.Time     // since when Next has taken nothing although something waited; protected by mu
	messages     []NodeMessage // protected by mu

	mu    sync.Mutex // protects quietSince, waitingSince, messages and the field below
	audio int        // how many of messages are audio
}

func newOutbox() *outbox {
	return &outbox{wake: make(chan struct{}, 1), quietSince: time.Now()}
}

// push queues any message but audio. It returns false, and queues nothing, when
// maxControls of them already wait.
func (o *outbox) push(m NodeMessage) bool {
	if !o.addControl(m) {
		return false
	}

	o.wakeUp()

	return true
}

// pushAudio queues a copy of one frame. When QueueFrames already wait, the oldest
// of them goes and dropped is true.
func (o *outbox) pushAudio(talkID, sequence uint32, pcm *[FrameSamples]int16) (dropped bool) {
	buf := audioBuffers.Get().(*[FrameBytes]byte) //nolint:forcetypeassert // the pool holds nothing else
	for i, sample := range pcm {
		binary.LittleEndian.PutUint16(buf[2*i:], uint16(sample))
	}

	dropped = o.addAudio(NodeMessage{Kind: KindAudio, TalkID: talkID, Sequence: sequence, PCM: buf[:], buf: buf})
	o.wakeUp()

	return dropped
}

func (o *outbox) addControl(m NodeMessage) bool {
	o.mu.Lock()
	defer o.mu.Unlock()

	if len(o.messages)-o.audio >= maxControls {
		return false
	}

	o.add(m)

	return true
}

func (o *outbox) addAudio(m NodeMessage) (dropped bool) {
	o.mu.Lock()
	defer o.mu.Unlock()

	dropped = o.audio == QueueFrames
	if dropped {
		o.dropOldestAudio()
	}

	o.audio++
	o.add(m)

	return dropped
}

// pop takes the oldest message out.
func (o *outbox) pop() (NodeMessage, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if len(o.messages) == 0 {
		return NodeMessage{}, false
	}

	m := o.messages[0]
	if m.Kind == KindAudio {
		o.audio--
	}

	// Moving the rest up keeps the backing array, so a steady talk does not
	// allocate. The queue is short, and nearly always empty after this.
	o.messages = slices.Delete(o.messages, 0, 1)
	o.quietSince = time.Now()
	o.waitingSince = o.quietSince

	return m, true
}

// quietFor is how long nothing was queued or handed out.
//
// Queueing counts as well as handing out. A message that waits will be sent as
// soon as the reader is free, so a heartbeat next to it would be pointless. If the
// reader does not come back at all, a heartbeat still joins the queue every 5 s, until
// waitingFor shows that the device has stalled.
func (o *outbox) quietFor() time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()

	return time.Since(o.quietSince)
}

// waitingFor is how long Next has taken nothing although a message waited, 0 when none
// waits. Old audio that makes room for new was not taken, so it does not count.
func (o *outbox) waitingFor() time.Duration {
	o.mu.Lock()
	defer o.mu.Unlock()

	if len(o.messages) == 0 {
		return 0
	}

	return time.Since(o.waitingSince)
}

func (o *outbox) restartQuiet() {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.quietSince = time.Now()
}

// add appends one message. The caller holds mu.
func (o *outbox) add(m NodeMessage) {
	o.quietSince = time.Now()
	if len(o.messages) == 0 {
		o.waitingSince = o.quietSince
	}

	o.messages = append(o.messages, m)
}

// dropOldestAudio removes the first audio message, wherever it is between the
// others. The caller holds mu and knows that there is one.
func (o *outbox) dropOldestAudio() {
	i := slices.IndexFunc(o.messages, func(m NodeMessage) bool { return m.Kind == KindAudio })

	o.messages[i].Release()
	o.messages = slices.Delete(o.messages, i, i+1)
	o.audio--
}

func (o *outbox) wakeUp() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}
