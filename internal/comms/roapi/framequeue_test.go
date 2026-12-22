package roapi_test

import (
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// numbered is a frame whose samples all hold v.
func numbered(v int) []int16 {
	pcm := make([]int16, roapi.FrameSamples)
	for i := range pcm {
		pcm[i] = int16(v)
	}

	return pcm
}

// putFrames queues the frames from..to and returns how many Puts reported a drop.
func putFrames(q *roapi.FrameQueue, from, to int) int {
	dropped := 0

	for v := from; v <= to; v++ {
		if q.Put(numbered(v)) {
			dropped++
		}
	}

	return dropped
}

// drain reads until the queue gives nothing and returns the frames' numbers.
func drain(t *testing.T, q *roapi.FrameQueue) []int {
	t.Helper()

	var got []int

	pcm := make([]int16, roapi.FrameSamples)
	for q.Get(pcm) {
		require.Equal(t, numbered(int(pcm[0])), pcm, "a frame must come out whole")

		got = append(got, int(pcm[0]))
		require.LessOrEqual(t, len(got), roapi.QueueFrames, "more frames than the queue holds")
	}

	return got
}

// withQueue runs fn with a new queue on fake time, so that a slow machine cannot
// make the frames stale.
func withQueue(t *testing.T, start int, fn func(t *testing.T, q *roapi.FrameQueue)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) { fn(t, roapi.NewFrameQueue(start)) })
}

func TestFrameQueue_StartsAtThree(t *testing.T) {
	withQueue(t, 3, func(t *testing.T, q *roapi.FrameQueue) {
		putFrames(q, 1, 2)
		assert.Empty(t, drain(t, q), "two frames are not enough to start")

		putFrames(q, 3, 3)
		assert.Equal(t, []int{1, 2, 3}, drain(t, q))

		putFrames(q, 4, 5)
		assert.Empty(t, drain(t, q), "it ran empty, so it needs three again")

		putFrames(q, 6, 6)
		assert.Equal(t, []int{4, 5, 6}, drain(t, q))
	})
}

func TestFrameQueue_StartIsKeptWithinTheRing(t *testing.T) {
	withQueue(t, 0, func(t *testing.T, q *roapi.FrameQueue) {
		assert.Empty(t, drain(t, q))
		putFrames(q, 1, 1)
		assert.Equal(t, []int{1}, drain(t, q))
	})

	withQueue(t, roapi.QueueFrames+1, func(t *testing.T, q *roapi.FrameQueue) {
		putFrames(q, 1, roapi.QueueFrames)
		assert.Len(t, drain(t, q), roapi.QueueFrames, "a full queue must play")
	})
}

func TestFrameQueue_FinishReleasesAShortTalk(t *testing.T) {
	withQueue(t, 3, func(t *testing.T, q *roapi.FrameQueue) {
		putFrames(q, 1, 1)
		q.Finish()
		assert.Equal(t, []int{1}, drain(t, q))

		putFrames(q, 2, 2)
		assert.Empty(t, drain(t, q), "the next talk needs three again")
	})
}

func TestFrameQueue_FinishOnAnEmptyQueue(t *testing.T) {
	withQueue(t, 3, func(t *testing.T, q *roapi.FrameQueue) {
		putFrames(q, 1, 3)
		assert.Len(t, drain(t, q), 3)

		q.Finish()
		putFrames(q, 4, 5)
		assert.Empty(t, drain(t, q), "a talk that left nothing must not start the next one early")
	})
}

func TestFrameQueue_DropsOldest(t *testing.T) {
	withQueue(t, 3, func(t *testing.T, q *roapi.FrameQueue) {
		assert.Zero(t, putFrames(q, 1, roapi.QueueFrames))
		assert.Equal(t, 2, putFrames(q, 11, 12))
		assert.Equal(t, []int{3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, drain(t, q))
	})
}

func TestFrameQueue_ShortFrameIsPaddedWithSilence(t *testing.T) {
	withQueue(t, 1, func(t *testing.T, q *roapi.FrameQueue) {
		// Fill every slot once, so that an unpadded one would show old samples.
		putFrames(q, 1, roapi.QueueFrames)
		drain(t, q)

		q.Put([]int16{7, 7})

		want := make([]int16, roapi.FrameSamples)
		want[0], want[1] = 7, 7

		got := numbered(9)
		require.True(t, q.Get(got))
		assert.Equal(t, want, got)
	})
}

func TestFrameQueue_NeverPlaysStaleSound(t *testing.T) {
	const limit = 500 * time.Millisecond

	tests := map[string]func(t *testing.T, q *roapi.FrameQueue){
		"at the limit it still plays": func(t *testing.T, q *roapi.FrameQueue) {
			putFrames(q, 1, 3)
			time.Sleep(limit)
			assert.Equal(t, []int{1, 2, 3}, drain(t, q))
		},
		"past the limit it is gone": func(t *testing.T, q *roapi.FrameQueue) {
			putFrames(q, 1, 3)
			time.Sleep(limit + time.Millisecond)
			assert.Empty(t, drain(t, q))
		},
		"a finished talk goes stale too": func(t *testing.T, q *roapi.FrameQueue) {
			putFrames(q, 1, 1)
			q.Finish()
			time.Sleep(limit + time.Millisecond)
			assert.Empty(t, drain(t, q))
			putFrames(q, 2, 3)
			assert.Empty(t, drain(t, q), "the next talk needs three again")
		},
		"only the newest frame's age counts": func(t *testing.T, q *roapi.FrameQueue) {
			for v := 1; v <= 3; v++ {
				putFrames(q, v, v)
				time.Sleep(limit - 100*time.Millisecond)
			}

			assert.Equal(t, []int{1, 2, 3}, drain(t, q))
		},
		"the next talk does not bring old frames back": func(t *testing.T, q *roapi.FrameQueue) {
			putFrames(q, 1, 2)
			time.Sleep(limit + time.Millisecond)
			assert.Zero(t, putFrames(q, 3, 4))
			assert.Empty(t, drain(t, q), "the two old frames must not count")
			putFrames(q, 5, 5)
			assert.Equal(t, []int{3, 4, 5}, drain(t, q))
		},
	}

	for name, fn := range tests {
		t.Run(name, func(t *testing.T) { withQueue(t, 3, fn) })
	}
}

func TestFrameQueue_Clear(t *testing.T) {
	withQueue(t, 3, func(t *testing.T, q *roapi.FrameQueue) {
		putFrames(q, 1, 5)
		q.Clear()
		assert.Empty(t, drain(t, q))

		putFrames(q, 6, 7)
		assert.Empty(t, drain(t, q), "it needs three again")
		putFrames(q, 8, 8)
		assert.Equal(t, []int{6, 7, 8}, drain(t, q))
	})
}

// TestFrameQueue_TwoGoroutines is for the race detector: whole frames come out,
// in order, while the producer runs.
func TestFrameQueue_TwoGoroutines(t *testing.T) {
	const frames = 2000

	withQueue(t, 1, func(t *testing.T, q *roapi.FrameQueue) {
		var producer sync.WaitGroup

		producer.Go(func() { putFrames(q, 1, frames) })

		pcm := make([]int16, roapi.FrameSamples)
		last := 0

		for last < frames {
			if !q.Get(pcm) {
				runtime.Gosched()

				continue
			}

			require.Greater(t, int(pcm[0]), last, "frames must stay in order")
			last = int(pcm[0])
			require.Equal(t, numbered(last), pcm, "a frame must come out whole")
		}

		producer.Wait()
	})
}

func TestFrameQueue_ZeroAlloc(t *testing.T) {
	q := roapi.NewFrameQueue(3)
	pcm := numbered(1)

	allocs := testing.AllocsPerRun(100, func() {
		for range roapi.QueueFrames + 1 {
			q.Put(pcm)
		}

		q.Finish()
		q.Get(pcm)
		q.Clear()
	})

	assert.Zero(t, allocs)
}
