package handlers

import (
	"context"
	"testing"
	"time"

	batteryv1 "github.com/openmanet/openmanetd/internal/api/openmanet/battery/v1"
	"github.com/openmanet/openmanetd/internal/battery"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/types/known/emptypb"
)

type stubBatterySnapshotter struct {
	snap battery.Snapshot
}

func (s *stubBatterySnapshotter) Snapshot() battery.Snapshot {
	return s.snap
}

func TestBatteryService_GetBatteryStatus(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	svc := &BatteryService{
		Log: zerolog.Nop(),
		Battery: &stubBatterySnapshotter{
			snap: battery.Snapshot{
				Available:      true,
				Protocol:       "i2c",
				ChargeProtocol: "CCCV",
				CCCVPhase:      "cv",
				Bus:            "/dev/i2c-1",
				Address:        "0x41",
				Sensor:         "INA219",
				VoltageV:       12.52,
				ShuntMV:        1.8,
				CurrentMA:      180,
				PowerW:         2.25,
				Percentage:     97.8,
				State:          "charging",
				History: []battery.Sample{
					{
						Timestamp:  now,
						VoltageV:   12.52,
						ShuntMV:    1.8,
						CurrentMA:  180,
						PowerW:     2.25,
						Percentage: 97.8,
					},
				},
			},
		},
	}

	resp, err := svc.GetBatteryStatus(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("GetBatteryStatus error: %v", err)
	}

	if !resp.GetAvailable() || resp.GetProtocol() != "i2c" || resp.GetChargeProtocol() != "CCCV" {
		t.Fatalf("unexpected response metadata: %+v", resp)
	}

	if resp.GetState() != batteryv1.BatteryState_BATTERY_STATE_CHARGING {
		t.Fatalf("expected CHARGING state, got %v", resp.GetState())
	}

	if resp.GetCccvPhase() != batteryv1.CCCVPhase_CCCV_PHASE_CV {
		t.Fatalf("expected CV phase, got %v", resp.GetCccvPhase())
	}

	if len(resp.GetHistory()) != 1 {
		t.Fatalf("expected 1 history entry, got %d", len(resp.GetHistory()))
	}
}

func TestBatteryService_NilAndEnumMappings(t *testing.T) {
	t.Parallel()

	// Nil BatterySnapshotter returns available=false gracefully
	nilSvc := &BatteryService{Log: zerolog.Nop()}
	nilResp, err := nilSvc.GetBatteryStatus(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatalf("unexpected error with nil Battery: %v", err)
	}

	if nilResp.GetAvailable() || nilResp.GetError() == "" {
		t.Fatalf("expected unavailable response for nil Battery, got %+v", nilResp)
	}

	// State and CCCV phase enum mappings
	stateCases := []struct {
		in   string
		want batteryv1.BatteryState
	}{
		{"charging", batteryv1.BatteryState_BATTERY_STATE_CHARGING},
		{"discharging", batteryv1.BatteryState_BATTERY_STATE_DISCHARGING},
		{"full", batteryv1.BatteryState_BATTERY_STATE_FULL},
		{"idle", batteryv1.BatteryState_BATTERY_STATE_IDLE},
		{"unknown", batteryv1.BatteryState_BATTERY_STATE_UNSPECIFIED},
	}
	for _, tc := range stateCases {
		if got := mapBatteryStateToProto(tc.in); got != tc.want {
			t.Fatalf("mapBatteryStateToProto(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	phaseCases := []struct {
		in   string
		want batteryv1.CCCVPhase
	}{
		{"cc", batteryv1.CCCVPhase_CCCV_PHASE_CC},
		{"cv", batteryv1.CCCVPhase_CCCV_PHASE_CV},
		{"full", batteryv1.CCCVPhase_CCCV_PHASE_FULL},
		{"discharge", batteryv1.CCCVPhase_CCCV_PHASE_DISCHARGE},
		{"standby", batteryv1.CCCVPhase_CCCV_PHASE_STANDBY},
		{"unknown", batteryv1.CCCVPhase_CCCV_PHASE_UNSPECIFIED},
	}
	for _, tc := range phaseCases {
		if got := mapCCCVPhaseToProto(tc.in); got != tc.want {
			t.Fatalf("mapCCCVPhaseToProto(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
