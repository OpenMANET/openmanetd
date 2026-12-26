package roapi

import (
	"slices"
	"time"
)

// heartbeats numbers the node's heartbeats in one session and knows which of them the
// device has not answered. Few wait at any time: one is sent every heartbeatEvery, and the
// session ends once the oldest has waited for unansweredAfter.
type heartbeats struct {
	sent   time.Time   // when the newest was sent, or when the session began
	queued []time.Time // when each unanswered one was queued, oldest first
	last   uint32      // id of the newest, 0 before the first
}

// next returns the id of a heartbeat that is sent at the time now. A tick can take long, so
// it may be queued much later.
func (h *heartbeats) next(now time.Time) uint32 {
	h.last++
	h.sent = now
	h.queued = append(h.queued, time.Now())

	return h.last
}

// answer notes that the device has read the heartbeat with that id, and so every earlier
// one. It ignores an id that was never sent, and one that is answered already, as 0 always
// is.
func (h *heartbeats) answer(id uint32) {
	if id > h.last {
		return
	}

	if later := int(h.last - id); later < len(h.queued) {
		h.queued = slices.Delete(h.queued, 0, len(h.queued)-later)
	}
}

// waitingFor is how long the oldest unanswered one has waited at the time now, 0 when none
// waits.
func (h *heartbeats) waitingFor(now time.Time) time.Duration {
	if len(h.queued) == 0 {
		return 0
	}

	return now.Sub(h.queued[0])
}
