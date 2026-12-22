//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math/rand/v2"
	"sync"
	"testing"
	"time"

	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

const (
	// activeGroup is the node's active talk group.
	activeGroup = 4
	// meshGroup is the talk group of the fake mesh voice. It differs from activeGroup,
	// so that a test can tell the two apart.
	meshGroup = 2
	// maxTalk is the time limit of the fake node's engine.
	maxTalk = 60 * time.Second
)

// frame returns 20 ms of noise, the same for the same number. Noise, so that a mixed-up
// frame is noticed and gzip cannot make it smaller.
func frame(number int) []byte {
	noise := rand.New(rand.NewPCG(uint64(number), 0))
	pcm := make([]byte, 0, roapi.FrameBytes)

	for len(pcm) < roapi.FrameBytes {
		pcm = binary.LittleEndian.AppendUint64(pcm, noise.Uint64())
	}

	return pcm
}

// fakeComms is a comms manager that runs the real ROAPI engine on a fake node. Like the
// real one, it publishes the running service as comms.Default.
type fakeComms struct {
	log  zerolog.Logger
	node *fakeNode

	mu       sync.Mutex // protects the fields below
	stop     func()     // nil while comms is off
	engine   *roapi.Engine
	starting bool
}

func (c *fakeComms) Enable() error {
	c.mu.Lock()
	defer c.mu.Unlock()

	engine := roapi.New(roapi.Deps{
		Log:       c.log,
		Mesh:      []roapi.Source{&c.node.mesh},
		Headset:   &c.node.headset,
		MaxTalk:   maxTalk,
		MeshBusy:  func() bool { return false },
		CanSend:   c.node.maySend,
		Claim:     c.node.claim,
		Release:   c.node.release,
		Send:      c.node.send,
		Connected: c.node.setConnected,
	})

	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan struct{})

	go func() {
		defer close(returned)

		engine.Run(ctx)
	}()

	rt := &comms.CommsRuntime{Roapi: engine}
	rt.ActiveChannel.Store(activeGroup)
	comms.SetDefault(&comms.Service{Rt: rt})

	c.engine = engine
	c.stop = func() {
		cancel()
		<-returned
		comms.SetDefault(nil)
	}

	return nil
}

func (c *fakeComms) Disable() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.stop != nil {
		c.stop()
		c.stop = nil
	}
}

func (c *fakeComms) IsRunning() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.stop != nil
}

func (c *fakeComms) IsStarting() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.starting
}

func (c *fakeComms) setStarting(starting bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.starting = starting
}

// counters returns the counters of the engine that was started last.
func (c *fakeComms) counters() roapi.Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()

	var s roapi.Snapshot

	c.engine.Snapshot(&s)

	return s
}

func (c *fakeComms) status() roapi.Status {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.engine.Status()
}

// fakeNode stands in for the audio side of the comms runtime.
type fakeNode struct {
	mesh    fakeVoice
	headset fakeVoice

	mu        sync.Mutex    // protects the fields below
	sent      [][]byte      // the frames that went to the mesh
	hold      chan struct{} // send waits until it is closed; nil lets it pass
	muted     bool          // no talk group has sending turned on
	holds     bool          // the device holds the transmission
	connected bool
}

func newFakeNode() *fakeNode {
	return &fakeNode{mesh: fakeVoice{group: meshGroup}, headset: fakeVoice{group: activeGroup}}
}

func (n *fakeNode) maySend() bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	return !n.muted
}

func (n *fakeNode) setMuted(muted bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.muted = muted
}

func (n *fakeNode) claim() bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.holds = true

	return true
}

func (n *fakeNode) release() {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.holds = false
}

func (n *fakeNode) send(pcm []int16) error {
	if hold := n.held(); hold != nil {
		<-hold
	}

	data := make([]byte, 0, roapi.FrameBytes)
	for _, sample := range pcm {
		data = binary.LittleEndian.AppendUint16(data, uint16(sample))
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	n.sent = append(n.sent, data)

	return nil
}

func (n *fakeNode) setConnected(connected bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.connected = connected
}

// holdSending makes every send wait, and with it the engine, until the returned function
// is called.
func (n *fakeNode) holdSending() (resume func()) {
	n.mu.Lock()
	defer n.mu.Unlock()

	hold := make(chan struct{})
	n.hold = hold

	return sync.OnceFunc(func() { close(hold) })
}

func (n *fakeNode) held() chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.hold
}

func (n *fakeNode) isTransmitting() bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.holds
}

func (n *fakeNode) hasDevice() bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	return n.connected
}

func (n *fakeNode) sentFrames() [][]byte {
	n.mu.Lock()
	defer n.mu.Unlock()

	return append([][]byte(nil), n.sent...)
}

// fakeVoice is a voice that the device can hear. It says the frames 0, 1, 2 and so on.
type fakeVoice struct {
	group int

	mu   sync.Mutex // protects the fields below
	next int        // the number of the next frame
	last int        // where the talk ends
}

// say starts a talk of that many frames.
func (v *fakeVoice) say(frames int) {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.next, v.last = 0, frames
}

func (v *fakeVoice) Talkgroup() int { return v.group }

func (v *fakeVoice) Next(pcm []int16) roapi.FrameKind {
	number, ok := v.take()
	if !ok {
		return roapi.FrameNone
	}

	data := frame(number)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(data[2*i:]))
	}

	return roapi.FrameVoice
}

func (v *fakeVoice) take() (number int, ok bool) {
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.next == v.last {
		return 0, false
	}

	v.next++

	return v.next - 1, true
}

func (v *fakeVoice) Discard() {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.next = v.last
}

// fakeLog keeps everything that is logged.
type fakeLog struct {
	mu   sync.Mutex // protects text
	text bytes.Buffer
}

func (l *fakeLog) Write(line []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.text.Write(line) // a buffer takes every write

	return len(line), nil
}

func (l *fakeLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.text.String()
}

// entries returns the logged lines at info level or above.
func (l *fakeLog) entries(t *testing.T) []map[string]any {
	t.Helper()

	var entries []map[string]any

	for lines := json.NewDecoder(bytes.NewBufferString(l.String())); lines.More(); {
		var entry map[string]any

		require.NoError(t, lines.Decode(&entry))

		if entry["level"] != "debug" {
			entries = append(entries, entry)
		}
	}

	return entries
}
