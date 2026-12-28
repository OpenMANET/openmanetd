// Package roapidevice is a radio device for tests: a client of Radio over API that follows
// docs/roapi.md. Its radio is a fake that hears a tone and remembers what it transmitted.
package roapidevice

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	roapiv1 "github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1"
	"github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1/roapiv1connect"
)

// The numbers of docs/roapi.md.
const (
	sampleRate     = 48_000
	frameSamples   = 960
	frameTime      = 20 * time.Millisecond
	heartbeatAfter = 5 * time.Second
	silentAfter    = 15 * time.Second
	unkeyAfter     = 500 * time.Millisecond
	askAgainAfter  = 200 * time.Millisecond
	firstRetry     = time.Second
	lastRetry      = 30 * time.Second
)

var errNodeSilent = errors.New("the node sent nothing for 15 s")

// Option changes how Dial connects.
type Option func(*settings)

type settings struct {
	dial      func(ctx context.Context, network, address string) (net.Conn, error)
	talkgroup uint32
	mute      bool
}

// WithTalkgroup has the device ask for a talk group. Without it the node keeps its own.
func WithTalkgroup(group uint32) Option {
	return func(s *settings) { s.talkgroup = group }
}

// WithDialer has the device open its connection with dial instead of over TCP.
func WithDialer(dial func(ctx context.Context, network, address string) (net.Conn, error)) Option {
	return func(s *settings) { s.dial = dial }
}

// WithoutAnswers has the device send none of the node's heartbeats back, as if its author did
// not know that rule. It keeps all others.
func WithoutAnswers() Option {
	return func(s *settings) { s.mute = true }
}

// Talk is one talk from the node.
type Talk struct {
	PCM       []int16 // what the radio transmitted
	ID        uint32
	Talkgroup uint32
	Reason    roapiv1.TalkReason // from the node's TalkEnd
	Refused   bool               // the radio was receiving when the talk began
	Ended     bool               // the node has sent TalkEnd
}

// Device is a connected device. Its methods are safe for concurrent use, except that only
// one SendTone may run at a time.
type Device struct {
	stream   *connect.BidiStreamForClientSimple[roapiv1.StreamAudioRequest, roapiv1.StreamAudioResponse]
	line     *line
	cancel   context.CancelFunc // ends the call and closes the connection
	outgoing chan *roapiv1.StreamAudioRequest
	beats    chan uint32   // the node's last heartbeat until it is answered; one slot, as an answer covers all before it
	leave    chan struct{} // closed by Close
	opened   chan struct{} // closed when Ready has come
	done     chan struct{} // closed when the session is over
	unkey    *time.Timer   // calls unkeyLate; started by every frame from the node

	// All protected by mu.
	ready     *roapiv1.Ready // nil until it has come
	err       error          // why the session ended
	lastAudio time.Time      // from the node, or when its talk began
	talks     []Talk
	own       ownTalk

	mu      sync.Mutex // protects ready to own, and lastID, hearing and keyed
	lastID  uint32     // the last talk_id that the device has used
	hearing bool       // the radio receives
	keyed   bool       // the radio transmits
	mute    bool       // no answers to heartbeats; does not change

	loops   sync.WaitGroup
	leaving sync.Once
	silent  atomic.Bool // the node was given up
}

// ownTalk is the device's own talk, from its last talk_start on.
type ownTalk struct {
	asked    time.Time
	stopped  error  // the first time that the node ended it early, also before the last talk_start
	id       uint32 // 0 until the first talk_start
	sequence uint32
	reason   roapiv1.TalkReason
	answered bool
	open     bool // not refused and not stopped, so its audio counts
}

// Dial opens a session with the node at baseURL and returns once the node is ready. It sends
// the token unless that is empty, because most nodes ask for none. The session lasts until ctx ends, or Close is called, or either side drops it.
func Dial(ctx context.Context, baseURL, token string, options ...Option) (*Device, error) {
	s := settings{dial: (&net.Dialer{}).DialContext}
	for _, option := range options {
		option(&s)
	}

	d := &Device{
		line:     &line{dial: s.dial},
		outgoing: make(chan *roapiv1.StreamAudioRequest),
		beats:    make(chan uint32, 1),
		mute:     s.mute,
		leave:    make(chan struct{}),
		opened:   make(chan struct{}),
		done:     make(chan struct{}),
	}
	d.unkey = time.AfterFunc(unkeyAfter, d.unkeyLate)

	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true) // from the first byte

	// The connection carries nothing else, because the node may have to close it.
	client := roapiv1connect.NewRoapiServiceClient(
		&http.Client{Transport: &http.Transport{Protocols: protocols, DialContext: d.line.open}}, baseURL)

	ctx, d.cancel = context.WithCancel(ctx)
	// Without this, Receive would go on waiting: net/http does not look at the context while
	// it waits for the next message to send, and connect sends none once the context is over.
	context.AfterFunc(ctx, d.line.close)

	ctx, call := connect.NewClientContext(ctx)

	if token != "" {
		call.RequestHeader().Set("Authorization", "Bearer "+token)
	}

	stream, err := client.StreamAudio(ctx)
	if err != nil {
		d.cancel()
		d.line.close()

		return nil, fmt.Errorf("open the stream: %w", err)
	}

	d.stream = stream

	d.loops.Go(d.receiveLoop)
	d.loops.Go(d.sendLoop)

	_ = d.send(&roapiv1.StreamAudioRequest{Message: &roapiv1.StreamAudioRequest_Hello{Hello: &roapiv1.Hello{
		Name:      "roapidevice",
		Version:   "1.0",
		Format:    roapiv1.AudioFormat_AUDIO_FORMAT_PCM_S16LE_48K_MONO_20MS,
		Talkgroup: s.talkgroup,
	}}}) // when it fails, the session is over, which the select notices

	select {
	case <-d.opened:
		return d, nil
	case <-d.done:
		d.Close()

		return nil, d.Err()
	}
}

// Redial connects again after a session was lost or refused. It waits before each attempt,
// asks for the token anew, and goes on until it succeeds or ctx ends.
func Redial(ctx context.Context, baseURL string, token func() (string, error), options ...Option) (*Device, error) {
	var last error

	for wait := firstRetry; ; wait = min(2*wait, lastRetry) {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connect again: %w", errors.Join(ctx.Err(), last))
		case <-time.After(wait):
		}

		secret, err := token()
		if err != nil {
			last = err

			continue
		}

		d, err := Dial(ctx, baseURL, secret, options...)
		if err == nil {
			return d, nil
		}

		last = err
	}
}

// Ready returns the node's answer to the hello.
func (d *Device) Ready() *roapiv1.Ready {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.ready
}

// Done is closed when the session is over.
func (d *Device) Done() <-chan struct{} { return d.done }

// Err says why the session ended. It is nil while the session is open.
func (d *Device) Err() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.err
}

// Talks returns every talk from the node, in order.
func (d *Device) Talks() []Talk {
	d.mu.Lock()
	defer d.mu.Unlock()

	talks := append([]Talk(nil), d.talks...)
	for i := range talks {
		talks[i].PCM = append([]int16(nil), talks[i].PCM...)
	}

	return talks
}

// Received returns everything that the radio has transmitted for the node.
func (d *Device) Received() []int16 {
	var pcm []int16
	for _, talk := range d.Talks() {
		pcm = append(pcm, talk.PCM...)
	}

	return pcm
}

// Close ends the session and returns when nothing of it is left.
func (d *Device) Close() {
	d.leaving.Do(func() { close(d.leave) })
	<-d.done // at the latest when the node counts as silent
	d.loops.Wait()
	d.line.close()
}

// Kill closes the connection, as the operating system does when it ends the program.
func (d *Device) Kill() { d.line.close() }

// CutPower keeps everything that the device sends from now on from arriving. The node is
// not told.
func (d *Device) CutPower() { d.line.dead.Store(true) }

// Pitch is the pitch in Hz of a frame of the tone that the radio hears, by its number since
// the tone began. It changes with every frame, so that a listener can tell a frame that is
// lost, repeated or out of place. Every eleventh frame has the same one.
func Pitch(number int) int {
	const lowest, step, pitches = 1200, 200, 11

	return lowest + step*(number*7%pitches)
}

// Tone returns one frame of the tone, by its number since the tone began.
func Tone(number int) []int16 {
	const level = 8000

	pcm := make([]int16, frameSamples)
	for i := range pcm {
		// Every pitch is a multiple of 50 Hz, so a frame holds whole cycles.
		pcm[i] = int16(level * math.Sin(2*math.Pi*float64(Pitch(number)*i)/sampleRate))
	}

	return pcm
}

// SendTone has the radio hear that many frames of the tone, and returns when the radio is
// quiet again. It fails if the session ends, if the node stops the talk early, even when a
// new one is granted, and if the talk is still refused at the end.
func (d *Device) SendTone(frames int) error {
	d.setHearing(true)
	defer d.setHearing(false)

	tick := time.NewTicker(frameTime)
	defer tick.Stop()

	for i := range frames {
		if err := d.pass(Tone(i)); err != nil {
			return err
		}

		if err := d.await(tick.C); err != nil {
			return err
		}
	}

	if err := d.send(&roapiv1.StreamAudioRequest{Message: &roapiv1.StreamAudioRequest_TalkEnd{
		TalkEnd: &roapiv1.DeviceTalkEnd{TalkId: d.talk().id},
	}}); err != nil {
		return err
	}

	for !d.talk().answered {
		if err := d.await(tick.C); err != nil {
			return err
		}
	}

	switch own := d.talk(); {
	case own.stopped != nil:
		return own.stopped
	case !own.open:
		return fmt.Errorf("the node refused the talk: %v", own.reason)
	default:
		return nil
	}
}

// await waits for the next tick, unless the session ends first.
func (d *Device) await(tick <-chan time.Time) error {
	select {
	case <-tick:
		return nil
	case <-d.done:
		return d.Err()
	}
}

// pass sends the node one frame that the radio hears. If there is no talk yet, or a new one
// may be asked for, it does that first.
func (d *Device) pass(pcm []int16) error {
	if id, ask := d.nextTalk(); ask {
		if err := d.send(&roapiv1.StreamAudioRequest{Message: &roapiv1.StreamAudioRequest_TalkStart{
			TalkStart: &roapiv1.DeviceTalkStart{TalkId: id},
		}}); err != nil {
			return err
		}
	}

	audio, open := d.nextAudio()
	if !open {
		return nil
	}

	audio.Data = make([]byte, 0, 2*len(pcm))
	for _, sample := range pcm {
		audio.Data = binary.LittleEndian.AppendUint16(audio.Data, uint16(sample))
	}

	return d.send(&roapiv1.StreamAudioRequest{Message: &roapiv1.StreamAudioRequest_Audio{Audio: audio}})
}

// setHearing says whether the radio receives. It begins without a talk.
func (d *Device) setHearing(hearing bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.hearing = hearing
	d.own = ownTalk{}
}

func (d *Device) talk() ownTalk {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.own
}

// nextTalk returns the talk_id of a new talk if it is time to ask for one.
func (d *Device) nextTalk() (id uint32, ask bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	switch {
	case d.own.id == 0:
	case d.own.open:
		return 0, false
	case d.own.reason == roapiv1.TalkReason_TALK_REASON_CHANNEL_BUSY && time.Since(d.own.asked) >= askAgainAfter:
	case d.own.reason == roapiv1.TalkReason_TALK_REASON_AUDIO_STOPPED:
	default:
		return 0, false
	}

	d.lastID++
	d.own = ownTalk{id: d.lastID, asked: time.Now(), open: true, stopped: d.own.stopped}

	return d.lastID, true
}

// nextAudio returns the next frame of the talk, still empty, unless the node would drop it.
func (d *Device) nextAudio() (audio *roapiv1.Audio, open bool) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if !d.own.open {
		return nil, false
	}

	audio = &roapiv1.Audio{TalkId: d.own.id, Sequence: d.own.sequence}
	d.own.sequence++

	return audio, true
}

// send hands one message to sendLoop.
func (d *Device) send(m *roapiv1.StreamAudioRequest) error {
	select {
	case d.outgoing <- m:
		return nil
	case <-d.done:
		return d.Err()
	}
}

// sendLoop sends the messages, one at a time, the answers to the node's heartbeats, and a
// heartbeat when there is nothing else for long.
func (d *Device) sendLoop() {
	quiet := time.NewTimer(heartbeatAfter)
	defer quiet.Stop()

	for {
		var m *roapiv1.StreamAudioRequest

		select {
		case <-d.done:
			return
		case <-d.leave:
			_ = d.stream.CloseRequest() // or the stream is over already

			return
		case m = <-d.outgoing:
		case id := <-d.beats:
			m = heartbeat(id)
		case <-quiet.C:
			m = heartbeat(0)
		}

		_ = d.stream.Send(m) // receiveLoop gets the reason

		quiet.Reset(heartbeatAfter)
	}
}

func heartbeat(id uint32) *roapiv1.StreamAudioRequest {
	return &roapiv1.StreamAudioRequest{Message: &roapiv1.StreamAudioRequest_Heartbeat{Heartbeat: &roapiv1.Heartbeat{Id: id}}}
}

// receiveLoop handles what the node sends until the session is over.
func (d *Device) receiveLoop() {
	silence := time.AfterFunc(silentAfter, func() {
		d.silent.Store(true)
		d.cancel()
	})
	defer silence.Stop()

	for {
		m, err := d.stream.Receive()
		if err != nil {
			d.end(err)

			return
		}

		silence.Reset(silentAfter)

		if beat := m.GetHeartbeat(); beat != nil && !d.mute {
			d.answer(beat.GetId())
		}

		d.handle(m)
	}
}

// answer has sendLoop send a heartbeat of the node back. It does not wait, so the device goes
// on reading whatever sendLoop does. Only receiveLoop calls it.
func (d *Device) answer(id uint32) {
	select {
	case <-d.beats: // the new one covers it
	default:
	}

	d.beats <- id
}

// end notes why the session is over, and unkeys the radio.
func (d *Device) end(reason error) {
	if d.silent.Load() {
		reason = errNodeSilent
	}

	d.cancel()
	d.unkey.Stop()

	d.mu.Lock()
	d.err = fmt.Errorf("the session is over: %w", reason)
	d.keyed = false
	d.mu.Unlock()

	close(d.done)
}

// unkeyLate unkeys the radio when a talk from the node has had no audio for too long.
func (d *Device) unkeyLate() {
	d.mu.Lock()
	defer d.mu.Unlock()

	if time.Since(d.lastAudio) >= unkeyAfter { // or a frame has come just now
		d.keyed = false
	}
}

// handle does what the node says. It ignores what it does not know.
func (d *Device) handle(response *roapiv1.StreamAudioResponse) {
	d.mu.Lock()
	defer d.mu.Unlock()

	switch m := response.GetMessage().(type) {
	case *roapiv1.StreamAudioResponse_Ready:
		if d.ready == nil {
			d.ready = m.Ready
			close(d.opened)
		}
	case *roapiv1.StreamAudioResponse_TalkResult:
		if m.TalkResult.GetTalkId() == d.own.id {
			d.own.answered, d.own.open, d.own.reason = true, m.TalkResult.GetGranted(), m.TalkResult.GetReason()
		}
	case *roapiv1.StreamAudioResponse_TalkStopped:
		if m.TalkStopped.GetTalkId() == d.own.id {
			d.own.open, d.own.reason = false, m.TalkStopped.GetReason()

			if d.own.stopped == nil {
				d.own.stopped = fmt.Errorf("the node stopped the talk: %v", d.own.reason)
			}
		}
	case *roapiv1.StreamAudioResponse_TalkStart:
		d.talks = append(d.talks, Talk{ID: m.TalkStart.GetTalkId(), Talkgroup: m.TalkStart.GetTalkgroup(), Refused: d.hearing})

		d.keyed = !d.hearing
		d.waitForAudio()
	case *roapiv1.StreamAudioResponse_Audio:
		d.transmit(m.Audio)
	case *roapiv1.StreamAudioResponse_TalkEnd:
		if talk := d.current(m.TalkEnd.GetTalkId()); talk != nil {
			talk.Ended, talk.Reason = true, m.TalkEnd.GetReason()
			d.keyed = false
		}
	}
}

// transmit has the radio send one frame of the node's talk, if it is keyed. The caller
// holds mu.
func (d *Device) transmit(audio *roapiv1.Audio) {
	talk := d.current(audio.GetTalkId())
	if talk == nil || !d.keyed {
		return
	}

	d.waitForAudio()

	for data := audio.GetData(); len(data) >= 2; data = data[2:] {
		talk.PCM = append(talk.PCM, int16(binary.LittleEndian.Uint16(data)))
	}
}

// waitForAudio starts the time after which the radio unkeys without audio. The caller holds
// mu.
func (d *Device) waitForAudio() {
	d.lastAudio = time.Now()
	d.unkey.Reset(unkeyAfter)
}

// current returns the last talk from the node if it is the one with that ID. The caller
// holds mu.
func (d *Device) current(id uint32) *Talk {
	if len(d.talks) == 0 || d.talks[len(d.talks)-1].ID != id {
		return nil
	}

	return &d.talks[len(d.talks)-1]
}

// line is the device's connection to the node.
type line struct {
	dial   func(ctx context.Context, network, address string) (net.Conn, error)
	conn   net.Conn    // protected by mu
	mu     sync.Mutex  // protects conn and closed
	closed bool        // for good
	dead   atomic.Bool // what is written does not arrive
}

func (l *line) open(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := l.dial(ctx, network, address)
	if err != nil {
		return nil, fmt.Errorf("connect to the node: %w", err)
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.closed {
		_ = conn.Close() // nobody needs it any more

		return nil, net.ErrClosed
	}

	l.conn = conn

	return lineConn{Conn: conn, line: l}, nil
}

func (l *line) close() {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.closed = true

	if l.conn != nil {
		_ = l.conn.Close() // it may be closed already
	}
}

// lineConn is the connection as the HTTP client sees it.
type lineConn struct {
	net.Conn
	line *line
}

func (c lineConn) Write(p []byte) (int, error) {
	if c.line.dead.Load() {
		return len(p), nil
	}

	n, err := c.Conn.Write(p)
	if err != nil {
		return n, fmt.Errorf("write to the node: %w", err)
	}

	return n, nil
}
