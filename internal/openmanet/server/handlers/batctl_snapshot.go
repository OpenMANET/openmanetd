package handlers

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	batmanadv "github.com/openmanet/openmanetd/internal/batman-adv"
	"github.com/rs/zerolog"
)

// ErrBatctlSnapshotNotReady is returned by BatctlSnapshotter accessors
// before the first background refresh has completed. Handlers should
// treat it the same as any other upstream failure. In production the
// snapshotter is warmed synchronously in Start, so this error is only
// visible in tests that skip the warm-up step.
var ErrBatctlSnapshotNotReady = errors.New("batctl snapshot not ready")

// ErrBatctlSnapshotStale is returned by LinkCounts when the cache itself is
// older than the requested maxAge, which happens when a batctl exec wedges
// the refresh loop. No row can be fresh then, so the link state is Unknown,
// not isolated: callers must treat it like any other probe error (comms PTT
// fails open on it).
var ErrBatctlSnapshotStale = errors.New("batctl snapshot stale")

// DefaultBatctlSnapshotInterval is the cadence at which the snapshotter
// re-shells out to batctl. 5s matches the existing DeltaTracker default
// and the staleness window called out in the load-reduction plan.
const DefaultBatctlSnapshotInterval = 5 * time.Second

// BatctlSnapshotter owns a single background goroutine that periodically
// refreshes the outputs of `batctl oj` / `nj` / `mj` / `gwj` and the
// `/tmp/bat-hosts` file. Callers read the cached data via accessors
// whose signatures match the override-function fields the existing
// handlers already expose, so wiring the snapshotter in is a drop-in
// replacement for the direct batmanadv function calls.
//
// Every expensive exec is amortized across all concurrent RPC handlers
// — previously each of DashboardService, StatusService, MeshService,
// MeshTopologyService, and WifiConfigService would fork `batctl`
// independently per request.
type BatctlSnapshotter struct { //nolint:govet // fieldalignment: mu must sit directly above the fields it guards (.claude/rules/concurrency.md); the pointer-scan-optimal layout would separate them.
	Log              zerolog.Logger
	FetchOriginators func() ([]batmanadv.Originator, error)
	FetchNeighbors   func() (*batmanadv.Neighbors, error)
	FetchMeshConfig  func(string) (*batmanadv.MeshConfig, error)
	FetchGateways    func(string) (*batmanadv.Gateways, error)
	FetchBatHosts    func(string) (*batmanadv.BatHosts, error)
	FetchVis         func(context.Context) (*batmanadv.VisDoc, error)
	Iface            string
	BatHostsPath     string
	// Now overrides the clock used to stamp the cache and age rows in
	// LinkCounts. Nil means time.Now.
	Now func() time.Time
	// refreshCh carries on-demand refresh requests to loop. Capacity 1:
	// one pending request already covers any number of further ones.
	refreshCh chan struct{}
	Interval  time.Duration
	mu        sync.RWMutex // protects the fields below
	cached    batctlCache
	ready     bool
}

// batctlCache holds the five pieces of state the snapshotter serves.
// Each field is paired with its last error so handlers keep the same
// error semantics they had when calling batmanadv directly.
type batctlCache struct {
	originatorsAt  time.Time
	neighborsAt    time.Time
	originatorsErr error
	neighborsErr   error
	meshConfigErr  error
	gatewaysErr    error
	batHostsErr    error
	visErr         error
	neighbors      *batmanadv.Neighbors
	meshConfig     *batmanadv.MeshConfig
	gateways       *batmanadv.Gateways
	batHosts       *batmanadv.BatHosts
	vis            *batmanadv.VisDoc
	originators    []batmanadv.Originator
}

// NewBatctlSnapshotter constructs a snapshotter for the given batman-adv
// interface. Call Start to warm the cache and spawn the refresh loop.
func NewBatctlSnapshotter(log zerolog.Logger, iface string, interval time.Duration) *BatctlSnapshotter {
	if interval <= 0 {
		interval = DefaultBatctlSnapshotInterval
	}

	return &BatctlSnapshotter{
		Log:          log,
		Interval:     interval,
		Iface:        iface,
		BatHostsPath: batmanadv.BatHostsFilePath,
		refreshCh:    make(chan struct{}, 1),
	}
}

// Start performs one synchronous refresh so the cache is warm by the time
// it returns, then spawns a goroutine that refreshes every Interval until
// ctx is canceled.
func (s *BatctlSnapshotter) Start(ctx context.Context) {
	s.refresh()

	go s.loop(ctx)
}

func (s *BatctlSnapshotter) loop(ctx context.Context) {
	t := time.NewTicker(s.Interval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.refresh()
		case <-s.refreshCh:
			s.refresh()
		}
	}
}

func (s *BatctlSnapshotter) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}

	return time.Now()
}

// RequestRefresh asks the background loop for an immediate refresh. It never
// blocks and is a no-op when a request is already pending or on a zero-value
// snapshotter (nil channel).
func (s *BatctlSnapshotter) RequestRefresh() {
	select {
	case s.refreshCh <- struct{}{}:
	default:
	}
}

// LinkCounts counts fresh batctl neighbour rows and fresh best originators.
// A row is fresh when its last_seen plus the age of the cache itself is at
// most maxAge, so a stalled refresh cannot keep a dead link looking alive.
// The cache is stamped just before the originator and neighbour fetches, so
// its age measures the link data, not the slower vis and gateway fetches.
//
// It never returns 0, 0, nil when it cannot know the answer: it returns
// ErrBatctlSnapshotNotReady before the first refresh, the neighbour fetch
// error when there is one, and ErrBatctlSnapshotStale when the cache itself
// is older than maxAge (a wedged refresh), since no row can be fresh then.
// Callers treat each as Unknown, which never blocks PTT.
func (s *BatctlSnapshotter) LinkCounts(maxAge time.Duration) (neighbors, reachable int, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.ready {
		return 0, 0, ErrBatctlSnapshotNotReady
	}

	if s.cached.neighborsErr != nil {
		return 0, 0, s.cached.neighborsErr
	}

	// A clock that stepped back before a stamp must not make rows look
	// younger than they are.
	now := s.now()

	age := max(now.Sub(s.cached.neighborsAt), 0)
	if age > maxAge {
		return 0, 0, ErrBatctlSnapshotStale
	}

	if s.cached.neighbors != nil {
		for _, n := range *s.cached.neighbors {
			if time.Duration(n.LastSeenMsecs)*time.Millisecond+age <= maxAge {
				neighbors++
			}
		}
	}

	// A failed originator fetch leaves reachable at 0 and keeps the neighbour
	// count: it never turns into an error that would hide live neighbours.
	if s.cached.originatorsErr == nil {
		originatorAge := max(now.Sub(s.cached.originatorsAt), 0)

		for _, o := range s.cached.originators {
			if o.Best && time.Duration(o.LastSeenMs)*time.Millisecond+originatorAge <= maxAge {
				reachable++
			}
		}
	}

	return neighbors, reachable, nil
}

func (s *BatctlSnapshotter) refresh() {
	origFn, neighFn, cfgFn, gwFn, hostsFn, visFn := s.resolveFetchers()

	var next batctlCache

	next.meshConfig, next.meshConfigErr = cfgFn(s.Iface)
	next.gateways, next.gatewaysErr = gwFn(s.Iface)
	next.batHosts, next.batHostsErr = hostsFn(s.hostsPath())

	// vis gets its own context bounded to the sampling interval so a
	// hung exec can never wedge the refresh loop.
	visCtx, cancel := context.WithTimeout(context.Background(), s.Interval)
	next.vis, next.visErr = visFn(visCtx)

	cancel()

	// LinkCounts ages each link table from the completion of its own fetch, so
	// neither the slow fetches above nor a slow originator fetch can make a
	// live neighbour look silent.
	next.originators, next.originatorsErr = origFn()
	next.originatorsAt = s.now()
	next.neighbors, next.neighborsErr = neighFn()
	next.neighborsAt = s.now()

	s.mu.Lock()
	s.cached = next
	s.ready = true
	s.mu.Unlock()
}

func (s *BatctlSnapshotter) hostsPath() string {
	if s.BatHostsPath != "" {
		return s.BatHostsPath
	}

	return batmanadv.BatHostsFilePath
}

func (s *BatctlSnapshotter) resolveFetchers() (
	origFn func() ([]batmanadv.Originator, error),
	neighFn func() (*batmanadv.Neighbors, error),
	cfgFn func(string) (*batmanadv.MeshConfig, error),
	gwFn func(string) (*batmanadv.Gateways, error),
	hostsFn func(string) (*batmanadv.BatHosts, error),
	visFn func(context.Context) (*batmanadv.VisDoc, error),
) {
	origFn = s.FetchOriginators
	if origFn == nil {
		p := &batmanadv.BatctlOriginatorProvider{}
		origFn = p.GetOriginators
	}

	neighFn = s.FetchNeighbors
	if neighFn == nil {
		neighFn = batmanadv.GetMeshNeighbors
	}

	cfgFn = s.FetchMeshConfig
	if cfgFn == nil {
		cfgFn = batmanadv.GetMeshConfig
	}

	gwFn = s.FetchGateways
	if gwFn == nil {
		gwFn = batmanadv.GetMeshGateways
	}

	hostsFn = s.FetchBatHosts
	if hostsFn == nil {
		hostsFn = batmanadv.ParseBatHostsFile
	}

	visFn = s.FetchVis
	if visFn == nil {
		p := batmanadv.BatadvVisProvider{}
		visFn = p.GetMeshVis
	}

	return
}

// ---------------------------------------------------------------------------
// Accessors.
//
// Signatures match the override-function fields the existing handlers
// already expose (plus batmanadv.OriginatorProvider and the DeltaTracker
// GatewayProvider interface). The iface / path arguments on per-iface
// getters are accepted for signature compatibility but ignored — the
// snapshotter is configured with a single interface at construction.
// ---------------------------------------------------------------------------

// GetOriginators implements batmanadv.OriginatorProvider.
func (s *BatctlSnapshotter) GetOriginators() ([]batmanadv.Originator, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.ready {
		return nil, ErrBatctlSnapshotNotReady
	}

	return s.cached.originators, s.cached.originatorsErr
}

// GetMeshNeighbors returns the cached neighbor list.
func (s *BatctlSnapshotter) GetMeshNeighbors() (*batmanadv.Neighbors, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.ready {
		return nil, ErrBatctlSnapshotNotReady
	}

	return s.cached.neighbors, s.cached.neighborsErr
}

// GetMeshConfig returns the cached mesh config. The iface argument is
// ignored; the snapshotter is wired with a single interface at
// construction time.
func (s *BatctlSnapshotter) GetMeshConfig(_ string) (*batmanadv.MeshConfig, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.ready {
		return nil, ErrBatctlSnapshotNotReady
	}

	return s.cached.meshConfig, s.cached.meshConfigErr
}

// GetMeshGateways returns the cached gateway list. The iface argument is
// ignored.
func (s *BatctlSnapshotter) GetMeshGateways(_ string) (*batmanadv.Gateways, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.ready {
		return nil, ErrBatctlSnapshotNotReady
	}

	return s.cached.gateways, s.cached.gatewaysErr
}

// ParseBatHosts returns the cached /tmp/bat-hosts parse result. The path
// argument is ignored; the snapshotter is wired with a fixed path at
// construction time.
func (s *BatctlSnapshotter) ParseBatHosts(_ string) (*batmanadv.BatHosts, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.ready {
		return nil, ErrBatctlSnapshotNotReady
	}

	return s.cached.batHosts, s.cached.batHostsErr
}

// GetMeshVis implements batmanadv.VisProvider using the cached vis doc.
// The ctx argument is accepted for interface compatibility; the actual
// exec ran at refresh time with its own bounded context.
func (s *BatctlSnapshotter) GetMeshVis(_ context.Context) (*batmanadv.VisDoc, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if !s.ready {
		return nil, ErrBatctlSnapshotNotReady
	}

	return s.cached.vis, s.cached.visErr
}

// ListGateways implements the DeltaTracker GatewayProvider interface
// using the cached gateway list. Returns an empty map (and nil error)
// when no gateways are present, matching BatctlGatewayProvider.
func (s *BatctlSnapshotter) ListGateways() (map[string]struct{}, error) {
	gws, err := s.GetMeshGateways("")
	if err != nil {
		return nil, err
	}

	if gws == nil {
		return map[string]struct{}{}, nil
	}

	out := make(map[string]struct{}, len(*gws))
	for _, g := range *gws {
		out[strings.ToLower(g.OrigAddress)] = struct{}{}
	}

	return out, nil
}
