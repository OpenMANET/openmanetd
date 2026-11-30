package control

import (
	"bufio"
	"context"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// Use a private bus so the production subscriptions, signals and method calls
// run end to end without touching the host Bluetooth controller.
func headsetTestBus(t *testing.T) *dbus.Conn {
	t.Helper()

	if _, err := exec.LookPath("dbus-daemon"); err != nil {
		t.Skip("private Bluetooth bus needs dbus-daemon")
	}

	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, "dbus-daemon", "--session", "--nofork", "--print-address=1")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })

	addr, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", strings.TrimSpace(addr))

	conn, err := dbus.ConnectSystemBus()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	for _, name := range []string{bluezService, bluealsaService} {
		reply, err := conn.RequestName(name, dbus.NameFlagDoNotQueue)
		require.NoError(t, err)
		require.Equal(t, dbus.RequestNameReplyPrimaryOwner, reply)
	}

	return conn
}

type headsetReady struct{ buttons, hfp atomic.Bool }

func (r *headsetReady) ObserveButtonsReady(ready bool) { r.buttons.Store(ready) }
func (r *headsetReady) ObserveHFPReady(ready bool)     { r.hfp.Store(ready) }

func TestBS22BusDeliversPTTAndJoinsWorkers(t *testing.T) {
	bus := headsetTestBus(t)
	device, objects := bs22BindingFixture()
	objects[device.Path][bluezDeviceInterface]["Paired"] = dbus.MakeVariant(true)
	binding, ok := findBS22BLEBindingForDevice(objects, device)
	require.True(t, ok)

	pcms := bluezManagedObjectMap{}
	for _, mode := range []string{"source", "sink"} {
		pcms[dbus.ObjectPath("/pcm/"+mode)] = map[string]map[string]dbus.Variant{"org.bluealsa.PCM1": {
			"Device": dbus.MakeVariant(device.Path), "Transport": dbus.MakeVariant("HFP-AG"), "Mode": dbus.MakeVariant(mode), "Running": dbus.MakeVariant(true),
		}}
	}

	const objectManager = "org.freedesktop.DBus.ObjectManager"
	require.NoError(t, bus.ExportMethodTable(map[string]interface{}{"GetManagedObjects": func() (bluezManagedObjectMap, *dbus.Error) { return objects, nil }}, bluezRootPath, objectManager))
	require.NoError(t, bus.ExportMethodTable(map[string]interface{}{"GetManagedObjects": func() (bluezManagedObjectMap, *dbus.Error) { return pcms, nil }}, bluealsaManagerPath, objectManager))
	require.NoError(t, bus.ExportMethodTable(map[string]interface{}{"StartNotify": func() *dbus.Error { return nil }}, binding.NotifyPath, bluezGattCharacteristicInterface))

	writes := make(chan []byte, 4)

	require.NoError(t, bus.ExportMethodTable(map[string]interface{}{"WriteValue": func(b []byte, _ map[string]dbus.Variant) *dbus.Error {
		writes <- b

		return nil
	}}, binding.WritePath, bluezGattCharacteristicInterface))

	ready := &headsetReady{}
	source, err := NewSelectedBS22EventSource(zerolog.Nop(), device.Path, ready)
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	events := source.Events(ctx)
	select {
	case data := <-writes:
		require.Equal(t, []byte{0x10, 0x0a, 0x00, 0x0d}, data)
	case <-ctx.Done():
		t.Fatal("missing initial ReadSettings command")
	}

	require.Eventually(t, func() bool { return ready.buttons.Load() && ready.hfp.Load() }, 3*time.Second, 10*time.Millisecond)

	for _, step := range []struct {
		code  byte
		event PTTEvent
	}{{0x10, PTTDown}, {0x11, PTTUp}} {
		data := []byte{0x10, 0x0a, 0x01, 0x01, 0x10, step.code}
		require.NoError(t, bus.Emit(binding.NotifyPath, bluezPropertiesChangedSignal, bluezGattCharacteristicInterface, map[string]dbus.Variant{"Value": dbus.MakeVariant(data)}, []string{}))

		select {
		case got := <-events:
			require.Equal(t, step.event, got)
		case <-ctx.Done():
			t.Fatal("missing headset PTT event")
		}
	}

	cancel()

	select {
	case _, open := <-events:
		require.False(t, open)
	case <-time.After(3 * time.Second):
		t.Fatal("Bluetooth workers did not stop")
	}

	require.False(t, ready.hfp.Load())
	require.False(t, ready.buttons.Load())
}

func TestBS22BusFallsBackToExplicitLEAdapterConnection(t *testing.T) {
	bus := headsetTestBus(t)
	device := bs22DeviceInfo{Path: "/org/bluez/hci0/dev_A", AdapterPath: "/org/bluez/hci0", Address: "01:02:03:04:05:06", AddressType: "random"}
	// Older BlueZ omits Bearer.LE1. Adapter1.ConnectDevice must request LE
	// using the advertised address type, even if a Classic link already exists.
	calls := make(chan map[string]dbus.Variant, 1)

	require.NoError(t, bus.ExportMethodTable(map[string]interface{}{
		"ConnectDevice": func(props map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
			calls <- props

			return device.Path, nil
		},
	}, device.AdapterPath, bluezAdapterInterface))
	require.NoError(t, connectBlueZDevice(bus, device))

	select {
	case props := <-calls:
		require.Equal(t, device.Address, props["Address"].Value())
		require.Equal(t, device.AddressType, props["AddressType"].Value())
	default:
		t.Fatal("missing adapter connection request")
	}
}

func TestHFPRequestsSelectedProfileOnceWhileWaitingForAudio(t *testing.T) {
	bus := headsetTestBus(t)
	device, objects := bs22BindingFixture()
	objects[device.Path][bluezDeviceInterface]["Paired"] = dbus.MakeVariant(true)

	const objectManager = "org.freedesktop.DBus.ObjectManager"
	require.NoError(t, bus.ExportMethodTable(map[string]interface{}{"GetManagedObjects": func() (bluezManagedObjectMap, *dbus.Error) { return objects, nil }}, bluezRootPath, objectManager))
	require.NoError(t, bus.ExportMethodTable(map[string]interface{}{"GetManagedObjects": func() (bluezManagedObjectMap, *dbus.Error) { return bluezManagedObjectMap{}, nil }}, bluealsaManagerPath, objectManager))

	profiles := make(chan string, 2)

	require.NoError(t, bus.ExportMethodTable(map[string]interface{}{"ConnectProfile": func(uuid string) *dbus.Error {
		profiles <- uuid

		return nil
	}}, device.Path, bluezDeviceInterface))

	ready := &headsetReady{}
	source := bs22EventSource{log: zerolog.Nop(), selectedDevice: device.Path, readiness: ready}

	var last time.Time
	source.ensureHFP(t.Context(), bus, &last)
	source.ensureHFP(t.Context(), bus, &last)
	require.Len(t, profiles, 1)
	require.Equal(t, bs22HandsFreeUUID, <-profiles)
	require.False(t, ready.hfp.Load(), "profile connection alone does not establish running audio")
}
