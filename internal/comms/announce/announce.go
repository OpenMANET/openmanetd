// Package announce plays short pre-decoded voice clips ("talk group
// one" …) into the local speaker path when the active talk group
// changes. It is a plain consumer of the talkgroup event registry.
package announce

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

// frameInterval paces frame handoff to the playback buffer: one 20 ms
// frame per 20 ms, matching the malgo callback's consumption rate so
// the depth-4 PlaybackBuffer never fills in steady state.
const frameInterval = 20 * time.Millisecond

// requestKind says what a request asks Run to do. The kind is explicit so a
// zero Cue or channel can never read as a request of another kind.
type requestKind uint8

const (
	requestClip requestKind = iota + 1
	requestCue
	requestCancel
)

// request is one entry in the latest-wins slot: a voice clip by channel
// (requestClip), a synthesized cue (requestCue), or a stop (requestCancel).
type request struct {
	clip int
	kind requestKind
	cue  Cue
}

// Player owns clip playback. One goroutine (Run) paces frames into the
// injected enqueue; Announce is the non-blocking entry point.
type Player struct {
	log     zerolog.Logger
	clips   map[int][][]int16
	enqueue func([]int16) bool
	// req is the depth-1 latest-wins request slot: a rapid selector spin
	// announces only the final position. Cancel shares it.
	req chan request
	// interval overrides frame pacing in tests; 0 means frameInterval.
	interval time.Duration

	plays    atomic.Int64
	cuePlays atomic.Int64
	drops    atomic.Int64
}

// New decodes the embedded clips and returns a ready Player. enqueue
// hands one 960-sample frame to the playback path and reports whether
// it was accepted; it must not block.
func New(log zerolog.Logger, enqueue func([]int16) bool) (*Player, error) {
	clips, err := decodeClips(log)
	if err != nil {
		return nil, err
	}

	return &Player{
		log:     log,
		clips:   clips,
		enqueue: enqueue,
		req:     make(chan request, 1),
	}, nil
}

// Announce requests playback of channel's clip. Non-blocking: a pending
// request is replaced. Safe from any goroutine.
func (p *Player) Announce(channel int) { p.submit(request{kind: requestClip, clip: channel}) }

// Cue requests playback of a synthesized cue. Non-blocking, latest-wins
// with Announce and Cancel. Cue(0), the zero value, is a no-op.
// Nil-receiver safe.
func (p *Player) Cue(c Cue) {
	if p == nil || c == 0 {
		return
	}

	p.submit(request{kind: requestCue, cue: c})
}

// Cancel stops the clip or cue in flight. It shares the latest-wins slot, so
// it also drops a request Run has not started, and a later Announce or Cue
// replaces it. Non-blocking: Run acts on it at its next turn, so a frame it is
// already handing to enqueue still gets there. Nil-receiver safe.
func (p *Player) Cancel() {
	if p == nil {
		return
	}

	p.submit(request{kind: requestCancel})
}

func (p *Player) submit(r request) {
	// A request with nothing to play takes the slot only when it is free, so
	// that Run can log and drop it. Evicting a pending Cancel would leave the
	// canceled playback running.
	if !p.playable(r) {
		select {
		case p.req <- r:
		default:
		}

		return
	}

	for {
		select {
		case p.req <- r:
			return
		default:
			// Slot full: evict the stale request and retry.
			select {
			case <-p.req:
			default:
			}
		}
	}
}

// playable reports whether Run can act on r. The clips and the cue table are
// read-only after New, so any goroutine may call it.
func (p *Player) playable(r request) bool {
	switch r.kind {
	case requestCue:
		return CueFrames(r.cue) != nil
	case requestClip:
		_, ok := p.clips[r.clip]

		return ok
	default:
		return true
	}
}

// Run feeds clip frames into enqueue one per frame interval until ctx
// ends. A new request, including Cancel, aborts the in-flight clip or cue.
// The pacing ticker only exists while something is playing, so an idle
// announcer costs nothing.
func (p *Player) Run(ctx context.Context) {
	iv := p.interval
	if iv <= 0 {
		iv = frameInterval
	}

	var (
		frames [][]int16
		idx    int
		tick   *time.Ticker
		tickC  <-chan time.Time
	)

	stopTick := func() {
		if tick != nil {
			tick.Stop()

			tick, tickC = nil, nil
		}
	}
	defer stopTick()

	for {
		select {
		case <-ctx.Done():
			return
		case r := <-p.req:
			next, ok := p.resolve(r)
			if !ok {
				continue
			}

			frames, idx = next, 0
			if frames == nil {
				stopTick()

				continue
			}

			if tick == nil {
				tick = time.NewTicker(iv)
				tickC = tick.C
			}
		case <-tickC:
			// A pending request supersedes the playback in flight. Skip this
			// tick so no frame follows a Cancel that is already queued, even
			// when select picks the tick first.
			if len(p.req) > 0 {
				continue
			}

			if frames == nil {
				stopTick()

				continue
			}

			if !p.enqueue(frames[idx]) {
				p.drops.Add(1)
			}

			idx++
			if idx == len(frames) {
				frames = nil

				stopTick()
			}
		}
	}
}

// resolve returns the frames r plays and counts the playback; a cancel
// resolves to no frames. ok is false when r names nothing playable, which
// leaves the current playback as it is.
func (p *Player) resolve(r request) (frames [][]int16, ok bool) {
	if r.kind == requestCancel {
		return nil, true
	}

	if r.kind == requestCue {
		cue := CueFrames(r.cue)
		if cue == nil {
			p.log.Warn().Uint8("cue", uint8(r.cue)).Msg("announce: unknown cue")

			return nil, false
		}

		p.cuePlays.Add(1)

		return cue, true
	}

	clip, found := p.clips[r.clip]
	if !found {
		p.log.Warn().Int("channel", r.clip).Msg("announce: no clip for channel")

		return nil, false
	}

	p.plays.Add(1)

	return clip, true
}

// Plays returns the number of clip playbacks started. Nil-safe.
func (p *Player) Plays() int64 {
	if p == nil {
		return 0
	}

	return p.plays.Load()
}

// Snapshot is the announcer's instrumentation section.
type Snapshot struct {
	// Plays counts clip playbacks started since comms start.
	Plays int64 `json:"plays"`
	// FrameDrops counts frames enqueue refused: in comms, a full playback
	// buffer, no stream to take the frame, or a transmission in progress.
	FrameDrops int64 `json:"frame_drops"`
	// CuePlays counts link alert cues started since comms start.
	CuePlays int64 `json:"cue_plays"`
}

// Snapshot fills dst. Nil-receiver safe, zero-alloc.
func (p *Player) Snapshot(dst *Snapshot) {
	if dst == nil {
		return
	}

	if p == nil {
		*dst = Snapshot{}

		return
	}

	dst.Plays = p.plays.Load()
	dst.FrameDrops = p.drops.Load()
	dst.CuePlays = p.cuePlays.Load()
}
