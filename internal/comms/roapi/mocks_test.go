package roapi_test

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// maxTalk is the time limit the rig gives the engine.
const maxTalk = 60 * time.Second

// headsetGroup is the talk group the fake headset reports. On a node it is the
// active group; here it differs from the mesh groups so a test can tell them apart.
const headsetGroup = 3

// runEngine starts an engine (MaxTalk 60 s, mesh groups 1 and 2, a headset and a
// speaker) in a synctest bubble and stops it when fn returns. Time inside is fake:
// time.Sleep returns at once and moves the clock. A goroutine left behind fails
// the test.
func runEngine(t *testing.T, fn func(t *testing.T, e *roapi.Engine, n *fakeNode)) {
	t.Helper()

	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode()
		e := roapi.New(n.deps())
		n.start(t, e)
		fn(t, e, n)
	})
}

// fakeNode stands in for the comms runtime: it answers the engine's questions
// and records what the engine does.
type fakeNode struct {
	headset *fakeSource
	stop    func() // ends Run and waits until it has returned; may be called again
	mesh    []*fakeSource

	mu           sync.Mutex // protects the fields below and those of the sources
	sendErr      error
	onBusy       func()        // runs in the next MeshBusy call, once
	connects     []bool        // every Connected call
	misuse       []string      // broken rules; any entry fails the test
	lastSent     []int16       // the newest frame that went to the mesh
	lastSpoken   []int16       // the newest frame that went to the speaker
	connectDelay time.Duration // how long each Connected call takes
	sendDelay    time.Duration // how long the next Send call takes
	sent         int           // frames that went to the mesh
	spoken       int           // frames that went to the speaker
	claimCalls   int           // Claim calls, successful or not
	nextCalls    int           // Next calls, of all sources together
	talks        talkTotals
	busy         bool
	canSend      bool
	headsetHolds bool
	deviceHolds  bool
	speakerFull  bool
}

// talkTotals counts what every carried device talk must do exactly once.
type talkTotals struct{ claimed, released, finished int }

// each returns the totals after n talks that are over.
func each(n int) talkTotals { return talkTotals{claimed: n, released: n, finished: n} }

func newFakeNode() *fakeNode {
	n := &fakeNode{canSend: true}
	n.mesh = []*fakeSource{{node: n, tg: 1}, {node: n, tg: 2}}
	n.headset = &fakeSource{node: n, tg: headsetGroup}

	return n
}

func (n *fakeNode) deps() roapi.Deps {
	return roapi.Deps{
		Log:       zerolog.Nop(),
		Mesh:      []roapi.Source{n.mesh[0], n.mesh[1]},
		Headset:   n.headset,
		Speaker:   fakeSpeaker{node: n},
		MaxTalk:   maxTalk,
		MeshBusy:  n.meshBusy,
		CanSend:   n.maySend,
		Claim:     n.claim,
		Release:   n.release,
		Send:      n.send,
		Connected: n.setConnected,
	}
}

// start runs the engine until the test ends or n.stop is called.
func (n *fakeNode) start(t *testing.T, e *roapi.Engine) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan struct{})

	go func() {
		defer close(returned)

		e.Run(ctx)
	}()

	n.stop = func() {
		cancel()
		<-returned
	}

	t.Cleanup(func() {
		n.stop()

		n.mu.Lock()
		defer n.mu.Unlock()

		assert.Empty(t, n.misuse)
		assert.Equal(t, n.talks.claimed, n.talks.released, "every claim is given back exactly once")
	})
}

func (n *fakeNode) meshBusy() bool {
	busy, then := n.noteBusy()
	if then != nil {
		then()
	}

	return busy
}

// noteBusy returns the answer to a MeshBusy call and what else that call should do.
func (n *fakeNode) noteBusy() (busy bool, then func()) {
	n.mu.Lock()
	defer n.mu.Unlock()

	then = n.onBusy
	n.onBusy = nil

	return n.busy, then
}

func (n *fakeNode) maySend() bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.canSend
}

// claim succeeds only when neither side holds the transmission.
func (n *fakeNode) claim() bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.claimCalls++

	if n.headsetHolds || n.deviceHolds {
		return false
	}

	n.deviceHolds = true
	n.talks.claimed++

	return true
}

func (n *fakeNode) release() {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.deviceHolds = false
	n.talks.released++
}

func (n *fakeNode) send(pcm []int16) error {
	delay, err := n.noteSend(pcm)
	time.Sleep(delay)

	return err
}

// noteSend records a Send call and returns how long it should take, and its result.
func (n *fakeNode) noteSend(pcm []int16) (time.Duration, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	delay := n.sendDelay
	n.sendDelay = 0

	if n.sendErr != nil {
		return delay, n.sendErr
	}

	if !n.deviceHolds {
		n.misuse = append(n.misuse, "Send without the transmission")
	}

	n.sent++
	n.lastSent = slices.Clone(pcm)

	return delay, nil
}

func (n *fakeNode) setConnected(on bool) {
	time.Sleep(n.noteConnected(on))
}

// noteConnected records a Connected call and returns how long it should take.
func (n *fakeNode) noteConnected(on bool) time.Duration {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.connects = append(n.connects, on)

	for _, s := range append([]*fakeSource{n.headset}, n.mesh...) {
		s.readable = on && s.discarded > s.discardedBefore
		s.discardedBefore = s.discarded
		s.carried = false // a new session knows nothing of the last one's talks
	}

	return n.connectDelay
}

// connectedCalls lists the arguments of every Connected call so far.
func (n *fakeNode) connectedCalls() []bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	return append([]bool{}, n.connects...)
}

func (n *fakeNode) slowConnected(d time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.connectDelay = d
}

// stallSend makes the next Send call take d.
func (n *fakeNode) stallSend(d time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.sendDelay = d
}

// failSend makes every Send fail with err, until it is called with nil.
func (n *fakeNode) failSend(err error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.sendErr = err
}

func (n *fakeNode) setBusy(busy bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.busy = busy
}

// whenAskedBusy runs fn inside the next MeshBusy call, on the engine's goroutine.
func (n *fakeNode) whenAskedBusy(fn func()) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.onBusy = fn
}

func (n *fakeNode) setCanSend(can bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.canSend = can
}

func (n *fakeNode) setHeadsetTransmits(on bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.headsetHolds = on
}

func (n *fakeNode) headsetTransmits() bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.headsetHolds
}

func (n *fakeNode) fillSpeaker() {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.speakerFull = true
}

func (n *fakeNode) deviceTransmits() bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.deviceHolds
}

func (n *fakeNode) sentFrames() int {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.sent
}

func (n *fakeNode) speakerFrames() int {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.spoken
}

// lastFrames returns the newest frame that went to the mesh and to the speaker.
func (n *fakeNode) lastFrames() (sent, spoken []int16) {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.lastSent, n.lastSpoken
}

func (n *fakeNode) claimAttempts() int {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.claimCalls
}

func (n *fakeNode) framesAsked() int {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.nextCalls
}

func (n *fakeNode) talkTotals() talkTotals {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.talks
}

// fakeSource plays a script: each Next consumes one entry; an empty script gives
// FrameNone. The script is what the source has queued, so Discard empties it.
//
// Reading a source that was not discarded at activation, or while no device is
// active, fails the test. So does a second talk that begins although the source has
// not been without voice for 200 ms since the first.
type fakeSource struct {
	node *fakeNode // its mutex guards the fields below

	script          []roapi.FrameKind
	delay           time.Duration // how long the next call of Next or Discard takes
	cost            time.Duration // how long every call of Next takes besides
	prebuffer       int           // after a Discard, nothing plays until this many frames wait
	tg              int
	quiet           int  // frames without voice that Next gave in a row, while no voice waited
	discarded       int  // Discard calls
	discardedBefore int  // discarded at the last Connected call
	readable        bool // Connected(true) came after a Discard
	playing         bool // enough has waited since the last Discard
	carried         bool // a talk began, and since then quiet has not come to 200 ms
}

// Talkgroup is read when a talk opens, and only then.
func (s *fakeSource) Talkgroup() int {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	if s.carried {
		s.node.misuse = append(s.node.misuse, "a new talk for the rest of an old one")
	}

	s.carried = true

	return s.tg
}

// Next fills voice with the number of the talk group, and a concealed frame with
// its negative, so that a test can tell whose sound the device got.
func (s *fakeSource) Next(pcm []int16) roapi.FrameKind {
	kind, sample, delay := s.play()
	time.Sleep(delay)

	if kind != roapi.FrameNone {
		for i := range pcm {
			pcm[i] = sample
		}
	}

	return kind
}

// play takes the next entry of the script, and says how long the call should take.
func (s *fakeSource) play() (kind roapi.FrameKind, sample int16, delay time.Duration) {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	if !s.readable {
		s.node.misuse = append(s.node.misuse, "Next on a source that was not discarded, or with no device active")
	}

	s.node.nextCalls++

	delay = s.takeDelay() + s.cost
	s.playing = s.playing || len(s.script) >= s.prebuffer

	if !s.playing && len(s.script) > 0 {
		// Not quiet: there is something to hear, only not yet.
		return roapi.FrameNone, 0, delay
	}

	if len(s.script) == 0 {
		s.beQuiet()

		return roapi.FrameNone, 0, delay
	}

	kind = s.script[0]
	s.script = s.script[1:]
	sample = int16(s.tg)

	if kind == roapi.FrameVoice {
		s.quiet = 0
	} else {
		s.beQuiet()
	}

	if kind == roapi.FrameConcealed {
		sample = -sample
	}

	return kind, sample, delay
}

// beQuiet counts a frame without voice. The caller holds the node's mu.
func (s *fakeSource) beQuiet() {
	s.quiet++
	s.carried = s.carried && s.quiet < 10
}

func (s *fakeSource) Discard() { time.Sleep(s.empty()) }

// empty records a Discard call and returns how long it should take.
func (s *fakeSource) empty() time.Duration {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	if slices.Contains(s.script, roapi.FrameVoice) {
		s.quiet = 0
	}

	s.script = nil
	s.playing = false
	s.discarded++

	return s.takeDelay()
}

// takeDelay returns the delay for one call. The caller holds the node's mu.
func (s *fakeSource) takeDelay() time.Duration {
	delay := s.delay
	s.delay = 0

	return delay
}

// say queues frames of one kind.
func (s *fakeSource) say(kind roapi.FrameKind, frames int) {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	for range frames {
		s.script = append(s.script, kind)
	}
}

// stall makes the next call of Next or Discard take d.
func (s *fakeSource) stall(d time.Duration) {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	s.delay = d
}

// slowDown makes every call of Next take d from now on, as on a board that is too slow.
func (s *fakeSource) slowDown(d time.Duration) {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	s.cost = d
}

// likeJitterBuffer gives s the prebuffer of a talk group's jitter buffer, see
// rtp.PrebufferPackets. From then on it plays what was said four frames ago.
func (s *fakeSource) likeJitterBuffer() {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	s.prebuffer = 5
}

func (s *fakeSource) setTalkgroup(tg int) {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	s.tg = tg
}

func (s *fakeSource) waiting() int {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	return len(s.script)
}

func (s *fakeSource) discards() int {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	return s.discarded
}

type fakeSpeaker struct{ node *fakeNode }

func (s fakeSpeaker) Put(pcm []int16) bool {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	s.node.spoken++
	s.node.lastSpoken = slices.Clone(pcm)

	return s.node.speakerFull
}

func (s fakeSpeaker) Finish() {
	s.node.mu.Lock()
	defer s.node.mu.Unlock()

	s.node.talks.finished++
}

// fakeDevice is a connected device. Its methods are for the test goroutine.
type fakeDevice struct {
	t        *testing.T
	session  *roapi.Session
	finished chan struct{} // closed once the session ended and its last message is in the log
	sequence uint32        // next frame of the current talk
	answered uint32        // the last heartbeat that was answered

	mu       sync.Mutex // protects the fields below
	log      []roapi.NodeMessage
	lastBeat uint32 // the node's newest heartbeat in the log, 0 for none
}

func devDevice() roapi.Device {
	return roapi.Device{Name: "dev", Version: "1.2.3", Address: "192.0.2.7:40001"}
}

// open connects "dev" and activates the session. Nobody reads its messages.
func open(t *testing.T, e *roapi.Engine) *roapi.Session {
	t.Helper()

	s, err := e.Connect(devDevice())
	require.NoError(t, err)
	s.Activate()

	return s
}

// dial connects "dev", activates the session and collects its messages into a
// log. The device sends nothing by itself, so the engine drops it after 15 s
// unless the test sends something: see idle.
func dial(t *testing.T, e *roapi.Engine) *fakeDevice {
	t.Helper()

	d := unread(t, e)
	d.read()

	return d
}

// unread is dial for a device that takes no messages until read is called.
func unread(t *testing.T, e *roapi.Engine) *fakeDevice {
	t.Helper()

	return &fakeDevice{t: t, session: open(t, e), finished: make(chan struct{})}
}

// read begins to collect the messages into the log.
func (d *fakeDevice) read() {
	d.t.Helper()

	go d.collect()

	d.t.Cleanup(func() {
		d.session.Close()
		<-d.finished
	})
}

// between waits until the engine serves d, and then half a tick more. The engine
// ticks every 20 ms from the activation on, so a test that goes on in steps of 20 ms
// never acts at the same moment as the engine.
func (d *fakeDevice) between() *fakeDevice {
	synctest.Wait()
	time.Sleep(10 * time.Millisecond)

	return d
}

// live lets time pass while the given sources talk: each gets one frame of voice in
// every 20 ms, which the next tick finds.
func (d *fakeDevice) live(total time.Duration, talking ...*fakeSource) {
	d.t.Helper()

	for i := range total / (20 * time.Millisecond) {
		if i%250 == 0 {
			d.heartbeat() // as a healthy device does every 5 s
		}

		for _, s := range talking {
			s.say(roapi.FrameVoice, 1)
		}

		time.Sleep(20 * time.Millisecond)
	}
}

// loses lets time pass while the packets of s are lost: a concealed frame in every
// 20 ms.
func (d *fakeDevice) loses(total time.Duration, s *fakeSource) {
	d.t.Helper()

	for range total / (20 * time.Millisecond) {
		s.say(roapi.FrameConcealed, 1)
		time.Sleep(20 * time.Millisecond)
	}
}

// shortTalks lets s talk for one frame, again and again, until so many messages wait for a
// device that reads nothing. Each talk leaves two besides its audio, the TalkStart and the
// TalkEnd. They take more than 5 s, so the node's first heartbeat is among them. It
// returns the number of talks.
func (d *fakeDevice) shortTalks(messages int, s *fakeSource) int {
	d.t.Helper()

	began := time.Now()
	count := (messages - 1) / 2

	for range count {
		d.live(20*time.Millisecond, s)
		time.Sleep(200 * time.Millisecond)
	}

	took := time.Since(began)
	require.True(d.t, took > 5*time.Second && took < 9*time.Second, "one heartbeat, not %s", took)

	return count
}

// refusal leaves one more message, the answer to a request to talk while the mesh is busy.
func (d *fakeDevice) refusal(n *fakeNode) {
	d.t.Helper()

	n.setBusy(true)
	d.talkStart(1)
	synctest.Wait()
	n.setBusy(false)
}

func (d *fakeDevice) collect() {
	defer close(d.finished)

	for {
		m, err := d.session.Next(context.Background())
		if err != nil {
			return
		}

		// The PCM goes back to the engine with Release, so the log keeps a copy.
		kept := roapi.NodeMessage{
			PCM:         bytes.Clone(m.PCM),
			TalkID:      m.TalkID,
			Sequence:    m.Sequence,
			HeartbeatID: m.HeartbeatID,
			Talkgroup:   m.Talkgroup,
			Kind:        m.Kind,
			Reason:      m.Reason,
			Granted:     m.Granted,
		}
		m.Release()
		d.keep(kept)
	}
}

func (d *fakeDevice) keep(m roapi.NodeMessage) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.log = append(d.log, m)

	if m.Kind == roapi.KindHeartbeat {
		d.lastBeat = m.HeartbeatID
	}
}

func (d *fakeDevice) newestBeat() uint32 {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.lastBeat
}

// take waits until every goroutine is idle, then drains the log.
func (d *fakeDevice) take() []roapi.NodeMessage {
	synctest.Wait()

	d.mu.Lock()
	defer d.mu.Unlock()

	log := d.log
	d.log = nil

	return log
}

// answers is take without the heartbeats, which depend only on time.
func (d *fakeDevice) answers() []roapi.NodeMessage {
	return slices.DeleteFunc(d.take(), func(m roapi.NodeMessage) bool { return m.Kind == roapi.KindHeartbeat })
}

func (d *fakeDevice) deliver(m roapi.DeviceMessage) {
	d.t.Helper()
	require.NoError(d.t, d.session.Deliver(d.t.Context(), m))
}

// heartbeat answers all the heartbeats that the device has read. Without one it is a
// heartbeat of the device's own.
func (d *fakeDevice) heartbeat() {
	d.t.Helper()
	d.answer(d.newestBeat())
}

// answer sends the node's heartbeat with that id back. An id of 0 answers none.
func (d *fakeDevice) answer(id uint32) {
	d.t.Helper()

	d.answered = id
	d.deliver(roapi.DeviceMessage{Kind: roapi.KindHeartbeat, HeartbeatID: id})
}

// answerNew answers the node's heartbeats if there is one that was not answered yet.
func (d *fakeDevice) answerNew() {
	d.t.Helper()

	if d.newestBeat() != d.answered {
		d.heartbeat()
	}
}

// idle lets time pass the way a healthy, quiet device does: with a heartbeat
// every 5 s.
func (d *fakeDevice) idle(total time.Duration) {
	d.t.Helper()
	d.beat(total, d.heartbeat)
}

// owe is idle for a device that sends heartbeats but answers none.
func (d *fakeDevice) owe(total time.Duration) {
	d.t.Helper()
	d.beat(total, func() { d.answer(0) })
}

func (d *fakeDevice) beat(total time.Duration, heartbeat func()) {
	d.t.Helper()

	for total > 0 {
		step := min(total, 5*time.Second)
		total -= step

		time.Sleep(step)
		heartbeat()
	}
}

func (d *fakeDevice) talkStart(id uint32) {
	d.t.Helper()
	d.sequence = 0
	d.deliver(roapi.DeviceMessage{Kind: roapi.KindTalkStart, TalkID: id})
}

func (d *fakeDevice) frame(id uint32, size int) {
	d.t.Helper()
	d.deliver(roapi.DeviceMessage{
		Kind: roapi.KindAudio, TalkID: id, Sequence: d.sequence, PCM: make([]byte, size),
	})
	d.sequence++
}

// audio sends good frames spaced 20 ms apart, and returns 20 ms after the last. In
// between it answers the node's heartbeats.
func (d *fakeDevice) audio(id uint32, frames int) {
	d.t.Helper()

	for range frames {
		d.frame(id, roapi.FrameBytes)
		d.answerNew()
		time.Sleep(20 * time.Millisecond)
	}
}

// burst sends frames of size bytes all at once.
func (d *fakeDevice) burst(id uint32, frames, size int) {
	d.t.Helper()

	for range frames {
		d.frame(id, size)
	}
}

func (d *fakeDevice) talkEnd(id uint32) {
	d.t.Helper()
	d.deliver(roapi.DeviceMessage{Kind: roapi.KindTalkEnd, TalkID: id})
}
