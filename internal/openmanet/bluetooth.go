package openmanet

import (
	"context"
	"path/filepath"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/openmanet/openmanetd/internal/bluetooth"
	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/config"
	"github.com/openmanet/openmanetd/internal/openmanet/server/handlers"
	"github.com/rs/zerolog"
)

// startConfiguredBluetooth is startBluetooth with what the config says.
func startConfiguredBluetooth(ctx context.Context, runtime *comms.CommsManager, cfg *config.Config, log zerolog.Logger) (handlers.BluetoothManager, func()) {
	return startBluetooth(ctx, runtime, cfg.GetConfigFilePath(), cfg.GetBluetoothManaged(), log)
}

// startBluetooth takes over the node's Bluetooth controllers and returns their manager and
// what stops it. When managed is false it leaves them alone, because another program may
// use them, and there is no manager.
func startBluetooth(ctx context.Context, runtime *comms.CommsManager, configPath string, managed bool, log zerolog.Logger) (handlers.BluetoothManager, func()) {
	if !managed {
		log.Info().Msg("Bluetooth is left alone because bluetooth.managed is false")

		return nil, func() {}
	}

	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		log.Warn().Err(err).Msg("Bluetooth system bus unavailable")

		return nil, func() {}
	}

	store := bluetooth.FileStore{Path: filepath.Join(filepath.Dir(configPath), "bluetooth.json")}

	manager := bluetooth.NewManager(bluetooth.NewBlueZ(conn), runtime, store)
	if err := manager.Initialize(ctx); err != nil {
		log.Warn().Err(err).Msg("Bluetooth startup remains disabled")
	}

	monitorCtx, cancel := context.WithCancel(ctx)

	done := make(chan struct{})
	go func() {
		defer close(done)

		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-monitorCtx.Done():
				return
			case <-ticker.C:
				if err := manager.Reconcile(monitorCtx); err != nil {
					log.Debug().Err(err).Msg("Bluetooth controller reconciliation pending")
				}
			}
		}
	}()

	return manager, func() {
		cancel()
		<-done

		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()

		if err := manager.Shutdown(cleanup); err != nil {
			log.Error().Err(err).Msg("Bluetooth shutdown failed")
		}

		if err := conn.Close(); err != nil {
			log.Debug().Err(err).Msg("Bluetooth bus close")
		}
	}
}
