package audio

import (
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// fakeCaptureStream satisfies captureStream so encoder tests can run
// without opening real audio hardware. Start/Stop/Close error injection
// works the same way as the parent package's mockStream.
type fakeCaptureStream struct {
	startErr   error
	stopErr    error
	closeErr   error
	info       streamInfo
	startCalls int
	stopCalls  int
	closeCalls int
}

func (f *fakeCaptureStream) Start() error {
	f.startCalls++

	return f.startErr
}

func (f *fakeCaptureStream) Stop() error {
	f.stopCalls++

	return f.stopErr
}

func (f *fakeCaptureStream) Close() error {
	f.closeCalls++

	return f.closeErr
}

func (f *fakeCaptureStream) Info() streamInfo { return f.info }

// mockEncoder satisfies codec.AudioEncoder. Each call records the input
// PCM frame (length only, to avoid copying samples) and returns either
// encodeErr or a fake fixed-size payload. sleepDur, if non-zero, makes
// every EncodeS16 sleep for that duration so encode-duration tracking
// can be exercised deterministically.
type mockEncoder struct {
	encodeErr    error
	setPercErr   error
	sleepDur     time.Duration
	calls        atomic.Int64
	lastPerc     atomic.Int64
	setPercCalls atomic.Int64
	payloadN     int
}

func (m *mockEncoder) Encode(pcm []int16, data []byte) (int, error) {
	return m.EncodeS16(pcm, data)
}

func (m *mockEncoder) EncodeS16(_ []int16, data []byte) (int, error) {
	m.calls.Add(1)

	if m.sleepDur > 0 {
		time.Sleep(m.sleepDur)
	}

	if m.encodeErr != nil {
		return 0, m.encodeErr
	}

	n := m.payloadN
	if n == 0 {
		n = 8
	}

	if n > len(data) {
		n = len(data)
	}

	for i := range n {
		data[i] = byte(i)
	}

	return n, nil
}

func (m *mockEncoder) SetPacketLossPerc(perc int) error {
	m.setPercCalls.Add(1)
	m.lastPerc.Store(int64(perc))

	return m.setPercErr
}

func (m *mockEncoder) Close() error { return nil }

// recordingSink captures every payload handed to a SendFn so encoder tests
// can assert on the number of forwarded frames and their contents.
type recordingSink struct {
	mu       sync.Mutex
	payloads [][]byte
}

func (s *recordingSink) send(p []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cp := make([]byte, len(p))
	copy(cp, p)
	s.payloads = append(s.payloads, cp)
}

func (s *recordingSink) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.payloads)
}

// fakeFrameLog records, in order, what happens to the frames that pass through an
// encoder. It is the gate, the frame hook, the codec and the network of that
// encoder, so the order between them can be checked.
type fakeFrameLog struct {
	encodeErr error
	panicIn   string // the event that panics
	events    []string
	hooked    []int16 // a copy of the frame that the hook got last
	encoded   []int16 // a copy of the frame that the codec got last
	refuse    int     // how many frames Acquire turns away before it lets one in
	mu        sync.Mutex
}

func (f *fakeFrameLog) note(event string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.events = append(f.events, event)

	if f.panicIn == event {
		panic(event)
	}
}

func (f *fakeFrameLog) getEvents() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.events)
}

func (f *fakeFrameLog) Acquire() bool {
	if f.refuse > 0 {
		f.refuse--
		f.note("refuse")

		return false
	}

	f.note("acquire")

	return true
}

func (f *fakeFrameLog) Release() { f.note("release") }

func (f *fakeFrameLog) onFrame(pcm []int16) {
	f.hooked = slices.Clone(pcm)
	f.note("hook")
}

func (f *fakeFrameLog) EncodeS16(pcm []int16, _ []byte) (int, error) {
	f.encoded = slices.Clone(pcm)
	f.note("encode")

	return 1, f.encodeErr
}

func (f *fakeFrameLog) Encode(pcm []int16, data []byte) (int, error) { return f.EncodeS16(pcm, data) }
func (f *fakeFrameLog) SetPacketLossPerc(int) error                  { return nil }
func (f *fakeFrameLog) Close() error                                 { return nil }

func (f *fakeFrameLog) send([]byte) { f.note("send") }

// fakeOpenGate lets every frame in and counts how often it was asked and released.
type fakeOpenGate struct{ acquired, released int }

func (g *fakeOpenGate) Acquire() bool {
	g.acquired++

	return true
}

func (g *fakeOpenGate) Release() { g.released++ }
