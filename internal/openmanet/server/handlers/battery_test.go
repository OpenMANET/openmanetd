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
