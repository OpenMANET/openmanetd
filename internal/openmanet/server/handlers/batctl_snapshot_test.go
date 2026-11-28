package handlers_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	batmanadv "github.com/openmanet/openmanetd/internal/batman-adv"
	"github.com/openmanet/openmanetd/internal/openmanet/server/handlers"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// nopVisFetch satisfies the snapshotter's vis fetcher without forking the
// batadv-vis binary; the default fetcher would exec the real tool (which
// is absent from the CI environment) and fail the tests that don't care
// about vis data.
func nopVisFetch(context.Context) (*batmanadv.VisDoc, error) {
	return nil, batmanadv.ErrVisUnavailable
}

// newTestSnapshotter builds a BatctlSnapshotter whose fetchers are all
// fake and whose Interval is deliberately long so refreshes only happen
// when the test explicitly invokes refresh() via Start.
func newTestSnapshotter(
	origFn func() ([]batmanadv.Originator, error),
	neighFn func() (*batmanadv.Neighbors, error),
	cfgFn func(string) (*batmanadv.MeshConfig, error),
	gwFn func(string) (*batmanadv.Gateways, error),
	hostsFn func(string) (*batmanadv.BatHosts, error),
) *handlers.BatctlSnapshotter {
	return &handlers.BatctlSnapshotter{
		Log:              zerolog.Nop(),
		Interval:         time.Hour,
		Iface:            "bat0",
		BatHostsPath:     "/tmp/bat-hosts",
		FetchOriginators: origFn,
		FetchNeighbors:   neighFn,
		FetchMeshConfig:  cfgFn,
		FetchGateways:    gwFn,
		FetchBatHosts:    hostsFn,
		FetchVis:         nopVisFetch,
	}
}

func TestBatctlSnapshotter_AccessorsReturnNotReadyBeforeStart(t *testing.T) {
	s := newTestSnapshotter(nil, nil, nil, nil, nil)

	_, err := s.GetOriginators()
	require.ErrorIs(t, err, handlers.ErrBatctlSnapshotNotReady)

	_, err = s.GetMeshNeighbors()
	require.ErrorIs(t, err, handlers.ErrBatctlSnapshotNotReady)

	_, err = s.GetMeshConfig("bat0")
	require.ErrorIs(t, err, handlers.ErrBatctlSnapshotNotReady)

	_, err = s.GetMeshGateways("bat0")
	require.ErrorIs(t, err, handlers.ErrBatctlSnapshotNotReady)

	_, err = s.ParseBatHosts("/tmp/bat-hosts")
	require.ErrorIs(t, err, handlers.ErrBatctlSnapshotNotReady)

	_, err = s.GetMeshVis(context.Background())
	require.ErrorIs(t, err, handlers.ErrBatctlSnapshotNotReady)
}

func TestBatctlSnapshotter_StartWarmsCache(t *testing.T) {
	wantOrig := []batmanadv.Originator{{OrigAddress: "aa:bb:cc:dd:ee:ff"}}
	wantNeighbors := &batmanadv.Neighbors{}
	wantCfg := &batmanadv.MeshConfig{}
	wantGws := &batmanadv.Gateways{}
	wantHosts := &batmanadv.BatHosts{}

	s := newTestSnapshotter(
		func() ([]batmanadv.Originator, error) { return wantOrig, nil },
		func() (*batmanadv.Neighbors, error) { return wantNeighbors, nil },
		func(string) (*batmanadv.MeshConfig, error) { return wantCfg, nil },
		func(string) (*batmanadv.Gateways, error) { return wantGws, nil },
		func(string) (*batmanadv.BatHosts, error) { return wantHosts, nil },
	)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	s.Start(ctx)

	gotOrig, err := s.GetOriginators()
	require.NoError(t, err)
	assert.Equal(t, wantOrig, gotOrig)

	gotNeighbors, err := s.GetMeshNeighbors()
	require.NoError(t, err)
	assert.Same(t, wantNeighbors, gotNeighbors)

	gotCfg, err := s.GetMeshConfig("bat0")
	require.NoError(t, err)
	assert.Same(t, wantCfg, gotCfg)

	gotGws, err := s.GetMeshGateways("bat0")
	require.NoError(t, err)
	assert.Same(t, wantGws, gotGws)

	gotHosts, err := s.ParseBatHosts("/tmp/bat-hosts")
	require.NoError(t, err)
	assert.Same(t, wantHosts, gotHosts)
}

func TestBatctlSnapshotter_AccessorsSurfaceFetchErrors(t *testing.T) {
	wantErr := errors.New("batctl failed")

	s := newTestSnapshotter(
		func() ([]batmanadv.Originator, error) { return nil, wantErr },
		func() (*batmanadv.Neighbors, error) { return nil, wantErr },
		func(string) (*batmanadv.MeshConfig, error) { return nil, wantErr },
		func(string) (*batmanadv.Gateways, error) { return nil, wantErr },
		func(string) (*batmanadv.BatHosts, error) { return nil, wantErr },
	)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	s.Start(ctx)

	_, err := s.GetOriginators()
	assert.ErrorIs(t, err, wantErr)

	_, err = s.GetMeshNeighbors()
	assert.ErrorIs(t, err, wantErr)

	_, err = s.GetMeshConfig("bat0")
	assert.ErrorIs(t, err, wantErr)

	_, err = s.GetMeshGateways("bat0")
	assert.ErrorIs(t, err, wantErr)

	_, err = s.ParseBatHosts("/tmp/bat-hosts")
	assert.ErrorIs(t, err, wantErr)
}

func TestBatctlSnapshotter_ListGatewaysLowercasesMACs(t *testing.T) {
	gws := &batmanadv.Gateways{
		{OrigAddress: "AA:BB:CC:DD:EE:FF"},
		{OrigAddress: "11:22:33:44:55:66"},
	}

	s := newTestSnapshotter(
		func() ([]batmanadv.Originator, error) { return nil, nil },
		func() (*batmanadv.Neighbors, error) { return nil, nil },
		func(string) (*batmanadv.MeshConfig, error) { return nil, nil },
		func(string) (*batmanadv.Gateways, error) { return gws, nil },
		func(string) (*batmanadv.BatHosts, error) { return nil, nil },
	)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	s.Start(ctx)

	got, err := s.ListGateways()
	require.NoError(t, err)
	assert.Contains(t, got, "aa:bb:cc:dd:ee:ff")
	assert.Contains(t, got, "11:22:33:44:55:66")
	assert.Len(t, got, 2)
}

func TestBatctlSnapshotter_ListGatewaysReturnsEmptyMapWhenNoGateways(t *testing.T) {
	s := newTestSnapshotter(
		func() ([]batmanadv.Originator, error) { return nil, nil },
		func() (*batmanadv.Neighbors, error) { return nil, nil },
		func(string) (*batmanadv.MeshConfig, error) { return nil, nil },
		func(string) (*batmanadv.Gateways, error) { return nil, nil },
		func(string) (*batmanadv.BatHosts, error) { return nil, nil },
	)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	s.Start(ctx)

	got, err := s.ListGateways()
	require.NoError(t, err)
	assert.NotNil(t, got)
	assert.Empty(t, got)
}

func TestBatctlSnapshotter_GetMeshVisReturnsCached(t *testing.T) {
	wantDoc := &batmanadv.VisDoc{SourceVersion: "2025.4", Algorithm: 15}

	s := &handlers.BatctlSnapshotter{
		Log:              zerolog.Nop(),
		Interval:         time.Hour,
		Iface:            "bat0",
		FetchOriginators: func() ([]batmanadv.Originator, error) { return nil, nil },
		FetchNeighbors:   func() (*batmanadv.Neighbors, error) { return nil, nil },
		FetchMeshConfig:  func(string) (*batmanadv.MeshConfig, error) { return nil, nil },
		FetchGateways:    func(string) (*batmanadv.Gateways, error) { return nil, nil },
		FetchBatHosts:    func(string) (*batmanadv.BatHosts, error) { return nil, nil },
		FetchVis:         func(context.Context) (*batmanadv.VisDoc, error) { return wantDoc, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	s.Start(ctx)

	got, err := s.GetMeshVis(context.Background())
	require.NoError(t, err)
	assert.Same(t, wantDoc, got)
}

func TestBatctlSnapshotter_GetMeshVisSurfacesUnavailable(t *testing.T) {
	s := &handlers.BatctlSnapshotter{
		Log:              zerolog.Nop(),
		Interval:         time.Hour,
		Iface:            "bat0",
		FetchOriginators: func() ([]batmanadv.Originator, error) { return nil, nil },
		FetchNeighbors:   func() (*batmanadv.Neighbors, error) { return nil, nil },
		FetchMeshConfig:  func(string) (*batmanadv.MeshConfig, error) { return nil, nil },
		FetchGateways:    func(string) (*batmanadv.Gateways, error) { return nil, nil },
		FetchBatHosts:    func(string) (*batmanadv.BatHosts, error) { return nil, nil },
		FetchVis: func(context.Context) (*batmanadv.VisDoc, error) {
			return nil, batmanadv.ErrVisUnavailable
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	s.Start(ctx)

	_, err := s.GetMeshVis(context.Background())
	assert.ErrorIs(t, err, batmanadv.ErrVisUnavailable)
}

func TestBatctlSnapshotter_BackgroundLoopStopsOnContextCancel(t *testing.T) {
	var origCalls atomic.Int64

	s := &handlers.BatctlSnapshotter{
		Log:      zerolog.Nop(),
		Interval: 10 * time.Millisecond,
		Iface:    "bat0",
		FetchOriginators: func() ([]batmanadv.Originator, error) {
			origCalls.Add(1)

			return nil, nil
		},
		FetchNeighbors:  func() (*batmanadv.Neighbors, error) { return nil, nil },
		FetchMeshConfig: func(string) (*batmanadv.MeshConfig, error) { return nil, nil },
		FetchGateways:   func(string) (*batmanadv.Gateways, error) { return nil, nil },
		FetchBatHosts:   func(string) (*batmanadv.BatHosts, error) { return nil, nil },
		FetchVis:        nopVisFetch,
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)

	// Let the loop tick a couple of times.
	require.Eventually(
		t,
		func() bool { return origCalls.Load() >= 2 },
		500*time.Millisecond,
		5*time.Millisecond,
	)

	cancel()

	// After cancel, the call count must stabilize.
	settled := origCalls.Load()

	time.Sleep(50 * time.Millisecond)
	assert.LessOrEqual(t, origCalls.Load()-settled, int64(1),
		"goroutine should stop refreshing after context cancel")
}

func linkCountsSnapshotter(
	orig []batmanadv.Originator,
	neigh *batmanadv.Neighbors,
	neighErr error,
	now func() time.Time,
) *handlers.BatctlSnapshotter {
	s := newTestSnapshotter(
		func() ([]batmanadv.Originator, error) { return orig, nil },
		func() (*batmanadv.Neighbors, error) { return neigh, neighErr },
		func(string) (*batmanadv.MeshConfig, error) { return nil, nil },
		func(string) (*batmanadv.Gateways, error) { return nil, nil },
		func(string) (*batmanadv.BatHosts, error) { return nil, nil },
	)
	s.Now = now

	return s
}

func TestBatctlSnapshotter_LinkCountsNotReady(t *testing.T) {
	s := newTestSnapshotter(nil, nil, nil, nil, nil)

	n, r, err := s.LinkCounts(10 * time.Second)
	require.ErrorIs(t, err, handlers.ErrBatctlSnapshotNotReady)
	assert.Zero(t, n)
	assert.Zero(t, r)
}

func TestBatctlSnapshotter_LinkCountsBoundary(t *testing.T) {
	t0 := time.Unix(1_000_000, 0)
	neigh := batmanadv.Neighbors{
		{HardIfname: "vxlan0", LastSeenMsecs: 500},
		{HardIfname: "wlan0", LastSeenMsecs: 9_000},
		{HardIfname: "wlan0", LastSeenMsecs: 10_000},
		{HardIfname: "wlan0", LastSeenMsecs: 10_001},
		{HardIfname: "wlan0", LastSeenMsecs: 250_000},
	}
	orig := []batmanadv.Originator{
		{Best: true, LastSeenMs: 1_000},
		{Best: true, LastSeenMs: 10_000},
		{Best: true, LastSeenMs: 10_001},
		{Best: false, LastSeenMs: 1_000},
	}
	s := linkCountsSnapshotter(orig, &neigh, nil, func() time.Time { return t0 })
	s.Start(t.Context())

	n, r, err := s.LinkCounts(10 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, 3, n)
	assert.Equal(t, 2, r)
}

func TestBatctlSnapshotter_LinkCountsAgesByCache(t *testing.T) {
	t0 := time.Unix(1_000_000, 0)

	var offsetNs atomic.Int64

	now := func() time.Time { return t0.Add(time.Duration(offsetNs.Load())) }
	neigh := batmanadv.Neighbors{
		{HardIfname: "wlan0", LastSeenMsecs: 6_000},
		{HardIfname: "wlan0", LastSeenMsecs: 8_000},
	}
	s := linkCountsSnapshotter(nil, &neigh, nil, now)
	s.Start(t.Context())

	offsetNs.Store(int64(3 * time.Second))

	n, _, err := s.LinkCounts(10 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

// TestBatctlSnapshotter_LinkCountsStaleCacheIsError pins fail-open on a
// wedged refresh: once the cache itself is older than maxAge no row can be
// fresh, so LinkCounts must report Unknown (an error), never 0 neighbours.
func TestBatctlSnapshotter_LinkCountsStaleCacheIsError(t *testing.T) {
	t0 := time.Unix(1_000_000, 0)

	var offsetNs atomic.Int64

	now := func() time.Time { return t0.Add(time.Duration(offsetNs.Load())) }
	neigh := batmanadv.Neighbors{{HardIfname: "wlan0", LastSeenMsecs: 100}}
	s := linkCountsSnapshotter(nil, &neigh, nil, now)
	s.Start(t.Context())

	offsetNs.Store(int64(10 * time.Second))

	n, _, err := s.LinkCounts(10 * time.Second)
	require.NoError(t, err, "a cache exactly maxAge old is not stale")
	assert.Zero(t, n)

	offsetNs.Store(int64(time.Minute))

	n, r, err := s.LinkCounts(10 * time.Second)
	require.ErrorIs(t, err, handlers.ErrBatctlSnapshotStale)
	assert.Zero(t, n)
	assert.Zero(t, r)
}

// TestBatctlSnapshotter_RefreshStampsEachLinkFetch pins that neighbour and
// originator rows are aged from the completion of their own fetch: neither the
// slow vis and gateway fetches nor the other link fetch inflate their age.
func TestBatctlSnapshotter_RefreshStampsEachLinkFetch(t *testing.T) {
	t0 := time.Unix(1_000_000, 0)

	var offsetNs atomic.Int64

	now := func() time.Time { return t0.Add(time.Duration(offsetNs.Load())) }
	advance := func(d time.Duration) { offsetNs.Add(int64(d)) }

	orig := []batmanadv.Originator{{Best: true, LastSeenMs: 6_000}}
	neigh := batmanadv.Neighbors{{HardIfname: "wlan0", LastSeenMsecs: 8_000}}
	s := linkCountsSnapshotter(orig, &neigh, nil, now)
	s.FetchOriginators = func() ([]batmanadv.Originator, error) {
		advance(6 * time.Second)

		return orig, nil
	}
	s.FetchNeighbors = func() (*batmanadv.Neighbors, error) {
		advance(2 * time.Second)

		return &neigh, nil
	}
	s.FetchGateways = func(string) (*batmanadv.Gateways, error) {
		advance(1 * time.Second)

		return nil, nil
	}
	s.FetchVis = func(context.Context) (*batmanadv.VisDoc, error) {
		advance(3 * time.Second)

		return nil, batmanadv.ErrVisUnavailable
	}
	s.Start(t.Context())

	advance(2 * time.Second)

	n, r, err := s.LinkCounts(10 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "8 s + 2 s since the neighbour fetch is exactly the timeout")
	assert.Equal(t, 1, r, "6 s + 4 s since the originator fetch is exactly the timeout")

	advance(time.Millisecond)

	n, r, err = s.LinkCounts(10 * time.Second)
	require.NoError(t, err)
	assert.Zero(t, n, "1 ms past the timeout is stale")
	assert.Zero(t, r, "1 ms past the timeout is stale")
}

// A slow originator fetch must not make a fresh neighbour look silent: that
// would report a connected node as isolated and refuse its PTT.
func TestBatctlSnapshotter_LinkCountsSlowOriginatorFetchKeepsNeighbourFresh(t *testing.T) {
	t0 := time.Unix(1_000_000, 0)

	var offsetNs atomic.Int64

	now := func() time.Time { return t0.Add(time.Duration(offsetNs.Load())) }

	neigh := batmanadv.Neighbors{{HardIfname: "wlan0", LastSeenMsecs: 5_000}}
	s := linkCountsSnapshotter(nil, &neigh, nil, now)
	s.FetchOriginators = func() ([]batmanadv.Originator, error) {
		offsetNs.Add(int64(6 * time.Second))

		return nil, nil
	}
	s.Start(t.Context())

	n, _, err := s.LinkCounts(10 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

// TestBatctlSnapshotter_LinkCountsOriginatorsErrorCountsNeighbors pins that a
// failed originator fetch does not hide fresh neighbours: reachable is 0, the
// neighbour count stands and the error is not surfaced.
func TestBatctlSnapshotter_LinkCountsOriginatorsErrorCountsNeighbors(t *testing.T) {
	t0 := time.Unix(1_000_000, 0)
	neigh := batmanadv.Neighbors{
		{HardIfname: "wlan0", LastSeenMsecs: 1_000},
		{HardIfname: "wlan0", LastSeenMsecs: 2_000},
	}
	s := linkCountsSnapshotter(nil, &neigh, nil, func() time.Time { return t0 })
	s.FetchOriginators = func() ([]batmanadv.Originator, error) {
		return []batmanadv.Originator{{Best: true, LastSeenMs: 100}}, errors.New("originators failed")
	}
	s.Start(t.Context())

	n, r, err := s.LinkCounts(10 * time.Second)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Zero(t, r)
}

// TestBatctlSnapshotter_LinkCountsClockBehindCache pins that a clock stepping
// back before the cache stamp does not give rows negative age.
func TestBatctlSnapshotter_LinkCountsClockBehindCache(t *testing.T) {
	t0 := time.Unix(1_000_000, 0)

	var offsetNs atomic.Int64

	now := func() time.Time { return t0.Add(time.Duration(offsetNs.Load())) }
	neigh := batmanadv.Neighbors{{HardIfname: "wlan0", LastSeenMsecs: 10_001}}
	s := linkCountsSnapshotter(nil, &neigh, nil, now)
	s.Start(t.Context())

	offsetNs.Store(int64(-5 * time.Second))

	n, _, err := s.LinkCounts(10 * time.Second)
	require.NoError(t, err)
	assert.Zero(t, n, "a negative age must clamp to 0, not make a stale row fresh")
}

func TestBatctlSnapshotter_LinkCountsSurfacesNeighborError(t *testing.T) {
	boom := errors.New("batctl failed")
	s := linkCountsSnapshotter(nil, nil, boom, time.Now)
	s.Start(t.Context())

	n, r, err := s.LinkCounts(10 * time.Second)
	require.ErrorIs(t, err, boom)
	assert.Zero(t, n)
	assert.Zero(t, r)
}

func TestBatctlSnapshotter_LinkCountsNilNeighbors(t *testing.T) {
	s := linkCountsSnapshotter(nil, nil, nil, time.Now)
	s.Start(t.Context())

	n, r, err := s.LinkCounts(10 * time.Second)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Zero(t, r)
}

func TestBatctlSnapshotter_RequestRefreshTriggersRefresh(t *testing.T) {
	calls := make(chan struct{}, 8)
	// NewBatctlSnapshotter creates the refresh channel that the struct
	// literal helper does not.
	c := handlers.NewBatctlSnapshotter(zerolog.Nop(), "bat0", time.Hour)
	c.FetchOriginators = func() ([]batmanadv.Originator, error) { return nil, nil }
	c.FetchNeighbors = func() (*batmanadv.Neighbors, error) {
		calls <- struct{}{}

		return nil, nil
	}
	c.FetchMeshConfig = func(string) (*batmanadv.MeshConfig, error) { return nil, nil }
	c.FetchGateways = func(string) (*batmanadv.Gateways, error) { return nil, nil }
	c.FetchBatHosts = func(string) (*batmanadv.BatHosts, error) { return nil, nil }
	c.FetchVis = nopVisFetch

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	c.Start(ctx)

	select {
	case <-calls:
	case <-time.After(2 * time.Second):
		t.Fatal("initial refresh did not run")
	}

	c.RequestRefresh()

	select {
	case <-calls:
	case <-time.After(2 * time.Second):
		t.Fatal("RequestRefresh did not trigger a refresh")
	}
}

func TestBatctlSnapshotter_RequestRefreshNeverBlocks(t *testing.T) {
	done := make(chan struct{})

	go func() {
		defer close(done)

		c := handlers.NewBatctlSnapshotter(zerolog.Nop(), "bat0", time.Hour)
		for range 100 {
			c.RequestRefresh()
		}

		z := &handlers.BatctlSnapshotter{}
		for range 100 {
			z.RequestRefresh()
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RequestRefresh blocked")
	}
}
