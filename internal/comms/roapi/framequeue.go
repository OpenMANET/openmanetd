package roapi

import (
	"sync"
	"time"
)

// staleAfter is how long after the last Put the queued sound may still play.
// Beyond it, the talk it belonged to is over for the listener.
const staleAfter = 500 * time.Millisecond

// FrameQueue is a fixed ring of QueueFrames frames. One goroutine puts; any may
// get, finish or clear. Put never waits for room. Get returns nothing until start
// frames wait, which smooths out uneven delivery, and again after it ran empty.
//
// A consumer may be a real-time audio callback. No method allocates, and the
// lock is never held for longer than it takes to copy one frame.
type FrameQueue struct {
	newest time.Time // the last Put; protected by mu
	start  int       // frames that must wait before a talk begins to play; never changes

	mu      sync.Mutex // protects newest and the fields below
	head    int        // the oldest frame
	count   int        // frames waiting
	frames  [QueueFrames][FrameSamples]int16
	playing bool // Get may return frames; false again once the queue is empty
}

// NewFrameQueue returns an empty queue that begins to play once start frames
// wait. A start outside 1 to QueueFrames is moved to the nearer end, because a
// queue could otherwise never play.
func NewFrameQueue(start int) *FrameQueue {
	return &FrameQueue{start: min(max(start, 1), QueueFrames)}
}

// Put adds one frame. When the queue is full, the oldest frame goes and dropped
// is true. A short frame is filled up with silence.
func (q *FrameQueue) Put(pcm []int16) (dropped bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	now := time.Now()
	// Without this, the end of an old talk would count towards the start of this
	// one and play in front of it.
	q.clearStale(now)
	q.newest = now

	if q.count == QueueFrames {
		q.dropOldest()

		dropped = true
	}

	slot := &q.frames[(q.head+q.count)%QueueFrames]
	clear(slot[copy(slot[:], pcm):])

	q.count++
	if q.count >= q.start {
		q.playing = true
	}

	return dropped
}

// Finish says that the talk is over: Get may now return the frames that wait,
// even when they are fewer than start.
func (q *FrameQueue) Finish() {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.playing = q.count > 0
}

// Get copies the oldest frame into pcm. It returns false, and leaves pcm alone,
// when there is nothing to play.
func (q *FrameQueue) Get(pcm []int16) bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.clearStale(time.Now())

	if !q.playing {
		return false
	}

	copy(pcm, q.frames[q.head][:])
	q.dropOldest()

	return true
}

// Clear drops everything that waits.
func (q *FrameQueue) Clear() {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.clear()
}

// clearStale drops everything when the last Put is too long ago. The caller holds mu.
func (q *FrameQueue) clearStale(now time.Time) {
	if now.Sub(q.newest) > staleAfter {
		q.clear()
	}
}

// clear empties the queue. The caller holds mu.
func (q *FrameQueue) clear() {
	q.count = 0
	q.playing = false
}

// dropOldest removes one frame from a queue that is not empty. The caller holds mu.
func (q *FrameQueue) dropOldest() {
	q.head = (q.head + 1) % QueueFrames

	q.count--
	if q.count == 0 {
		q.playing = false
	}
}
