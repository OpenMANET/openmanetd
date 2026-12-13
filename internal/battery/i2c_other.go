//go:build !linux

package battery

import (
	"context"
	"errors"
)

type ina219I2CProvider struct{}

func newINA219I2CProvider() Provider {
	return &ina219I2CProvider{}
}

func (p *ina219I2CProvider) Name() string {
	return "i2c"
}

func (p *ina219I2CProvider) Read(_ context.Context) (Reading, error) {
	return Reading{}, errors.New("i2c not supported on non-linux")
}
