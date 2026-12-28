package openmanet

import (
	"bytes"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/godbus/dbus/v5"
	"github.com/openmanet/openmanetd/internal/bluetooth"
	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/config"
	"github.com/openmanet/openmanetd/internal/testutil/dbustest"
	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
)

func TestBluetoothStartupAndShutdownPreserveSavedHeadset(t *testing.T) {
	bus := dbustest.Start(t, "org.bluez")

	const (
		adapter          dbus.ObjectPath = "/org/bluez/hci0"
		adapterInterface                 = "org.bluez.Adapter1"
	)

	var powerOff atomic.Int32

	require.NoError(t, bus.ExportMethodTable(map[string]any{
		"GetManagedObjects": func() (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, *dbus.Error) {
			return map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
				adapter: {adapterInterface: {"Powered": dbus.MakeVariant(false)}},
			}, nil
		},
	}, "/", "org.freedesktop.DBus.ObjectManager"))
	require.NoError(t, bus.ExportMethodTable(map[string]any{
		"Set": func(iface, property string, value dbus.Variant) *dbus.Error {
			if iface != adapterInterface || property != "Powered" || value.Value() != false {
				return dbus.NewError("org.bluez.Error.Rejected", nil)
			}

			powerOff.Add(1)

			return nil
		},
	}, adapter, "org.freedesktop.DBus.Properties"))

	dir := t.TempDir()
	store := bluetooth.FileStore{Path: filepath.Join(dir, "bluetooth.json")}
	saved := bluetooth.Settings{DeviceName: "BS-22", DeviceAddress: "41:42:86:99:1D:61"}
	require.NoError(t, store.Save(saved))
	manager, stop := startBluetooth(t.Context(), &comms.CommsManager{}, filepath.Join(dir, "config.yml"), true, zerolog.Nop())
	shutdown := sync.OnceFunc(stop)
	t.Cleanup(shutdown)
	require.NotNil(t, manager)
	status, err := manager.Status(t.Context())
	require.NoError(t, err)
	require.Equal(t, saved, status.Settings)
	require.False(t, status.State.Enabled)
	require.False(t, status.State.ConnectAllowed)
	require.EqualValues(t, 1, powerOff.Load())

	shutdown()
	require.EqualValues(t, 2, powerOff.Load(), "shutdown powers down the controller")
	_, err = manager.Status(t.Context())
	require.Error(t, err, "shutdown closes the manager's bus connection")
	persisted, err := store.Load()
	require.NoError(t, err)
	require.Equal(t, saved, persisted)
}

func TestBluetoothUnavailableAtStartup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+filepath.Join(dir, "missing"))
	manager, stop := startBluetooth(t.Context(), &comms.CommsManager{}, filepath.Join(dir, "config.yml"), true, zerolog.Nop())
	require.Nil(t, manager)
	stop()
}

func TestStartBluetooth_Unmanaged(t *testing.T) {
	dir := t.TempDir()
	// An attempt to open the system bus fails, and says so in the log.
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+filepath.Join(dir, "missing"))

	start := func(managed bool) string {
		var log bytes.Buffer

		manager, stop := startBluetooth(t.Context(), &comms.CommsManager{}, filepath.Join(dir, "config.yml"), managed, zerolog.New(&log))
		stop()
		// Not require.Nil, which also accepts a nil pointer in the interface. The handler
		// would take that for a manager.
		require.True(t, manager == nil)

		return log.String()
	}

	require.Contains(t, start(true), "system bus")

	unmanaged := start(false)
	require.NotContains(t, unmanaged, "system bus")
	require.Contains(t, unmanaged, "bluetooth.managed")
}

func TestStartConfiguredBluetooth(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+filepath.Join(dir, "missing"))

	for name, tt := range map[string]struct{ settings, log string }{
		"managed":   {"bluetooth: {managed: true}", "system bus"},
		"unmanaged": {"bluetooth: {managed: false}", "bluetooth.managed"},
	} {
		t.Run(name, func(t *testing.T) {
			v := viper.New()
			v.SetConfigType("yaml")
			require.NoError(t, v.ReadConfig(strings.NewReader(tt.settings)))

			var log bytes.Buffer

			_, stop := startConfiguredBluetooth(t.Context(), &comms.CommsManager{}, config.NewWithoutWatch(v), zerolog.New(&log))
			stop()
			require.Contains(t, log.String(), tt.log)
		})
	}
}
