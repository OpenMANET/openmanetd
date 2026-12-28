package handlers_test

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/godbus/dbus/v5"
	"github.com/openmanet/openmanetd/internal/bluetooth"

	"github.com/digineo/go-uci/v2"
	"net"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/mdlayher/wifi"
	"github.com/openmanet/openmanetd/internal/blos"
	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/comms/control/alsa"
	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
	"github.com/openmanet/openmanetd/internal/database/models"
	"github.com/openmanet/openmanetd/internal/gpsd"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
)

// ── fakeBLOSManager ────────────────────────────────────────────────────────────

// fakeBLOSManager implements blos.BLOSLifecycle for handler tests.
type fakeBLOSManager struct {
	mu                      sync.Mutex
	running                 bool
	enableErr               error
	enableCalls             int
	configureAndEnableErr   error
	configureAndEnableCalls int
	disableCalls            int
	statusCalls             int

	status         *ipnstate.Status
	prefs          *ipn.Prefs
	prefsErr       error
	connectedSince time.Time
	rxBps          float64
	txBps          float64
	rxTotal        uint64
	txTotal        uint64
	listeners      map[uint64]func(blos.Event)
	nextListenerID uint64
	droppedCount   uint64
}

func (f *fakeBLOSManager) ConfigureAndEnable(_ context.Context, _ string, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.configureAndEnableCalls++

	if f.configureAndEnableErr != nil {
		return f.configureAndEnableErr
	}

	f.running = true

	return nil
}

func (f *fakeBLOSManager) Enable(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.enableCalls++

	if f.enableErr != nil {
		return f.enableErr
	}

	f.running = true

	return nil
}

func (f *fakeBLOSManager) Disable() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.disableCalls++
	f.running = false
}

func (f *fakeBLOSManager) IsRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.running
}

func (f *fakeBLOSManager) getConfigureAndEnableCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.configureAndEnableCalls
}

func (f *fakeBLOSManager) getEnableCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.enableCalls
}

func (f *fakeBLOSManager) getDisableCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.disableCalls
}

func (f *fakeBLOSManager) Status() *ipnstate.Status {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.statusCalls++

	return f.status
}

func (f *fakeBLOSManager) getStatusCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.statusCalls
}

func (f *fakeBLOSManager) Prefs(_ context.Context) (*ipn.Prefs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.prefsErr != nil {
		return nil, f.prefsErr
	}

	return f.prefs, nil
}

func (f *fakeBLOSManager) RateWindow(_ time.Duration) (float64, float64, uint64, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.rxBps, f.txBps, f.rxTotal, f.txTotal
}

func (f *fakeBLOSManager) ConnectedSince() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.connectedSince
}

func (f *fakeBLOSManager) AddEventListener(fn func(blos.Event)) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.listeners == nil {
		f.listeners = make(map[uint64]func(blos.Event))
	}

	f.nextListenerID++
	id := f.nextListenerID
	f.listeners[id] = fn

	return id
}

func (f *fakeBLOSManager) RemoveEventListener(id uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()

	delete(f.listeners, id)
}

func (f *fakeBLOSManager) NoteEventDropped() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.droppedCount++
}

func (f *fakeBLOSManager) EventsDropped() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.droppedCount
}

// ── fakeCommsManager ───────────────────────────────────────────────────────────

// fakeCommsManager implements comms.CommsLifecycle for handler tests.
type fakeCommsManager struct {
	mu           sync.Mutex
	running      bool
	enableErr    error
	onDisable    func() // runs once, during the next Disable
	enableCalls  int
	disableCalls int
}

func (f *fakeCommsManager) Enable() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.enableCalls++

	if f.enableErr != nil {
		return f.enableErr
	}

	f.running = true

	return nil
}

func (f *fakeCommsManager) Disable() {
	if stop := f.takeOnDisable(); stop != nil {
		stop()
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.disableCalls++
	f.running = false
}

func (f *fakeCommsManager) takeOnDisable() func() {
	f.mu.Lock()
	defer f.mu.Unlock()

	stop := f.onDisable
	f.onDisable = nil

	return stop
}

func (f *fakeCommsManager) IsRunning() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.running
}

func (f *fakeCommsManager) State() comms.State { return comms.StateOff }

func (f *fakeCommsManager) getEnableCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.enableCalls
}

func (f *fakeCommsManager) getDisableCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.disableCalls
}

// ── fakeWireless ────────────────────────────────────────────────────────────

// fakeWireless implements mgmt.WirelessProvider for use in tests.
type fakeWireless struct {
	interfaces    []*wifi.Interface
	interfacesErr error

	meshInterfaces    []*wifi.Interface
	meshInterfacesErr error

	stationInfo        []*wifi.StationInfo
	stationInfoByIface map[string][]*wifi.StationInfo // per-interface station info
	stationInfoErr     error
}

func (f *fakeWireless) Interfaces() ([]*wifi.Interface, error) {
	return f.interfaces, f.interfacesErr
}

func (f *fakeWireless) GetMeshInterfaces() ([]*wifi.Interface, error) {
	return f.meshInterfaces, f.meshInterfacesErr
}

func (f *fakeWireless) StationInfo(iface *wifi.Interface) ([]*wifi.StationInfo, error) {
	if f.stationInfoByIface != nil {
		if stations, ok := f.stationInfoByIface[iface.Name]; ok {
			return stations, f.stationInfoErr
		}
	}

	return f.stationInfo, f.stationInfoErr
}

// ── helper constructors ──────────────────────────────────────────────────────

// makeInterface creates a wifi.Interface with fields useful in tests.
func makeInterface(name string, ifType wifi.InterfaceType) *wifi.Interface {
	mac, _ := net.ParseMAC("aa:bb:cc:dd:ee:ff")

	return &wifi.Interface{
		Index:        1,
		Name:         name,
		HardwareAddr: mac,
		PHY:          0,
		Device:       1,
		Type:         ifType,
		Frequency:    2412,
		ChannelWidth: 20,
	}
}

// makeStation creates a wifi.StationInfo for use in tests.
func makeStation(macStr string, signal int) *wifi.StationInfo {
	mac, _ := net.ParseMAC(macStr)

	return &wifi.StationInfo{
		HardwareAddr:    mac,
		Signal:          signal,
		SignalAverage:   signal,
		TransmitBitrate: 54000,
	}
}

// makeStationWithRate creates a wifi.StationInfo carrying nl80211 rate
// attributes for both directions.
func makeStationWithRate(macStr string, signal int, tx, rx wifi.RateInfo) *wifi.StationInfo {
	st := makeStation(macStr, signal)
	st.TransmitRateInfo = tx
	st.ReceiveRateInfo = rx
	st.TransmitBitrate = tx.Bitrate
	st.ReceiveBitrate = rx.Bitrate

	return st
}

// ── fakeGNSSProvider ────────────────────────────────────────────────────────

type fakeGNSSProvider struct {
	mu              sync.Mutex
	position        gpsd.PositionReport
	satelliteReport gpsd.SatelliteReport
}

func (f *fakeGNSSProvider) GetPosition() gpsd.PositionReport {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.position
}

func (f *fakeGNSSProvider) GetSatelliteReport() gpsd.SatelliteReport {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.satelliteReport
}

// ── fakeAudioMixer ────────────────────────────────────────────────────────

// fakeAudioMixer is a hand-written fake for handlers.AudioMixer.
type fakeAudioMixer struct {
	mu         sync.Mutex
	state      alsa.State
	stateErr   error
	applyErr   error
	applyCalls []alsa.Update
}

func (f *fakeAudioMixer) State(_ context.Context) (alsa.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.stateErr != nil {
		return alsa.State{}, f.stateErr
	}

	return f.state, nil
}

func (f *fakeAudioMixer) Apply(_ context.Context, u alsa.Update) (alsa.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.applyCalls = append(f.applyCalls, u)

	if f.applyErr != nil {
		return alsa.State{}, f.applyErr
	}

	return f.state, nil
}

func (f *fakeAudioMixer) getApplyCalls() []alsa.Update {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]alsa.Update, len(f.applyCalls))
	copy(out, f.applyCalls)

	return out
}

// ── fakeLinkProbe ─────────────────────────────────────────────────────────

// fakeLinkProbe drives a linkwatch.Watcher in handler tests: probe reports a
// settable neighbour count and now is a settable clock for Deps.Now.
type fakeLinkProbe struct {
	mu        sync.Mutex // protects the fields below
	t         time.Time
	neighbors int
}

func newFakeLinkProbe() *fakeLinkProbe {
	return &fakeLinkProbe{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (f *fakeLinkProbe) probe(time.Duration) (linkwatch.Counts, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return linkwatch.Counts{Neighbors: f.neighbors, Reachable: f.neighbors}, nil
}

func (f *fakeLinkProbe) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.t
}

func (f *fakeLinkProbe) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.t = f.t.Add(d)
}

func (f *fakeLinkProbe) setNeighbors(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.neighbors = n
}

// ── in-memory SQLite DB helper ───────────────────────────────────────────────

const schemaSQL = `
CREATE TABLE IF NOT EXISTS mesh_nodes (
  mac_addr       text PRIMARY KEY NOT NULL,
  hostname       text NOT NULL,
  ip_addr        text NOT NULL,
  latitude       real,
  longitude      real,
  altitude       real,
  uci_dhcp_start integer,
  uci_dhcp_limit integer,
  created_at     timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP,
  updated_at     timestamp NOT NULL DEFAULT CURRENT_TIMESTAMP
);`

// newTestDB opens an in-memory SQLite database, applies the schema, and returns
// a *models.Queries ready for use. The database is closed when the test ends.
func newTestDB(t *testing.T) *models.Queries {
	t.Helper()

	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open in-memory sqlite: %v", err)
	}

	t.Cleanup(func() { db.Close() })

	if _, err = db.Exec(schemaSQL); err != nil {
		t.Fatalf("apply schema: %v", err)
	}

	return models.New(db)
}

// diskWirelessReader mirrors the production reader's cache refresh on a real
// temporary UCI tree, allowing RPC tests to exercise whole-file persistence.
type diskWirelessReader struct{ uci.Tree }

func (r *diskWirelessReader) ReloadConfig() error {
	r.Revert("mesh11sd")

	if err := r.LoadConfig("wireless", true); err != nil {
		return fmt.Errorf("reload wireless fixture: %w", err)
	}

	r.Revert("network")

	return nil
}

type fakeBluetoothManager struct {
	mu     sync.Mutex
	status bluetooth.Status
	calls  []string
	err    error
}

func (f *fakeBluetoothManager) recordBluetooth(action string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, action)

	return f.err
}
func (f *fakeBluetoothManager) Status(context.Context) (bluetooth.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.status, f.err
}
func (f *fakeBluetoothManager) Begin(_ context.Context, path dbus.ObjectPath) error {
	return f.recordBluetooth("begin:" + string(path))
}
func (f *fakeBluetoothManager) Discover(_ context.Context, d time.Duration) error {
	return f.recordBluetooth("discover:" + d.String())
}
func (f *fakeBluetoothManager) Connect(_ context.Context, path dbus.ObjectPath) error {
	return f.recordBluetooth("connect:" + string(path))
}
func (f *fakeBluetoothManager) Activate(context.Context) error { return f.recordBluetooth("activate") }
func (f *fakeBluetoothManager) Disconnect(context.Context) error {
	return f.recordBluetooth("disconnect")
}
func (f *fakeBluetoothManager) Off(context.Context) error      { return f.recordBluetooth("off") }
func (f *fakeBluetoothManager) Forget(context.Context) error   { return f.recordBluetooth("forget") }
func (f *fakeBluetoothManager) TestTone(context.Context) error { return f.recordBluetooth("tone") }
func (f *fakeBluetoothManager) SetAutoEnable(_ context.Context, enabled bool) error {
	return f.recordBluetooth(fmt.Sprintf("auto:%t", enabled))
}
func (f *fakeBluetoothManager) BluetoothCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([]string(nil), f.calls...)
}
