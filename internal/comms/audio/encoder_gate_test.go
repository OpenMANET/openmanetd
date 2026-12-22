package audio

import (
	"errors"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmanet/openmanetd/internal/comms/audiopool"
)

// newGatedEncoder returns an encoder whose gate, frame hook, codec and network are
// all log. Its encode goroutine does not run.
func newGatedEncoder(log *fakeFrameLog, gain float32) *BroadcastEncoder {
	be := &BroadcastEncoder{
		s: &fakeCaptureStream{},
		deps: Deps{
			Log:     zerolog.Nop(),
			Encoder: log,
			Gate:    log,
			OnFrame: log.onFrame,
			Send:    log.send,
			MicGain: gain,
		},
		encCh: make(chan *[]int16, broadcastEncoderChanDepth),
		done:  make(chan struct{}),
	}
	be.txEnabled.Store(true)

	return be
}

// runQueued runs the encode goroutine over everything that is queued, and returns
// when it is done.
func runQueued(be *BroadcastEncoder) {
	close(be.encCh)
	be.encodeLoop()
}

// levelFrame returns a frame in which every sample is v.
func levelFrame(v int16) []int16 {
	f := silentFrame()
	for i := range f {
		f[i] = v
	}

	return f
}

func TestBroadcastEncoder_GateRefuses(t *testing.T) {
	log := &fakeFrameLog{refuse: 2}
	be := newGatedEncoder(log, 0)

	be.captureCallback(levelFrame(3000))
	be.captureCallback(levelFrame(2000))
	be.captureCallback(levelFrame(1000))
	runQueued(be)

	assert.Equal(t, []string{"refuse", "refuse", "acquire", "hook", "encode", "send", "release"}, log.getEvents(),
		"a refused frame goes nowhere and is not released, and the next one is asked about again")

	var snap AudioEncoderSnapshot

	be.Snapshot(&snap)
	assert.Equal(t, int64(1), snap.FramesEncoded)
	assert.Zero(t, snap.EncodeErrors, "a refused frame is not an encode error")
	assert.Zero(t, snap.FramesDropped, "FramesDropped means that the encoder is too slow")
	assert.Equal(t, int64(1), snap.EncodeDurCount)
	assert.Equal(t, int32(1000), snap.CapturePeak, "the levels are those of the frames that were let in")
	assert.Equal(t, int32(1000), snap.PreEncodePeak)
}

func TestBroadcastEncoder_OnFrameAfterGain(t *testing.T) {
	log := &fakeFrameLog{}
	be := newGatedEncoder(log, 2)

	be.captureCallback(levelFrame(1000))
	be.captureCallback(levelFrame(-300))
	runQueued(be)

	frame := []string{"acquire", "hook", "encode", "send", "release"}
	assert.Equal(t, append(frame, frame...), log.getEvents(), "once per frame, before it is encoded and sent")
	assert.Equal(t, levelFrame(-600), log.hooked, "the hook gets the frame after gain")
	assert.Equal(t, log.hooked, log.encoded, "and it is the frame that goes to the mesh")
}

// Without a gate the hook still runs, and without a hook the gate still counts.
func TestBroadcastEncoder_GateAndOnFrameAreIndependent(t *testing.T) {
	t.Run("no gate", func(t *testing.T) {
		log := &fakeFrameLog{}
		be := newGatedEncoder(log, 0)
		be.deps.Gate = nil

		be.captureCallback(silentFrame())
		runQueued(be)

		assert.Equal(t, []string{"hook", "encode", "send"}, log.getEvents())
	})

	t.Run("no hook", func(t *testing.T) {
		log := &fakeFrameLog{}
		be := newGatedEncoder(log, 0)
		be.deps.OnFrame = nil

		be.captureCallback(silentFrame())
		runQueued(be)

		assert.Equal(t, []string{"acquire", "encode", "send", "release"}, log.getEvents())
	})
}

func TestBroadcastEncoder_GateReleasedOnFailure(t *testing.T) {
	t.Run("encode error", func(t *testing.T) {
		log := &fakeFrameLog{encodeErr: errors.New("boom")}
		be := newGatedEncoder(log, 0)

		be.captureCallback(silentFrame())
		runQueued(be)

		assert.Equal(t, []string{"acquire", "hook", "encode", "release"}, log.getEvents())
		assert.Equal(t, int64(1), be.encodeErrors.Load())
	})

	for _, tt := range []struct {
		in   string
		want []string
	}{
		{in: "hook", want: []string{"acquire", "hook", "release"}},
		{in: "encode", want: []string{"acquire", "hook", "encode", "release"}},
		{in: "send", want: []string{"acquire", "hook", "encode", "send", "release"}},
	} {
		t.Run("panic in "+tt.in, func(t *testing.T) {
			log := &fakeFrameLog{panicIn: tt.in}
			be := newGatedEncoder(log, 0)

			be.captureCallback(silentFrame())
			require.PanicsWithValue(t, tt.in, func() { runQueued(be) })

			assert.Equal(t, tt.want, log.getEvents())
		})
	}
}

func TestBroadcastEncoder_GateAndOnFrameAllocateNothing(t *testing.T) {
	gate := &fakeOpenGate{}
	hooked := 0
	be, _, _ := newTestBroadcastEncoder(t, &mockEncoder{})
	be.deps.Gate = gate
	be.deps.OnFrame = func([]int16) { hooked++ }
	be.deps.Send = func([]byte) {}

	// encodeOne puts each frame into a pool, so every one must be a new one. They do not
	// come out of the pool, because with the race detector sync.Pool drops a quarter of
	// what it is given. For the one pool left, of encode buffers, that averages half an
	// allocation, which AllocsPerRun rounds down.
	var frames [101][]int16
	for i := range frames {
		frames[i] = make([]int16, audiopool.FrameSize)
	}

	next := 0

	assert.Zero(t, testing.AllocsPerRun(100, func() {
		be.encodeOne(&frames[next])
		next++
	}))

	assert.Equal(t, 101, hooked, "AllocsPerRun runs once more than asked, to warm up")
	assert.Equal(t, fakeOpenGate{acquired: 101, released: 101}, *gate)
}
