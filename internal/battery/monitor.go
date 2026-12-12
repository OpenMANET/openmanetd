package battery

import (
	"context"
	"sync"
	"time"
)

const (
	historyCap    = 900 // 30 minutes at 2s intervals
	samplePeriod  = 2 * time.Second
	minVoltage3S  = 9.60
	maxVoltage3S  = 12.60
	fullThreshold = 12.45
	chargeMA      = 30.0
	dischargeMA   = -30.0
)

// Reading represents a single instantaneous measurement from a battery
// telemetry provider (I2C, SMBus, sysfs, HID, UART, etc.).
type Reading struct {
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

// Provider reads instantaneous battery telemetry from a hardware or OS backend.
type Provider interface {
	Name() string
	Read(ctx context.Context) (Reading, error)
}

// Sample is a time-stamped telemetry entry stored in the rolling history buffer.
type Sample struct {
	Timestamp  time.Time
	VoltageV   float64
	ShuntMV    float64
	CurrentMA  float64
	PowerW     float64
	Percentage float64
}

// Snapshot is an immutable point-in-time view of battery telemetry and history.
type Snapshot struct {
	Available      bool
	Protocol       string
	ChargeProtocol string
	CCCVPhase      string
	Bus            string
	Address        string
	Sensor         string
	VoltageV       float64
	ShuntMV        float64
	CurrentMA      float64
	PowerW         float64
	Percentage     float64
	State          string
	History        []Sample
	Error          string
}

// Monitor periodically samples registered battery providers and retains history.
type Monitor struct {
	providers      []Provider
	mu             sync.RWMutex
	available      bool
	lastErr        string
	protocol       string
	chargeProtocol string
	cccvPhase      string
	bus            string
	address        string
	sensor         string
	latest         Sample
	state          string
	history        []Sample
}

// NewMonitor creates a Monitor that probes the given providers in order.
// When no providers are passed, it defaults to the INA219 I2C provider.
func NewMonitor(providers ...Provider) *Monitor {
	if len(providers) == 0 {
		providers = []Provider{newINA219I2CProvider()}
	}

	return &Monitor{
		providers: providers,
		history:   make([]Sample, 0, historyCap),
	}
}

// Start performs an initial sample and polls every 2 seconds until ctx is canceled.
func (m *Monitor) Start(ctx context.Context) {
	m.SampleOnce(ctx)

	go func() {
		ticker := time.NewTicker(samplePeriod)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.SampleOnce(ctx)
			}
		}
	}()
}

// SampleOnce queries providers in order and records the first successful reading.
func (m *Monitor) SampleOnce(ctx context.Context) {
	var (
		reading Reading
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

	now := time.Now().UTC()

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

	sample := Sample{
		Timestamp:  now,
		VoltageV:   reading.VoltageV,
		ShuntMV:    reading.ShuntMV,
		CurrentMA:  reading.CurrentMA,
		PowerW:     reading.PowerW,
		Percentage: reading.Percentage,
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
		m.cccvPhase = ClassifyCCCVPhase(reading.CurrentMA, reading.VoltageV)
	}

	m.bus = reading.Source
	m.address = reading.Address
	m.sensor = reading.Sensor
	m.latest = sample
	m.state = reading.State

	if len(m.history) >= historyCap {
		copy(m.history, m.history[1:])
		m.history[len(m.history)-1] = sample
	} else {
		m.history = append(m.history, sample)
	}
}

// Snapshot returns a thread-safe copy of the latest reading and history buffer.
func (m *Monitor) Snapshot() Snapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()

	histCopy := make([]Sample, len(m.history))
	copy(histCopy, m.history)

	return Snapshot{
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

// ClassifyState returns the high-level battery state from current and voltage.
func ClassifyState(currentMA, voltageV float64) string {
	if currentMA > chargeMA {
		return "charging"
	}

	if currentMA >= dischargeMA && voltageV >= fullThreshold {
		return "full"
	}

	if currentMA < dischargeMA {
		return "discharging"
	}

	return "idle"
}

// ClassifyCCCVPhase returns the Li-ion CC/CV (Constant Current / Constant Voltage)
// phase from instantaneous pack current and voltage.
func ClassifyCCCVPhase(currentMA, voltageV float64) string {
	if currentMA > chargeMA {
		if voltageV >= fullThreshold {
			return "cv"
		}

		return "cc"
	}

	if currentMA >= dischargeMA && voltageV >= fullThreshold {
		return "full"
	}

	if currentMA < dischargeMA {
		return "discharge"
	}

	return "standby"
}

// VoltageTo3SPercent maps 3S Li-ion pack voltage (9.6V - 12.6V) to 0-100%.
func VoltageTo3SPercent(v float64) float64 {
	type pt struct{ v, p float64 }

	curve := []pt{
		{minVoltage3S, 0},
		{10.20, 5},
		{10.65, 12},
		{10.95, 22},
		{11.15, 35},
		{11.35, 50},
		{11.60, 65},
		{11.90, 78},
		{12.20, 88},
		{fullThreshold, 96},
		{maxVoltage3S, 100},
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
