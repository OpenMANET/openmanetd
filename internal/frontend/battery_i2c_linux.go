//go:build linux

package frontend

import (
	"context"
	"fmt"
	"os"
	"syscall"
)

const (
	i2cSlaveIoctl = 0x0703
	i2cDevicePath = "/dev/i2c-1"
	ina219Addr    = 0x41
)

type ina219I2CProvider struct {
	devicePath string
	address    uint8
}

func newINA219I2CProvider() BatteryProvider {
	return &ina219I2CProvider{
		devicePath: i2cDevicePath,
		address:    ina219Addr,
	}
}

func (p *ina219I2CProvider) Name() string {
	return "i2c"
}

func (p *ina219I2CProvider) Read(_ context.Context) (BatteryReading, error) {
	f, err := os.OpenFile(p.devicePath, os.O_RDWR, 0)
	if err != nil {
		return BatteryReading{}, fmt.Errorf("open %s: %w", p.devicePath, err)
	}
	defer f.Close()

	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), i2cSlaveIoctl, uintptr(p.address))
	if errno != 0 {
		return BatteryReading{}, fmt.Errorf("ioctl I2C_SLAVE 0x%02x: %w", p.address, errno)
	}

	shuntRaw, err := readINA219Reg16(f, 0x01)
	if err != nil {
		return BatteryReading{}, fmt.Errorf("read shunt reg: %w", err)
	}

	busRaw, err := readINA219Reg16(f, 0x02)
	if err != nil {
		return BatteryReading{}, fmt.Errorf("read bus reg: %w", err)
	}

	// INA219 Shunt Voltage: signed 16-bit, 10 uV / LSB = 0.01 mV / LSB.
	// Waveshare UPS Module 3S uses a 0.01 ohm shunt, so 10 uV / 0.01 ohm = 1.0 mA / LSB.
	shuntSigned := int16(shuntRaw)
	shuntMV := float64(shuntSigned) * 0.01
	currentMA := float64(shuntSigned)

	// INA219 Bus Voltage: bits [15:3], 4 mV / LSB.
	voltageV := float64(busRaw>>3) * 0.004

	return BatteryReading{
		Protocol:       "i2c",
		ChargeProtocol: "CCCV",
		CCCVPhase:      classifyCCCVPhase(currentMA, voltageV),
		Source:         p.devicePath,
		Address:        fmt.Sprintf("0x%02x", p.address),
		Sensor:         "INA219",
		VoltageV:       voltageV,
		ShuntMV:        shuntMV,
		CurrentMA:      currentMA,
		PowerW:         voltageV * (currentMA / 1000.0),
		Percentage:     voltageTo3SPercent(voltageV),
		State:          classifyBatteryState(currentMA, voltageV),
	}, nil
}

func readINA219Reg16(f *os.File, reg byte) (uint16, error) {
	if _, err := f.Write([]byte{reg}); err != nil {
		return 0, fmt.Errorf("write reg 0x%02x: %w", reg, err)
	}

	var buf [2]byte
	if _, err := f.Read(buf[:]); err != nil {
		return 0, fmt.Errorf("read reg 0x%02x: %w", reg, err)
	}

	return uint16(buf[0])<<8 | uint16(buf[1]), nil
}
