package linkwatch_test

import (
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
)

type fakeClock struct {
	mu sync.Mutex // protects the fields below
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.t = c.t.Add(d)
}

type fakeProbe struct {
	mu         sync.Mutex // protects the fields below
	err        error
	counts     linkwatch.Counts
	lastMaxAge time.Duration
	calls      int
}

func (p *fakeProbe) probe(maxAge time.Duration) (linkwatch.Counts, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.calls++
	p.lastMaxAge = maxAge

	return p.counts, p.err
}

func (p *fakeProbe) set(c linkwatch.Counts, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.counts = c
	p.err = err
}

func (p *fakeProbe) getCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.calls
}

func (p *fakeProbe) getLastMaxAge() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.lastMaxAge
}

type recorder struct {
	mu        sync.Mutex // protects the fields below
	lastRx    time.Time
	settings  linkwatch.Settings
	restored  int
	refreshes int
	busy      bool
}

func (r *recorder) onRestored() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.restored++
}

func (r *recorder) refresh() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.refreshes++
}

func (r *recorder) isBusy() bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.busy
}

func (r *recorder) setBusy(b bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.busy = b
}

func (r *recorder) lastRemoteRx() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.lastRx
}

func (r *recorder) setLastRx(t time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.lastRx = t
}

func (r *recorder) getSettings() linkwatch.Settings {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.settings
}

func (r *recorder) setSettings(s linkwatch.Settings) {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.settings = s
}

func (r *recorder) getRestored() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.restored
}

func (r *recorder) getRefreshes() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.refreshes
}

// newWatcher wires a Watcher to the fakes. The recorder owns the live
// settings; s is the initial value.
func newWatcher(t *testing.T, p *fakeProbe, c *fakeClock, r *recorder, s *linkwatch.Settings) *linkwatch.Watcher {
	t.Helper()

	if s != nil {
		r.setSettings(*s)
	}

	return linkwatch.New(zerolog.Nop(), linkwatch.Deps{
		Probe:        p.probe,
		Refresh:      r.refresh,
		Settings:     r.getSettings,
		LastRemoteRx: r.lastRemoteRx,
		Busy:         r.isBusy,
		OnRestored:   r.onRestored,
		Now:          c.Now,
	})
}
