package announce

import (
	"math"
	"time"

	"github.com/openmanet/openmanetd/internal/comms/audiopool"
)

// Cue identifies a synthesized link-alert tone.
type Cue uint8

const (
	// CueNoPeers is the "Denied" tone: PTT refused, no mesh neighbour.
	CueNoPeers Cue = 1
	// CueLinkRestored is the "Rise" tone: a neighbour returned after an outage.
	CueLinkRestored Cue = 2
)

const (
	cueAmplitude = 0.2 * 32767
	cueRamp      = 5 * time.Millisecond
)

// Segment is one tone sweep. A zero frequency pair is silence.
type Segment struct {
	FromHz, ToHz float64
	Dur          time.Duration
}

// cueFrames is built once at package init and read-only afterwards.
//
//nolint:gochecknoglobals // precomputed immutable PCM, shared by all players
var cueFrames = map[Cue][][]int16{
	CueNoPeers: Synth([]Segment{
		{440, 440, 90 * time.Millisecond},
		{0, 0, 50 * time.Millisecond},
		{440, 440, 90 * time.Millisecond},
		{0, 0, 50 * time.Millisecond},
		{440, 440, 90 * time.Millisecond},
	}, cueRamp),
	CueLinkRestored: Synth([]Segment{
		{523, 523, 80 * time.Millisecond},
		{0, 0, 20 * time.Millisecond},
		{659, 659, 80 * time.Millisecond},
		{0, 0, 20 * time.Millisecond},
		{784, 784, 140 * time.Millisecond},
	}, cueRamp),
}

// CueFrames returns the precomputed frames for c, or nil for an unknown
// cue. The result is shared and must not be modified.
func CueFrames(c Cue) [][]int16 { return cueFrames[c] }

// Synth renders segs to 48 kHz mono PCM frames of audiopool.FrameSize
// samples, with a raised-cosine ramp at each segment edge. Phase resets to 0
// at the start of every tone segment and on every silence segment, so each
// tone starts at a zero crossing. The tail is zero-padded to a whole frame.
// The algorithm is mirrored in the browser.
func Synth(segs []Segment, ramp time.Duration) [][]int16 {
	rate := float64(audiopool.SampleRate)
	r := int(math.Round(rate * ramp.Seconds()))

	var pcm []int16

	for _, s := range segs {
		n := int(math.Round(rate * s.Dur.Seconds()))

		if s.FromHz == 0 && s.ToHz == 0 {
			pcm = append(pcm, make([]int16, n)...)

			continue
		}

		var phase float64

		den := float64(max(n-1, 1))

		for i := range n {
			f := s.FromHz + (s.ToHz-s.FromHz)*float64(i)/den

			gain := 1.0

			switch {
			case i < r:
				gain = 0.5 - 0.5*math.Cos(math.Pi*float64(i)/float64(r))
			case i >= n-r:
				gain = 0.5 - 0.5*math.Cos(math.Pi*float64(n-1-i)/float64(r))
			}

			pcm = append(pcm, int16(math.Sin(phase)*cueAmplitude*gain))
			phase += 2 * math.Pi * f / rate
		}
	}

	nf := (len(pcm) + audiopool.FrameSize - 1) / audiopool.FrameSize
	frames := make([][]int16, nf)

	for i := range frames {
		frame := make([]int16, audiopool.FrameSize)
		copy(frame, pcm[i*audiopool.FrameSize:])
		frames[i] = frame
	}

	return frames
}
