package frontend

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type stubBatteryProvider struct {
	name    string
	reading BatteryReading
	err     error
}

func (s *stubBatteryProvider) Name() string {
	return s.name
}

func (s *stubBatteryProvider) Read(_ context.Context) (BatteryReading, error) {
	if s.err != nil {
		return BatteryReading{}, s.err
	}

	return s.reading, nil
}

func TestVoltageTo3SPercent(t *testing.T) {
	t.Parallel()

	if got := voltageTo3SPercent(9.0); got != 0 {
		t.Fatalf("expected 0%% at 9.0V, got %v", got)
	}

	if got := voltageTo3SPercent(12.6); got != 100 {
		t.Fatalf("expected 100%% at 12.6V, got %v", got)
	}

	mid := voltageTo3SPercent(11.35)
	if mid < 49.9 || mid > 50.1 {
		t.Fatalf("expected ~50%% at 11.35V, got %v", mid)
	}
}

func TestClassifyBatteryState(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		currentMA float64
		voltageV  float64
		want      string
	}{
		{name: "charging", currentMA: 250, voltageV: 11.8, want: "charging"},
		{name: "full", currentMA: 0, voltageV: 12.55, want: "full"},
		{name: "discharging", currentMA: -140, voltageV: 12.1, want: "discharging"},
		{name: "idle", currentMA: -5, voltageV: 11.5, want: "idle"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := classifyBatteryState(tc.currentMA, tc.voltageV); got != tc.want {
				t.Fatalf("classifyBatteryState(%v, %v) = %q, want %q", tc.currentMA, tc.voltageV, got, tc.want)
			}
		})
	}
}

func TestClassifyCCCVPhase(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		currentMA float64
		voltageV  float64
		want      string
	}{
		{name: "cc_bulk", currentMA: 500, voltageV: 11.6, want: "cc"},
		{name: "cv_taper", currentMA: 120, voltageV: 12.55, want: "cv"},
		{name: "full", currentMA: 0, voltageV: 12.55, want: "full"},
		{name: "discharge", currentMA: -140, voltageV: 12.1, want: "discharge"},
		{name: "standby", currentMA: -5, voltageV: 11.5, want: "standby"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := classifyCCCVPhase(tc.currentMA, tc.voltageV); got != tc.want {
				t.Fatalf("classifyCCCVPhase(%v, %v) = %q, want %q", tc.currentMA, tc.voltageV, got, tc.want)
			}
		})
	}
}

func TestBatteryMonitorProviderFallbackAndHandler(t *testing.T) {
	t.Parallel()

	failing := &stubBatteryProvider{name: "i2c", err: errors.New("no i2c bus")}
	working := &stubBatteryProvider{
		name: "smbus",
		reading: BatteryReading{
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

	mon := newBatteryMonitor(failing, working)
	mon.sampleOnce(context.Background())

	srv := &Server{battery: mon}
	req := httptest.NewRequest(http.MethodGet, "/api/system/battery", nil)
	rec := httptest.NewRecorder()
	srv.handleSystemBattery(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", rec.Code)
	}

	var resp batteryResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if !resp.Available || resp.Protocol != "smbus" || resp.Sensor != "BQ40Z50" {
		t.Fatalf("unexpected response: %+v", resp)
	}

	if resp.ChargeProtocol != "CCCV" || resp.CCCVPhase != "discharge" {
		t.Fatalf("unexpected CCCV fields: protocol=%q phase=%q", resp.ChargeProtocol, resp.CCCVPhase)
	}

	if len(resp.History) != 1 {
		t.Fatalf("expected 1 history sample, got %d", len(resp.History))
	}
}
