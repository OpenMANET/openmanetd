package frontend

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

const (
	batteryHistoryCap    = 900 // 30 minutes at 2s intervals
	batterySamplePeriod  = 2 * time.Second
	batteryMinVoltage3S  = 9.60
	batteryMaxVoltage3S  = 12.60
	batteryFullThreshold = 12.45
	batteryChargeMA      = 30.0
	batteryDischargeMA   = -30.0
)

// BatteryReading represents a single instantaneous measurement from a battery
// telemetry provider (I2C, SMBus, sysfs, HID, UART, etc.).
type BatteryReading struct {
	Protocol       string
	ChargeProtocol string
	CCCVPhase      string
	Source         string
	Address        string
	Sensor         string
	VoltageV       float64
	ShuntMV        float64
	CurrentMA      float64
	PowerW         float64
	Percentage     float64
	State          string
}

// BatteryProvider reads instantaneous battery telemetry from a hardware or OS
// backend. Future battery protocols (SMBus, /sys/class/power_supply, USB HID,
// UART BMS) implement this interface and are registered with newBatteryMonitor.
type BatteryProvider interface {
	Name() string
	Read(ctx context.Context) (BatteryReading, error)
}

type batterySample struct {
	TimestampMs int64   `json:"ts_ms"`
	VoltageV    float64 `json:"voltage_v"`
	ShuntMV     float64 `json:"shunt_mv"`
	CurrentMA   float64 `json:"current_ma"`
	PowerW      float64 `json:"power_w"`
	Percentage  float64 `json:"percentage"`
}

type batteryResponse struct {
	Available      bool            `json:"available"`
	Protocol       string          `json:"protocol"`
	ChargeProtocol string          `json:"charge_protocol"`
	CCCVPhase      string          `json:"cccv_phase"`
	Bus            string          `json:"bus"`
	Address        string          `json:"address"`
	Sensor         string          `json:"sensor"`
	VoltageV       float64         `json:"voltage_v"`
	ShuntMV        float64         `json:"shunt_mv"`
	CurrentMA      float64         `json:"current_ma"`
	PowerW         float64         `json:"power_w"`
	Percentage     float64         `json:"percentage"`
	State          string          `json:"state"`
	History        []batterySample `json:"history"`
	Error          string          `json:"error,omitempty"`
}

type batteryMonitor struct {
	providers      []BatteryProvider
	mu             sync.RWMutex
	available      bool
	lastErr        string
	protocol       string
	chargeProtocol string
	cccvPhase      string
	bus            string
	address        string
	sensor         string
	latest         batterySample
	state          string
	history        []batterySample
}

func newBatteryMonitor(providers ...BatteryProvider) *batteryMonitor {
	if len(providers) == 0 {
		providers = []BatteryProvider{newINA219I2CProvider()}
	}

	return &batteryMonitor{
		providers: providers,
		history:   make([]batterySample, 0, batteryHistoryCap),
	}
}

func (m *batteryMonitor) Start(ctx context.Context) {
	m.sampleOnce(ctx)

	go func() {
		ticker := time.NewTicker(batterySamplePeriod)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.sampleOnce(ctx)
			}
		}
	}()
}

func (m *batteryMonitor) sampleOnce(ctx context.Context) {
	var (
		reading BatteryReading
		lastErr error
		found   bool
	)

	for _, p := range m.providers {
		r, err := p.Read(ctx)
		if err == nil {
			reading = r
			found = true

			break
		}

		lastErr = err
	}

	nowMs := time.Now().UnixMilli()

	m.mu.Lock()
	defer m.mu.Unlock()

	if !found {
		m.available = false
		if lastErr != nil {
			m.lastErr = lastErr.Error()
		} else {
			m.lastErr = "no battery telemetry providers configured"
		}

		return
	}

	sample := batterySample{
		TimestampMs: nowMs,
		VoltageV:    reading.VoltageV,
		ShuntMV:     reading.ShuntMV,
		CurrentMA:   reading.CurrentMA,
		PowerW:      reading.PowerW,
		Percentage:  reading.Percentage,
	}

	m.available = true
	m.lastErr = ""
	m.protocol = reading.Protocol
	m.chargeProtocol = reading.ChargeProtocol
	if m.chargeProtocol == "" {
		m.chargeProtocol = "CCCV"
	}
	m.cccvPhase = reading.CCCVPhase
	if m.cccvPhase == "" {
		m.cccvPhase = classifyCCCVPhase(reading.CurrentMA, reading.VoltageV)
	}
	m.bus = reading.Source
	m.address = reading.Address
	m.sensor = reading.Sensor
	m.latest = sample
	m.state = reading.State

	if len(m.history) >= batteryHistoryCap {
		copy(m.history, m.history[1:])
		m.history[len(m.history)-1] = sample
	} else {
		m.history = append(m.history, sample)
	}
}

func (m *batteryMonitor) snapshot() batteryResponse {
	m.mu.RLock()
	defer m.mu.RUnlock()

	histCopy := make([]batterySample, len(m.history))
	copy(histCopy, m.history)

	return batteryResponse{
		Available:      m.available,
		Protocol:       m.protocol,
		ChargeProtocol: m.chargeProtocol,
		CCCVPhase:      m.cccvPhase,
		Bus:            m.bus,
		Address:        m.address,
		Sensor:         m.sensor,
		VoltageV:       m.latest.VoltageV,
		ShuntMV:        m.latest.ShuntMV,
		CurrentMA:      m.latest.CurrentMA,
		PowerW:         m.latest.PowerW,
		Percentage:     m.latest.Percentage,
		State:          m.state,
		History:        histCopy,
		Error:          m.lastErr,
	}
}

func classifyBatteryState(currentMA, voltageV float64) string {
	if currentMA > batteryChargeMA {
		return "charging"
	}

	if currentMA >= batteryDischargeMA && voltageV >= batteryFullThreshold {
		return "full"
	}

	if currentMA < batteryDischargeMA {
		return "discharging"
	}

	return "idle"
}

// classifyCCCVPhase returns the Li-ion CC/CV (Constant Current / Constant Voltage)
// phase from instantaneous pack current and voltage.
func classifyCCCVPhase(currentMA, voltageV float64) string {
	if currentMA > batteryChargeMA {
		if voltageV >= batteryFullThreshold {
			return "cv"
		}

		return "cc"
	}

	if currentMA >= batteryDischargeMA && voltageV >= batteryFullThreshold {
		return "full"
	}

	if currentMA < batteryDischargeMA {
		return "discharge"
	}

	return "standby"
}

// voltageTo3SPercent maps 3S Li-ion pack voltage (9.6V - 12.6V) to 0-100%.
func voltageTo3SPercent(v float64) float64 {
	type pt struct{ v, p float64 }

	curve := []pt{
		{batteryMinVoltage3S, 0},
		{10.20, 5},
		{10.65, 12},
		{10.95, 22},
		{11.15, 35},
		{11.35, 50},
		{11.60, 65},
		{11.90, 78},
		{12.20, 88},
		{batteryFullThreshold, 96},
		{batteryMaxVoltage3S, 100},
	}

	if v <= curve[0].v {
		return 0
	}

	if v >= curve[len(curve)-1].v {
		return 100
	}

	for i := 1; i < len(curve); i++ {
		if v <= curve[i].v {
			t := (v - curve[i-1].v) / (curve[i].v - curve[i-1].v)

			return curve[i-1].p + t*(curve[i].p-curve[i-1].p)
		}
	}

	return 100
}

func (s *Server) handleSystemBattery(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)

		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(s.battery.snapshot())
}
