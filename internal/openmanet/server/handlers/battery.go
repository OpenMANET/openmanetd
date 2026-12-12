package handlers

import (
	"context"

	batteryv1 "github.com/openmanet/openmanetd/internal/api/openmanet/battery/v1"
	"github.com/openmanet/openmanetd/internal/battery"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// BatterySnapshotter provides thread-safe battery telemetry snapshots.
type BatterySnapshotter interface {
	Snapshot() battery.Snapshot
}

// BatteryService implements the ConnectRPC BatteryService handler.
type BatteryService struct {
	Log     zerolog.Logger
	Battery BatterySnapshotter
}

// GetBatteryStatus returns the current battery telemetry snapshot and rolling history.
func (s *BatteryService) GetBatteryStatus(_ context.Context, _ *emptypb.Empty) (*batteryv1.GetBatteryStatusResponse, error) {
	if s.Battery == nil {
		return &batteryv1.GetBatteryStatusResponse{
			Available: false,
			Error:     "battery monitor not initialized",
		}, nil
	}

	snap := s.Battery.Snapshot()

	history := make([]*batteryv1.BatterySample, 0, len(snap.History))
	for _, h := range snap.History {
		history = append(history, &batteryv1.BatterySample{
			Timestamp:  timestamppb.New(h.Timestamp),
			VoltageV:   h.VoltageV,
			ShuntMv:    h.ShuntMV,
			CurrentMa:  h.CurrentMA,
			PowerW:     h.PowerW,
			Percentage: h.Percentage,
		})
	}

	return &batteryv1.GetBatteryStatusResponse{
		Available:      snap.Available,
		Protocol:       snap.Protocol,
		ChargeProtocol: snap.ChargeProtocol,
		CccvPhase:      mapCCCVPhaseToProto(snap.CCCVPhase),
		Bus:            snap.Bus,
		Address:        snap.Address,
		Sensor:         snap.Sensor,
		VoltageV:       snap.VoltageV,
		ShuntMv:        snap.ShuntMV,
		CurrentMa:      snap.CurrentMA,
		PowerW:         snap.PowerW,
		Percentage:     snap.Percentage,
		State:          mapBatteryStateToProto(snap.State),
		History:        history,
		Error:          snap.Error,
	}, nil
}

func mapBatteryStateToProto(state string) batteryv1.BatteryState {
	switch state {
	case "charging":
		return batteryv1.BatteryState_BATTERY_STATE_CHARGING
	case "discharging":
		return batteryv1.BatteryState_BATTERY_STATE_DISCHARGING
	case "full":
		return batteryv1.BatteryState_BATTERY_STATE_FULL
	case "idle":
		return batteryv1.BatteryState_BATTERY_STATE_IDLE
	default:
		return batteryv1.BatteryState_BATTERY_STATE_UNSPECIFIED
	}
}

func mapCCCVPhaseToProto(phase string) batteryv1.CCCVPhase {
	switch phase {
	case "cc":
		return batteryv1.CCCVPhase_CCCV_PHASE_CC
	case "cv":
		return batteryv1.CCCVPhase_CCCV_PHASE_CV
	case "full":
		return batteryv1.CCCVPhase_CCCV_PHASE_FULL
	case "discharge":
		return batteryv1.CCCVPhase_CCCV_PHASE_DISCHARGE
	case "standby":
		return batteryv1.CCCVPhase_CCCV_PHASE_STANDBY
	default:
		return batteryv1.CCCVPhase_CCCV_PHASE_UNSPECIFIED
	}
}
