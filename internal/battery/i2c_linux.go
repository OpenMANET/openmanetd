//go:build linux

package battery

import (
	"context"
	"fmt"
	"io"
	"os"
	"syscall"
)

const (
	i2cSlaveIoctl = 0x0703
	i2cDevicePath = "/dev/i2c-1"
	ina219Addr    = 0x41
)

type ina219I2CProvider struct {
	openDev    func(devicePath string, addr uint8) (io.ReadWriteCloser, error)
	devicePath string
	address    uint8
}

func newINA219I2CProvider() Provider {
	return &ina219I2CProvider{
		devicePath: i2cDevicePath,
		address:    ina219Addr,
		openDev:    openLinuxI2CDevice,
	}
}

func openLinuxI2CDevice(devicePath string, addr uint8) (io.ReadWriteCloser, error) {
	f, err := os.OpenFile(devicePath, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", devicePath, err)
	}

	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), i2cSlaveIoctl, uintptr(addr))
	if errno != 0 {
		_ = f.Close()

		return nil, fmt.Errorf("ioctl I2C_SLAVE 0x%02x: %w", addr, errno)
	}

	return f, nil
}

func (p *ina219I2CProvider) Name() string {
	return "i2c"
}

func (p *ina219I2CProvider) Read(_ context.Context) (Reading, error) {
	opener := p.openDev
	if opener == nil {
		opener = openLinuxI2CDevice
	}

	dev, err := opener(p.devicePath, p.address)
	if err != nil {
		return Reading{}, err
	}
	defer dev.Close()

	shuntRaw, err := readINA219Reg16(dev, 0x01)
	if err != nil {
		return Reading{}, fmt.Errorf("read shunt reg: %w", err)
	}

	busRaw, err := readINA219Reg16(dev, 0x02)
	if err != nil {
		return Reading{}, fmt.Errorf("read bus reg: %w", err)
	}

	return decodeINA219Registers(shuntRaw, busRaw, p.devicePath, p.address), nil
}

func decodeINA219Registers(shuntRaw, busRaw uint16, devicePath string, address uint8) Reading {
	// INA219 Shunt Voltage: signed 16-bit, 10 uV / LSB = 0.01 mV / LSB.
	// Waveshare UPS Module 3S uses a 0.01 ohm shunt, so 10 uV / 0.01 ohm = 1.0 mA / LSB.
	shuntSigned := int16(shuntRaw)
	shuntMV := float64(shuntSigned) * 0.01
	currentMA := float64(shuntSigned)

	// INA219 Bus Voltage: bits [15:3], 4 mV / LSB.
	voltageV := float64(busRaw>>3) * 0.004

	return Reading{
		Protocol:       "i2c",
		ChargeProtocol: "CCCV",
		CCCVPhase:      ClassifyCCCVPhase(currentMA, voltageV),
		Source:         devicePath,
		Address:        fmt.Sprintf("0x%02x", address),
		Sensor:         "INA219",
		VoltageV:       voltageV,
		ShuntMV:        shuntMV,
		CurrentMA:      currentMA,
		PowerW:         voltageV * (currentMA / 1000.0),
		Percentage:     VoltageTo3SPercent(voltageV),
		State:          ClassifyState(currentMA, voltageV),
	}
}

func readINA219Reg16(rw io.ReadWriter, reg byte) (uint16, error) {
	if _, err := rw.Write([]byte{reg}); err != nil {
		return 0, fmt.Errorf("write reg 0x%02x: %w", reg, err)
	}

	var buf [2]byte
	if _, err := rw.Read(buf[:]); err != nil {
		return 0, fmt.Errorf("read reg 0x%02x: %w", reg, err)
	}

	return uint16(buf[0])<<8 | uint16(buf[1]), nil
}
