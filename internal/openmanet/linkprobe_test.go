package openmanet

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeLinkCounter struct {
	mu         sync.Mutex
	neighbors  int
	reachable  int
	err        error
	lastMaxAge time.Duration
	refreshes  int
}

func (f *fakeLinkCounter) LinkCounts(maxAge time.Duration) (int, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.lastMaxAge = maxAge

	return f.neighbors, f.reachable, f.err
}

func (f *fakeLinkCounter) RequestRefresh() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.refreshes++
}

func (f *fakeLinkCounter) state() (time.Duration, int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.lastMaxAge, f.refreshes
}

func TestNewLinkProbe_AdaptsCountsAndRefresh(t *testing.T) {
	t.Parallel()

	f := &fakeLinkCounter{neighbors: 2, reachable: 5}
	p := newLinkProbe(f)

	c, err := p.Counts(10 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, linkwatch.Counts{Neighbors: 2, Reachable: 5}, c)

	maxAge, _ := f.state()
	assert.Equal(t, 10*time.Second, maxAge)

	p.Refresh()

	_, refreshes := f.state()
	assert.Equal(t, 1, refreshes)

	f.mu.Lock()
	f.err = errors.New("batctl gone")
	f.mu.Unlock()

	_, err = p.Counts(time.Second)
	assert.Error(t, err)
}
