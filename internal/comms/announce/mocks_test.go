package announce

import (
	"testing"
	"time"
)

// fakeGatedEnqueue parks the player inside every enqueue call until the test
// releases it, so a test can act while a frame is in flight.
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

// wait returns the frame of the next enqueue call, which stays parked.
func (g *fakeGatedEnqueue) wait(t *testing.T) []int16 {
	t.Helper()

	select {
	case f := <-g.entered:
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for an enqueue call")

		return nil
	}
}

// releaseOne lets the parked call return.
func (g *fakeGatedEnqueue) releaseOne() { g.release <- struct{}{} }

// assertIdle fails if enqueue is called again within the window, which spans
// many frame intervals.
func (g *fakeGatedEnqueue) assertIdle(t *testing.T) {
	t.Helper()

	select {
	case <-g.entered:
		t.Fatal("unexpected frame after the playback was canceled")
	case <-time.After(200 * time.Millisecond):
	}
}

func (g *fakeGatedEnqueue) close() { close(g.stop) }
