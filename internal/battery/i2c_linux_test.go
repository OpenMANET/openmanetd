//go:build linux

package battery

import (
	"context"
	"errors"
	"io"
	"testing"
)

type mockI2CDev struct {
	regs     map[byte][2]byte
	writeErr error
	readErr  error
	lastReg  byte
	failOn   byte
}

func (m *mockI2CDev) Write(p []byte) (int, error) {
	if m.writeErr != nil {
		return 0, m.writeErr
	}

	if len(p) > 0 {
		m.lastReg = p[0]
		if m.failOn != 0 && m.lastReg == m.failOn {
			return 0, errors.New("i/o error")
		}
	}

	return len(p), nil
}

func (m *mockI2CDev) Read(p []byte) (int, error) {
	if m.readErr != nil {
		return 0, m.readErr
	}

	val := m.regs[m.lastReg]
	copy(p, val[:])

	return 2, nil
}

func (m *mockI2CDev) Close() error {
	return nil
}

func TestINA219I2CProvider_ReadAndErrors(t *testing.T) {
	t.Parallel()

	// Discharging: shunt = -150 mA (0xff6a), bus = 12.200V -> (12.200/0.004)<<3 = 3050<<3 = 0x5f50
	prov := &ina219I2CProvider{
		devicePath: "/dev/i2c-1",
		address:    0x41,
		openDev: func(_ string, _ uint8) (io.ReadWriteCloser, error) {
			return &mockI2CDev{
				regs: map[byte][2]byte{
					0x01: {0xff, 0x6a},
					0x02: {0x5f, 0x50},
				},
			}, nil
		},
	}

	if prov.Name() != "i2c" {
		t.Fatalf("expected name i2c, got %q", prov.Name())
	}

	r, err := prov.Read(context.Background())
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}

	if r.VoltageV < 12.19 || r.VoltageV > 12.21 {
		t.Fatalf("expected ~12.20V, got %v", r.VoltageV)
	}

	if r.CurrentMA != -150 || r.ShuntMV != -1.5 {
		t.Fatalf("expected -150 mA / -1.5 mV, got %v mA / %v mV", r.CurrentMA, r.ShuntMV)
	}

	if r.State != "discharging" || r.CCCVPhase != "discharge" {
		t.Fatalf("unexpected state/phase: %s / %s", r.State, r.CCCVPhase)
	}

	// Open error
	openErrProv := &ina219I2CProvider{
		devicePath: "/dev/i2c-99",
		address:    0x41,
		openDev: func(_ string, _ uint8) (io.ReadWriteCloser, error) {
			return nil, errors.New("no such device")
		},
	}
	if _, err := openErrProv.Read(context.Background()); err == nil {
		t.Fatal("expected error when openDev fails")
	}

	// Shunt register error
	shuntErrProv := &ina219I2CProvider{
		devicePath: "/dev/i2c-1",
		address:    0x41,
		openDev: func(_ string, _ uint8) (io.ReadWriteCloser, error) {
			return &mockI2CDev{failOn: 0x01}, nil
		},
	}
	if _, err := shuntErrProv.Read(context.Background()); err == nil {
		t.Fatal("expected error when shunt reg fails")
	}

	// Bus register error
	busErrProv := &ina219I2CProvider{
		devicePath: "/dev/i2c-1",
		address:    0x41,
		openDev: func(_ string, _ uint8) (io.ReadWriteCloser, error) {
			return &mockI2CDev{
				regs:   map[byte][2]byte{0x01: {0x00, 0x64}},
				failOn: 0x02,
			}, nil
		},
	}
	if _, err := busErrProv.Read(context.Background()); err == nil {
		t.Fatal("expected error when bus reg fails")
	}

	// Read error
	readErrProv := &ina219I2CProvider{
		devicePath: "/dev/i2c-1",
		address:    0x41,
		openDev: func(_ string, _ uint8) (io.ReadWriteCloser, error) {
			return &mockI2CDev{readErr: errors.New("read failed")}, nil
		},
	}
	if _, err := readErrProv.Read(context.Background()); err == nil {
		t.Fatal("expected error when Read fails")
	}
}
