//go:build !linux

package frontend

import (
	"context"
	"errors"
)

type ina219I2CProvider struct{}

func newINA219I2CProvider() BatteryProvider {
	return &ina219I2CProvider{}
}

func (p *ina219I2CProvider) Name() string {
	return "i2c"
}

func (p *ina219I2CProvider) Read(_ context.Context) (BatteryReading, error) {
	return BatteryReading{}, errors.New("i2c not supported on non-linux")
}
