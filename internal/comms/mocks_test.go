package comms

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openmanet/openmanetd/internal/comms/audio"
	"github.com/openmanet/openmanetd/internal/comms/audiopool"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
)

// ─── mockStream ───────────────────────────────────────────────────────────────

// mockStream satisfies BroadcastCapture. Start/Stop/Close failures can be
// injected by setting the corresponding error fields before the call. The
// TX gate state is recorded separately so tests can assert that
// beginTransmission / endTransmission toggle it correctly.
//
// Under the unified-capture design, Start/Stop/Close are called at
// StartHardware / cleanup time (not per PTT cycle). The per-PTT gate is
// driven through SetTxEnabled, and txEnableCalls / txDisableCalls are
// the counters individual tests should assert against.
type mockStream struct {
	startErr        error
	stopErr         error
	closeErr        error
	startCalls      int
	stopCalls       int
	closeCalls      int
	txEnableCalls   int
	txDisableCalls  int
	txEnabledLatest bool
}

func (m *mockStream) Start() error {
	m.startCalls++

	return m.startErr
}

func (m *mockStream) Stop() error {
	m.stopCalls++

	return m.stopErr
}

func (m *mockStream) Close() error {
	m.closeCalls++

	return m.closeErr
}

func (m *mockStream) SetTxEnabled(v bool) {
	if v {
		m.txEnableCalls++
	} else {
		m.txDisableCalls++
	}

	m.txEnabledLatest = v
}

// ─── mockDecoder ─────────────────────────────────────────────────────────────

// mockDecoder satisfies AudioDecoder. It fills pcm with a fixed repeating value.
type mockDecoder struct {
	decodeErr error
	returnN   int
	fillValue int16
	forceN    bool
	// plcOK makes DecodeFloat32 succeed when payload is nil (PLC) even if
	// decodeErr is set. This allows testing the PLC-fallback-on-decode-error
	// path introduced in Change 3.
	plcOK bool
}

func (m *mockDecoder) Decode(payload []byte, pcm []int16) (int, error) {
	return m.DecodeS16(payload, pcm)
}

func (m *mockDecoder) DecodeS16(payload []byte, pcm []int16) (int, error) {
	if m.decodeErr != nil && !(m.plcOK && payload == nil) {
		return 0, m.decodeErr
	}

	for i := range pcm {
		pcm[i] = m.fillValue
	}

	if m.returnN > 0 || m.forceN {
		return m.returnN, nil
	}

	return len(pcm), nil
}

func (m *mockDecoder) Close() error { return nil }

func (m *mockDecoder) DecodeFloat32(payload []byte, pcm []float32) (int, error) {
	if m.decodeErr != nil && !(m.plcOK && payload == nil) {
		return 0, m.decodeErr
	}

	fv := float32(m.fillValue) / 32768

	for i := range pcm {
		pcm[i] = fv
	}

	if m.returnN > 0 || m.forceN {
		return m.returnN, nil
	}

	return len(pcm), nil
}

// ─── mockWriter ──────────────────────────────────────────────────────────────

// mockWriter satisfies PacketWriter. Written packets accumulate in Packets.
type mockWriter struct {
	writeErr error
	Packets  [][]byte
}

func (m *mockWriter) Write(b []byte) (int, error) {
	if m.writeErr != nil {
		return 0, m.writeErr
	}

	cp := make([]byte, len(b))
	copy(cp, b)
	m.Packets = append(m.Packets, cp)

	return len(b), nil
}

// mockClosingWriter adds a Close() method to mockWriter for testing the
// "close old sender if it implements io.Closer" swap path. closeCalled is
// accessed via atomic.Bool so tests that assert deferred closes (scheduled
// via time.AfterFunc by swapAndDeferClose) do not data-race under -race.
type mockClosingWriter struct {
	closeErr error
	mockWriter
	closeCalled atomicBool
}

func (m *mockClosingWriter) Close() error {
	m.closeCalled.Store(true)

	return m.closeErr
}

// atomicBool is a minimal atomic flag (a local alias so we don't pull a new
// import into mocks_test.go; callers use .Store/.Load).
type atomicBool struct{ v atomic.Bool }

func (a *atomicBool) Store(b bool) { a.v.Store(b) }
func (a *atomicBool) Load() bool   { return a.v.Load() }

// ─── trackingReader ───────────────────────────────────────────────────────────

// trackingReader is a minimal PacketReader that only tracks Close() calls.
type trackingReader struct {
	closed bool
	mu     sync.Mutex
}

func (r *trackingReader) ReadFromUDPAddrPort(_ []byte) (int, netip.AddrPort, error) {
	// Block forever until closed – tests drive this via Close().
	select {} //nolint:staticcheck
}

func (r *trackingReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.closed = true

	return nil
}

// ─── mockPacket / mockReader ──────────────────────────────────────────────────

type mockPacket struct {
	src  netip.AddrPort
	data []byte
}

// mockReader satisfies PacketReader. Pre-loaded packets are returned one per
// call; when the queue is empty it blocks until Close is called.
type mockReader struct {
	closed  chan struct{}
	packets []mockPacket
	once    sync.Once
	mu      sync.Mutex
}

func newMockReader(pkts ...mockPacket) *mockReader {
	return &mockReader{
		packets: pkts,
		closed:  make(chan struct{}),
	}
}

func (m *mockReader) ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error) {
	for {
		m.mu.Lock()

		if len(m.packets) > 0 {
			pkt := m.packets[0]
			m.packets = m.packets[1:]
			n := copy(b, pkt.data)
			m.mu.Unlock()

			return n, pkt.src, nil
		}

		m.mu.Unlock()

		select {
		case <-m.closed:
			return 0, netip.AddrPort{}, errors.New("reader closed")
		default:
		}
	}
}

func (m *mockReader) Close() error {
	m.once.Do(func() { close(m.closed) })

	return nil
}

// remaining returns the number of un-consumed packets (for test assertions).
func (m *mockReader) remaining() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	return len(m.packets)
}

// ─── fakeErrReader ───────────────────────────────────────────────────────────

// fakeErrReader is a PacketReader whose reads always fail with err. reads
// counts attempts so tests can assert receiveLoop backs off instead of
// busy-spinning on a permanently failing socket.
type fakeErrReader struct {
	err   error
	reads atomic.Int64
}

func (f *fakeErrReader) ReadFromUDPAddrPort(_ []byte) (int, netip.AddrPort, error) {
	f.reads.Add(1)

	return 0, netip.AddrPort{}, f.err
}

func (f *fakeErrReader) Close() error { return nil }

// ─── mockEventSource ─────────────────────────────────────────────────────────

// mockEventSource satisfies control.EventSource. Pre-loaded events are sent
// on ch; closing ch causes Events to return a closed channel so Run exits
// cleanly.
type mockEventSource struct {
	ch chan control.PTTEvent
}

func (m *mockEventSource) Events(_ context.Context) <-chan control.PTTEvent {
	return m.ch
}

// ─── mockRTPSender ───────────────────────────────────────────────────────────

// mockRTPSender satisfies RTPSender. Sent payloads accumulate in Payloads.
type mockRTPSender struct {
	sendErr  error
	Payloads [][]byte
	mu       sync.Mutex
}

func (m *mockRTPSender) Send(payload []byte) error {
	if m.sendErr != nil {
		return m.sendErr
	}

	m.mu.Lock()
	cp := make([]byte, len(payload))
	copy(cp, payload)
	m.Payloads = append(m.Payloads, cp)
	m.mu.Unlock()

	return nil
}

// ─── fakeLinkProbe ───────────────────────────────────────────────────────────

// fakeLinkProbe backs a LinkProbe. Counts returns the configured neighbor
// count; Refresh counts refresh requests.
type fakeLinkProbe struct {
	mu        sync.Mutex // protects the fields below
	neighbors int
	refreshes int
}

func (p *fakeLinkProbe) counts(_ time.Duration) (linkwatch.Counts, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	return linkwatch.Counts{Neighbors: p.neighbors, Reachable: p.neighbors}, nil
}

func (p *fakeLinkProbe) refresh() {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.refreshes++
}

func (p *fakeLinkProbe) getRefreshes() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.refreshes
}

func (p *fakeLinkProbe) setNeighbors(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.neighbors = n
}

func (p *fakeLinkProbe) linkProbe() LinkProbe {
	return LinkProbe{Counts: p.counts, Refresh: p.refresh}
}

// ─── fakeLinkClock ───────────────────────────────────────────────────────────

// fakeLinkClock is the linkNow seam: a settable clock for the link watcher.
type fakeLinkClock struct {
	mu sync.Mutex // protects t
	t  time.Time
}

func newFakeLinkClock() *fakeLinkClock {
	return &fakeLinkClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeLinkClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *fakeLinkClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.t = c.t.Add(d)
}

// ─── fakeGatedEnqueue ────────────────────────────────────────────────────────

// fakeGatedEnqueue is an announcer enqueue that parks the player inside every
// call until the test releases it, so a test can act while a frame is in
// flight.
type fakeGatedEnqueue struct {
	entered chan []int16  // unbuffered: one send per enqueue call
	release chan struct{} // unbuffered: one receive lets one call return
	stop    chan struct{} // closed by close; unblocks every later call
}

func newFakeGatedEnqueue() *fakeGatedEnqueue {
	return &fakeGatedEnqueue{
		entered: make(chan []int16),
		release: make(chan struct{}),
		stop:    make(chan struct{}),
	}
}

func (g *fakeGatedEnqueue) enqueue(f []int16) bool {
	select {
	case g.entered <- f:
	case <-g.stop:
		return false
	}

	select {
	case <-g.release:
		return true
	case <-g.stop:
		return false
	}
}

func (g *fakeGatedEnqueue) close() { close(g.stop) }

// fakeBluetoothSession supplies explicit lifecycle consent to runtime tests.
type fakeBluetoothSession struct {
	mu        sync.Mutex // protects fields below
	connected bool
	active    bool
	presses   []bool
}

func (f *fakeBluetoothSession) ConnectionAllowed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.connected
}
func (f *fakeBluetoothSession) CanTransmit() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.connected && f.active
}
func (f *fakeBluetoothSession) ObservePTT(pressed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.presses = append(f.presses, pressed)
}

func (f *fakeBluetoothSession) ObserveAudioReady(bool)   {}
func (f *fakeBluetoothSession) ObserveButtonsReady(bool) {}
func (f *fakeBluetoothSession) ObserveHFPReady(bool)     {}

// ─── fakeChanReader ──────────────────────────────────────────────────────────

// fakeChanReader is a PacketReader fed through a channel. It parks on channels
// while it has nothing to deliver, so it works inside a synctest bubble, where
// mockReader's polling loop would never let the bubble settle.
type fakeChanReader struct {
	packets chan mockPacket
	closed  chan struct{}
	once    sync.Once
}

func newFakeChanReader() *fakeChanReader {
	return &fakeChanReader{
		packets: make(chan mockPacket),
		closed:  make(chan struct{}),
	}
}

func (f *fakeChanReader) ReadFromUDPAddrPort(b []byte) (int, netip.AddrPort, error) {
	select {
	case pkt := <-f.packets:
		return copy(b, pkt.data), pkt.src, nil
	case <-f.closed:
		return 0, netip.AddrPort{}, net.ErrClosed
	}
}

func (f *fakeChanReader) Close() error {
	f.once.Do(func() { close(f.closed) })

	return nil
}

// ─── fakeReader ──────────────────────────────────────────────────────────────

// fakeReader is the network of one talk group: what the mesh says there, and what happens
// when Start closes it.
type fakeReader struct {
	*fakeChanReader
	onClose func()
}

func (r *fakeReader) Close() error {
	r.onClose()

	return r.fakeChanReader.Close()
}

// ─── fakeMarkEncoder ─────────────────────────────────────────────────────────

// fakeMarkEncoder encodes a frame as its first sample, so that a test can tell
// from a sent packet whose frame it was. Like a real encoder it must never be
// used by two goroutines at once: calls has no lock on purpose, so that the race
// detector reports it when that happens.
type fakeMarkEncoder struct {
	onEncode  func() // called in the middle of every encode, may be nil
	encodeErr error
	calls     int
}

func (f *fakeMarkEncoder) Encode(pcm []int16, data []byte) (int, error) {
	return f.EncodeS16(pcm, data)
}

func (f *fakeMarkEncoder) EncodeS16(pcm []int16, out []byte) (int, error) {
	f.calls++

	if f.onEncode != nil {
		f.onEncode()
	}

	if f.encodeErr != nil {
		return 0, f.encodeErr
	}

	return binary.PutVarint(out, int64(pcm[0])), nil
}

func (f *fakeMarkEncoder) SetPacketLossPerc(int) error { return nil }
func (f *fakeMarkEncoder) Close() error                { return nil }

// ─── fakeHookSender ──────────────────────────────────────────────────────────

// fakeHookSender is an RTPSender that calls onSend for every packet and keeps
// nothing.
type fakeHookSender struct{ onSend func(payload []byte) }

func (f *fakeHookSender) Send(payload []byte) error {
	f.onSend(payload)

	return nil
}

// ─── fakeMic ─────────────────────────────────────────────────────────────────

// micSample is every sample of a frame from fakeMic.
const micSample = 1000

// fakeMic is the sound card under a real audio.BroadcastEncoder. Every Start
// delivers one frame of micSample, on the caller's goroutine.
type fakeMic[Info any] struct{ onFrame func([]int16) }

func (m *fakeMic[Info]) Start() error {
	frame := make([]int16, audiopool.FrameSize)
	for i := range frame {
		frame[i] = micSample
	}

	m.onFrame(frame)

	return nil
}

func (m *fakeMic[Info]) Stop() error  { return nil }
func (m *fakeMic[Info]) Close() error { return nil }

func (m *fakeMic[Info]) Info() Info {
	var none Info

	return none
}

// openFakeMic is passed to audio.NewBroadcastEncoder without type arguments. The
// audio package does not export the stream type that an opener returns, so the
// compiler has to fill it in: Stream is that type, and Info what its Info returns.
func openFakeMic[Stream interface{ Info() Info }, Info any](onFrame func([]int16)) (Stream, error) {
	return any(&fakeMic[Info]{onFrame: onFrame}).(Stream), nil
}

// ─── fakeParkedGate ──────────────────────────────────────────────────────────

// fakeParkedGate keeps frames waiting in the encoder until open is closed, and
// then asks the real gate about each one.
type fakeParkedGate struct {
	audio.TxGate
	open chan struct{}
}

func (g fakeParkedGate) Acquire() bool {
	<-g.open

	return g.TxGate.Acquire()
}

// ─── fakeSaver ───────────────────────────────────────────────────────────────

// fakeSaver is the config file that remembers the talk group.
type fakeSaver struct {
	mu    sync.Mutex // protects the fields below
	saved []int
	err   error
	takes time.Duration // how long a write takes
}

func (f *fakeSaver) save(group int) error {
	f.mu.Lock()
	takes := f.takes
	f.mu.Unlock()

	time.Sleep(takes)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.saved = append(f.saved, group)

	return f.err
}

// set says how the following writes go.
func (f *fakeSaver) set(takes time.Duration, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.takes, f.err = takes, err
}

// take returns what was written since the last call.
func (f *fakeSaver) take() []int {
	f.mu.Lock()
	defer f.mu.Unlock()

	saved := f.saved
	f.saved = nil

	return saved
}
