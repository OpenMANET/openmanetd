// Package linkwatch tracks whether this node can hear any live mesh
// neighbor, and turns that into two comms behaviors: refusing PTT while
// isolated, and announcing when a long outage ends.
//
// Step samples the neighbor probe once per interval:
//
//   - A probe error counts as an error only. The state and the outage clock
//     are left alone, so a failing probe never starts, ends, or extends an
//     outage. The Unknown state is never treated as isolated.
//   - Zero neighbors moves any non-Isolated state to Isolated. Leaving
//     Unknown that way backdates the outage to process start, because boot
//     without a link is an outage.
//   - Any neighbor moves the state to Connected. Leaving Isolated records
//     the outage length and, when the restored tone is on and the outage
//     lasted at least RestoredAfter, queues one restored cue. Unknown to
//     Connected never queues a cue.
//   - A queued cue plays as soon as Busy reports false. Every Step first
//     re-validates it against that tick's settings and state: it is dropped
//     (counted in restored_dropped) once RestoredTone is off, the state is
//     no longer Connected, or it has waited longer than RestoredMaxDefer,
//     busy or not.
//
// IsolatedNow is the PTT-side predicate. It fails open: recent peer RTP,
// a probe error, or any neighbor all mean "not isolated". Only a clean
// zero-neighbor probe returns true, and it then asks the cache to refresh
// so a returning neighbor is noticed on the next press.
//
// No lock is used. State and counters are atomics; pendingSince is touched
// only by Step.
package linkwatch

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

// State is the link state as seen by the watcher.
type State uint32

// Link states.
const (
	StateUnknown State = iota
	StateConnected
	StateIsolated
)

// String returns the lowercase wire name of s.
func (s State) String() string {
	switch s {
	case StateConnected:
		return "connected"
	case StateIsolated:
		return "isolated"
	case StateUnknown:
		return "unknown"
	default:
		return "unknown"
	}
}

// Timing defaults.
const (
	DefaultInterval    = 2 * time.Second
	DefaultPeerTimeout = 10 * time.Second
	RestoredMaxDefer   = 30 * time.Second
)

// Settings are the live-read operator settings.
type Settings struct {
	NoPeersBlock  bool
	RestoredTone  bool
	RestoredAfter time.Duration
	PeerTimeout   time.Duration // <= 0 means DefaultPeerTimeout
}

// Counts is one probe result.
type Counts struct{ Neighbors, Reachable int }

// Deps are the watcher's collaborators.
//
// Probe, Settings and Now are called from Step on the watcher goroutine and
// from IsolatedNow on PTT and RPC goroutines at the same time, so each must
// be safe for concurrent use. Probe must report a not-ready snapshot as an
// error, never as zero neighbors, so it reads as Unknown and fails open.
// Refresh is called from IsolatedNow on the PTT path and must not block.
type Deps struct {
	Probe        func(maxAge time.Duration) (Counts, error) // required
	Refresh      func()                                     // optional: ask the cache to refresh early
	Settings     func() Settings                            // required; re-read on every use
	LastRemoteRx func() time.Time                           // optional: newest peer RTP; zero = never
	Busy         func() bool                                // optional: TX or RX active
	OnRestored   func()                                     // optional: play the restored cue
	Now          func() time.Time                           // nil = time.Now
	Interval     time.Duration                              // <= 0 = DefaultInterval
}

// Status is a point-in-time view for the API.
type Status struct {
	IsolatedSince time.Time // zero unless StateIsolated; wall clock, display only
	LastOutage    time.Duration
	// IsolatedFor is the elapsed isolation on the monotonic clock; zero
	// unless StateIsolated. Use it, not IsolatedSince, for elapsed time.
	IsolatedFor  time.Duration
	Reachable    int
	State        State
	RestoredCues uint32
}

// Snapshot is the instrumentation view.
type Snapshot struct {
	State           string `json:"state"`
	LiveNeighbors   int    `json:"live_neighbors"`
	ReachableNodes  int    `json:"reachable_nodes"`
	Transitions     int64  `json:"transitions"`
	ProbeErrors     int64  `json:"probe_errors"`
	PTTBlocked      int64  `json:"ptt_blocked"`
	RestoredCues    int64  `json:"restored_cues"`
	RestoredDropped int64  `json:"restored_dropped"`
	LastOutageNs    int64  `json:"last_outage_ns"`
}

// Watcher is the link state machine. The zero value is not usable; use New.
type Watcher struct {
	log          zerolog.Logger
	startedAt    time.Time
	pendingSince time.Time // Step only
	// isolatedAt is the outage start used for arithmetic. It keeps its
	// monotonic reading; the isolatedSince atomic is wall-clock display only.
	// Boards without an RTC step the wall clock at NTP/GPS sync.
	isolatedAt time.Time // Step only
	deps       Deps

	// isolatedOffset is isolatedAt.Sub(startedAt) in nanoseconds, written by
	// Step before it publishes StateIsolated. Status subtracts it from
	// Now().Sub(startedAt), so the elapsed isolation is monotonic-clock
	// arithmetic with no wall-clock reading involved.
	isolatedOffset  atomic.Int64
	isolatedSince   atomic.Int64 // unix nanos; 0 = not isolated
	lastOutage      atomic.Int64
	neighbors       atomic.Int64
	reachable       atomic.Int64
	transitions     atomic.Int64
	probeErrors     atomic.Int64
	pttBlocked      atomic.Int64
	restoredDropped atomic.Int64
	restoredCues    atomic.Uint32
	state           atomic.Uint32
	interval        time.Duration

	hasPending bool // Step only
}

// New returns a watcher in StateUnknown, or nil if Probe or Settings is nil.
func New(log zerolog.Logger, d Deps) *Watcher {
	if d.Probe == nil || d.Settings == nil {
		return nil
	}

	if d.Now == nil {
		d.Now = time.Now
	}

	interval := d.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}

	return &Watcher{
		log:       log,
		deps:      d,
		interval:  interval,
		startedAt: d.Now(),
	}
}

// Run samples on a ticker until ctx is done.
func (w *Watcher) Run(ctx context.Context) {
	if w == nil {
		return
	}

	t := time.NewTicker(w.interval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.Step()
		}
	}
}

func (w *Watcher) peerTimeout(s Settings) time.Duration {
	if s.PeerTimeout <= 0 {
		return DefaultPeerTimeout
	}

	return s.PeerTimeout
}

// Step takes one probe sample and flushes any pending restored cue. Step
// must not run concurrently with itself: Run is its only caller in
// production, and tests call it from one goroutine.
func (w *Watcher) Step() {
	if w == nil {
		return
	}

	now := w.deps.Now()
	s := w.deps.Settings()

	c, err := w.deps.Probe(w.peerTimeout(s))
	if err != nil {
		w.probeErrors.Add(1)
	} else {
		w.apply(now, s, c)
	}

	w.flush(now, s)
}

func (w *Watcher) apply(now time.Time, s Settings, c Counts) {
	w.neighbors.Store(int64(c.Neighbors))
	w.reachable.Store(int64(c.Reachable))

	prev := State(w.state.Load())

	if c.Neighbors <= 0 {
		if prev == StateIsolated {
			return
		}

		since := now
		if prev == StateUnknown {
			since = w.startedAt
		}

		w.isolatedAt = since
		w.isolatedOffset.Store(int64(since.Sub(w.startedAt)))
		w.isolatedSince.Store(since.UnixNano())
		w.setState(StateIsolated, prev)

		return
	}

	if prev == StateIsolated {
		outage := now.Sub(w.isolatedAt)
		w.lastOutage.Store(int64(outage))
		w.isolatedSince.Store(0)

		if s.RestoredTone && outage >= s.RestoredAfter {
			w.pendingSince = now
			w.hasPending = true
		}
	}

	if prev != StateConnected {
		w.setState(StateConnected, prev)
	}
}

func (w *Watcher) setState(to, from State) {
	w.state.Store(uint32(to))
	w.transitions.Add(1)
	w.log.Info().Str("from", from.String()).Str("to", to.String()).Msg("linkwatch: state change")
}

// flush plays or drops the pending restored cue. It re-validates the cue
// against this tick's settings and state first, so a cue deferred while busy
// never plays after the tone was turned off, after the link dropped again,
// or after RestoredMaxDefer (a cue pending exactly RestoredMaxDefer is kept).
func (w *Watcher) flush(now time.Time, s Settings) {
	if !w.hasPending {
		return
	}

	if !s.RestoredTone || State(w.state.Load()) != StateConnected || now.Sub(w.pendingSince) > RestoredMaxDefer {
		w.hasPending = false
		w.restoredDropped.Add(1)

		return
	}

	if w.deps.Busy != nil && w.deps.Busy() {
		return
	}

	w.hasPending = false

	if w.deps.OnRestored != nil {
		w.deps.OnRestored()
	}

	w.restoredCues.Add(1)
}

// State returns the current state.
func (w *Watcher) State() State {
	if w == nil {
		return StateUnknown
	}

	return State(w.state.Load())
}

// IsolatedNow reports whether PTT should be refused for lack of a link.
// It fails open on every uncertainty. An isolated answer asks the link cache
// to refresh, so the next press is judged on fresh data.
func (w *Watcher) IsolatedNow() bool {
	if !w.Isolated() {
		return false
	}

	if w.deps.Refresh != nil {
		w.deps.Refresh()
	}

	return true
}

// Isolated is IsolatedNow without the refresh request, for callers that ask
// once per audio frame.
func (w *Watcher) Isolated() bool {
	if w == nil {
		return false
	}

	s := w.deps.Settings()
	timeout := w.peerTimeout(s)

	if w.deps.LastRemoteRx != nil {
		if rx := w.deps.LastRemoteRx(); !rx.IsZero() && w.deps.Now().Sub(rx) <= timeout {
			return false
		}
	}

	c, err := w.deps.Probe(timeout)

	return err == nil && c.Neighbors == 0
}

// NotePTTBlocked counts one refused PTT press.
func (w *Watcher) NotePTTBlocked() {
	if w == nil {
		return
	}

	w.pttBlocked.Add(1)
}

// Status returns the API view.
func (w *Watcher) Status() Status {
	if w == nil {
		return Status{}
	}

	st := Status{
		State:        State(w.state.Load()),
		Reachable:    int(w.reachable.Load()),
		LastOutage:   time.Duration(w.lastOutage.Load()),
		RestoredCues: w.restoredCues.Load(),
	}

	if st.State == StateIsolated {
		if ns := w.isolatedSince.Load(); ns != 0 {
			st.IsolatedSince = time.Unix(0, ns)
		}

		// Load the offset before reading the clock: Step stored it before
		// publishing StateIsolated, so this Now is never earlier than the
		// outage start. The clamp only guards a fake clock moving backwards.
		offset := time.Duration(w.isolatedOffset.Load())
		st.IsolatedFor = max(w.deps.Now().Sub(w.startedAt)-offset, 0)
	}

	return st
}

// RestoredCues returns how many restored cues have played.
func (w *Watcher) RestoredCues() uint32 {
	if w == nil {
		return 0
	}

	return w.restoredCues.Load()
}

// Snapshot fills dst with the instrumentation view.
func (w *Watcher) Snapshot(dst *Snapshot) {
	if w == nil {
		*dst = Snapshot{State: StateUnknown.String()}

		return
	}

	*dst = Snapshot{
		State:           State(w.state.Load()).String(),
		LiveNeighbors:   int(w.neighbors.Load()),
		ReachableNodes:  int(w.reachable.Load()),
		Transitions:     w.transitions.Load(),
		ProbeErrors:     w.probeErrors.Load(),
		PTTBlocked:      w.pttBlocked.Load(),
		RestoredCues:    int64(w.restoredCues.Load()),
		RestoredDropped: w.restoredDropped.Load(),
		LastOutageNs:    w.lastOutage.Load(),
	}
}
