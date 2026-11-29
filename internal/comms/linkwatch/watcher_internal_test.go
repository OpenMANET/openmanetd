package linkwatch

import (
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWatcher_IsolatedAtKeepsMonotonicReading pins that the outage start used
// for arithmetic is the clock reading itself, monotonic part included. Boards
// without an RTC step the wall clock at NTP/GPS sync, so a start rebuilt from
// wall time (UnixNano) would yield a wrong outage length. == compares the
// monotonic reading as well as the wall time, which Equal would not.
func TestWatcher_IsolatedAtKeepsMonotonicReading(t *testing.T) {
	tests := []struct {
		name   string
		before []Counts // Steps taken before the one that isolates
	}{
		// Unknown → Isolated backdates the outage to startedAt.
		{name: "boot isolation"},
		// Connected → Isolated starts the outage at that Step's reading.
		{name: "link lost", before: []Counts{{Neighbors: 1}}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var (
				readings []time.Time
				counts   Counts
			)

			w := New(zerolog.Nop(), Deps{
				Probe:    func(time.Duration) (Counts, error) { return counts, nil },
				Settings: func() Settings { return Settings{} },
				Now: func() time.Time {
					now := time.Now()
					readings = append(readings, now)

					return now
				},
			})
			require.NotNil(t, w)

			for _, c := range tt.before {
				counts = c

				w.Step()
			}

			counts = Counts{}

			w.Step()
			require.Equal(t, StateIsolated, w.State())

			// Step reads the clock once: boot isolation uses New's reading.
			want := readings[len(readings)-1]
			if len(tt.before) == 0 {
				want = readings[0]
			}

			assert.True(t, w.isolatedAt == want, "isolatedAt %v must be the reading %v", w.isolatedAt, want)
		})
	}
}
