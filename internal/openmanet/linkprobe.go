package openmanet

import (
	"time"

	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
)

// linkCounter is the batctl snapshot cache surface the comms link probe
// needs. handlers.BatctlSnapshotter satisfies it.
type linkCounter interface {
	LinkCounts(maxAge time.Duration) (neighbors, reachable int, err error)
	RequestRefresh()
}

// newLinkProbe adapts a linkCounter to the comms.LinkProbe the link
// watcher consumes.
func newLinkProbe(s linkCounter) comms.LinkProbe {
	return comms.LinkProbe{
		Counts: func(maxAge time.Duration) (linkwatch.Counts, error) {
			neighbors, reachable, err := s.LinkCounts(maxAge)
			if err != nil {
				return linkwatch.Counts{}, err
			}

			return linkwatch.Counts{Neighbors: neighbors, Reachable: reachable}, nil
		},
		Refresh: s.RequestRefresh,
	}
}
