package comms

import (
	"context"
	"errors"
	"fmt"

	"github.com/openmanet/openmanetd/internal/bluetooth"
)

// StartBluetooth temporarily replaces the local audio source during setup.
// Persisted comms settings are untouched; canceling setup restores a previously
// running non-Bluetooth runtime. Lease keeps setup TX disabled until activation.
func (m *CommsManager) StartBluetooth(ctx context.Context, accessory bluetooth.Accessory, lease *bluetooth.Lease) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	cc := m.buildFn()
	cc.ControlSource = controlSourceBS22
	cc.BluetoothDevicePath = string(accessory.Path)
	cc.BluetoothSession = lease
	tone := make(chan chan error, 1) // At most one pending user test tone.
	cc.testToneC = tone

	cc.AudioMixerStartup = nil // USB OpenVLM mixer settings do not apply to HFP.
	if !cc.bluetoothConnectionAllowed() {
		return ErrBluetoothDisabled
	}

	if _, err := cc.selectedBluetoothAudioSpec(); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("start Bluetooth: %w", err)
	}

	replaces := !m.bluetoothRunning && m.running

	m.disableLocked()

	if replaces {
		// Only now, because comms may save its last talk group while it stops.
		previous := m.buildFn()
		if !previous.usesBluetooth() {
			m.bluetoothRestore = previous
		}
	}

	if err := m.enableLocked(ctx, cc); err != nil {
		m.bluetoothRunning = false

		return errors.Join(err, m.restoreLocked())
	}

	m.bluetoothRunning = true
	m.bluetoothTone = tone

	return nil
}

// StopBluetooth joins the Bluetooth runtime before restoring the prior source.
// The lifecycle owner revokes its lease before calling this method.
func (m *CommsManager) StopBluetooth() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.bluetoothRunning {
		return nil
	}

	m.disableLocked()
	m.bluetoothRunning = false

	return m.restoreLocked()
}

// restoreLocked starts what ran before Bluetooth, if anything did. It logs why nothing runs
// now, because a radio device is told to look there.
func (m *CommsManager) restoreLocked() error {
	previous := m.bluetoothRestore
	m.bluetoothRestore = nil

	if previous == nil {
		m.logger.Info().Msg("comms: nothing to go back to after Bluetooth: it did not run before, or needs Bluetooth itself")
		m.settle(StateFailed)

		return nil
	}

	if err := m.enableLocked(context.Background(), previous); err != nil {
		m.logger.Error().Err(err).Msg("comms: could not go back to what ran before Bluetooth")
		m.settle(StateFailed)

		return err
	}

	return nil
}

func (m *CommsManager) TestBluetoothTone(ctx context.Context) error {
	m.mu.Lock()
	tone, running := m.bluetoothTone, m.bluetoothRunning
	m.mu.Unlock()

	if !running || tone == nil {
		return ErrNotRunning
	}

	reply := make(chan error, 1)
	select {
	case tone <- reply:
	case <-ctx.Done():
		return fmt.Errorf("queue test tone: %w", ctx.Err())
	}

	select {
	case err := <-reply:
		return err
	case <-ctx.Done():
		return fmt.Errorf("wait for test tone: %w", ctx.Err())
	}
}
