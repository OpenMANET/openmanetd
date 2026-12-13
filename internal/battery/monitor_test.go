package battery

import (
	"context"
	"errors"
	"testing"
)

type stubProvider struct {
	name    string
	reading Reading
	err     error
}

func (s *stubProvider) Name() string {
	return s.name
}

func (s *stubProvider) Read(_ context.Context) (Reading, error) {
	if s.err != nil {
		return Reading{}, s.err
	}

	return s.reading, nil
}

func TestVoltageTo3SPercent(t *testing.T) {
	t.Parallel()

	if got := VoltageTo3SPercent(9.0); got != 0 {
		t.Fatalf("expected 0%% at 9.0V, got %v", got)
	}

	if got := VoltageTo3SPercent(12.6); got != 100 {
		t.Fatalf("expected 100%% at 12.6V, got %v", got)
	}

	mid := VoltageTo3SPercent(11.35)
	if mid < 49.9 || mid > 50.1 {
		t.Fatalf("expected ~50%% at 11.35V, got %v", mid)
	}
}

func TestClassifyStateAndCCCVPhase(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		currentMA float64
		voltageV  float64
		wantState string
		wantPhase string
	}{
		{name: "cc_bulk", currentMA: 500, voltageV: 11.6, wantState: "charging", wantPhase: "cc"},
		{name: "cv_taper", currentMA: 120, voltageV: 12.55, wantState: "charging", wantPhase: "cv"},
		{name: "full", currentMA: 0, voltageV: 12.55, wantState: "full", wantPhase: "full"},
		{name: "discharge", currentMA: -140, voltageV: 12.1, wantState: "discharging", wantPhase: "discharge"},
		{name: "standby", currentMA: -5, voltageV: 11.5, wantState: "idle", wantPhase: "standby"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := ClassifyState(tc.currentMA, tc.voltageV); got != tc.wantState {
				t.Fatalf("ClassifyState = %q, want %q", got, tc.wantState)
			}

			if got := ClassifyCCCVPhase(tc.currentMA, tc.voltageV); got != tc.wantPhase {
				t.Fatalf("ClassifyCCCVPhase = %q, want %q", got, tc.wantPhase)
			}
		})
	}
}

func TestMonitorProviderFallback(t *testing.T) {
	t.Parallel()

	failing := &stubProvider{name: "i2c", err: errors.New("no i2c bus")}
	working := &stubProvider{
		name: "smbus",
		reading: Reading{
			Protocol:   "smbus",
			Source:     "/dev/i2c-1",
			Address:    "0x0b",
			Sensor:     "BQ40Z50",
			VoltageV:   12.3,
			ShuntMV:    -1.2,
			CurrentMA:  -120,
			PowerW:     -1.476,
			Percentage: 91.2,
			State:      "discharging",
		},
	}

	mon := NewMonitor(failing, working)
	mon.SampleOnce(context.Background())

	snap := mon.Snapshot()
	if !snap.Available || snap.Protocol != "smbus" || snap.Sensor != "BQ40Z50" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	if snap.ChargeProtocol != "CCCV" || snap.CCCVPhase != "discharge" {
		t.Fatalf("unexpected CCCV fields: protocol=%q phase=%q", snap.ChargeProtocol, snap.CCCVPhase)
	}

	if len(snap.History) != 1 {
		t.Fatalf("expected 1 history sample, got %d", len(snap.History))
	}
}

func TestMonitorAllFailAndHistoryRingBuffer(t *testing.T) {
	t.Parallel()

	// Default constructor uses INA219 provider
	def := NewMonitor()
	if len(def.providers) != 1 || def.providers[0].Name() != "i2c" {
		t.Fatalf("expected default i2c provider, got %+v", def.providers)
	}

	// All providers failing sets available=false and lastErr
	failing := &stubProvider{name: "i2c", err: errors.New("bus down")}
	monFail := NewMonitor(failing)
	monFail.SampleOnce(context.Background())

	snapFail := monFail.Snapshot()
	if snapFail.Available || snapFail.Error != "bus down" {
		t.Fatalf("expected unavailable with 'bus down', got %+v", snapFail)
	}

	// Ring buffer caps at historyCap (900)
	okProv := &stubProvider{
		name: "i2c",
		reading: Reading{
			Protocol:   "i2c",
			Source:     "/dev/i2c-1",
			Address:    "0x41",
			Sensor:     "INA219",
			VoltageV:   12.0,
			CurrentMA:  -100,
			PowerW:     -1.2,
			Percentage: 82.0,
			State:      "discharging",
		},
	}

	mon := NewMonitor(okProv)
	for range historyCap + 10 {
		mon.SampleOnce(context.Background())
	}

	snap := mon.Snapshot()
	if len(snap.History) != historyCap {
		t.Fatalf("expected history capped at %d, got %d", historyCap, len(snap.History))
	}

	// Start and cancel context cleanly
	ctx, cancel := context.WithCancel(context.Background())
	monStart := NewMonitor(okProv)
	monStart.Start(ctx)
	cancel()

	if !monStart.Snapshot().Available {
		t.Fatal("expected Start to take initial sample")
	}
}
