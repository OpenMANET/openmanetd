package control

import (
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/openmanet/openmanetd/internal/testutil/dbustest"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
)

// Use a private bus so the production subscriptions, signals and method calls
// run end to end without touching the host Bluetooth controller.
func headsetTestBus(t *testing.T) *dbus.Conn {
	t.Helper()

	return dbustest.Start(t, bluezService, bluealsaService)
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

func TestBlueALSAReceivesPTTThroughRFCOMMDescriptor(t *testing.T) {
	bus := headsetTestBus(t)

	const endpoint dbus.ObjectPath = "/org/bluealsa/hci0/dev_01_02_03_04_05_06/rfcomm"

	require.NoError(t, bus.ExportMethodTable(map[string]any{
		"GetManagedObjects": func() (bluezManagedObjectMap, *dbus.Error) {
			return bluezManagedObjectMap{endpoint: {bluealsaRFCOMMInterface: {}}}, nil
		},
	}, bluealsaManagerPath, "org.freedesktop.DBus.ObjectManager"))

	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })

	fd := dbus.UnixFD(reader.Fd())

	require.NoError(t, bus.ExportMethodTable(map[string]any{
		"Open": func() (dbus.UnixFD, *dbus.Error) { return fd, nil },
	}, endpoint, bluealsaRFCOMMInterface))

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	events := NewBlueALSAXEventSource(zerolog.Nop()).Events(ctx)
	_, err = writer.WriteString("+XEVENT: PTT_DOWN\r\n")
	require.NoError(t, err)

	select {
	case event, ok := <-events:
		require.True(t, ok)
		require.Equal(t, PTTDown, event)
	case <-ctx.Done():
		t.Fatal("the headset press did not reach the PTT consumer")
	}

	require.NoError(t, writer.Close())

	select {
	case event, ok := <-events:
		require.True(t, ok)
		require.Equal(t, PTTUp, event, "disconnect while pressed must release the transmitter")
	case <-ctx.Done():
		t.Fatal("RFCOMM disconnect left PTT held")
	}

	cancel()

	select {
	case _, ok := <-events:
		require.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("RFCOMM monitor did not stop")
	}
}

func TestBS22ConnectPrefersSelectedLEBearer(t *testing.T) {
	bus := headsetTestBus(t)
	device, _ := bs22BindingFixture()
	device.AdapterPath = "/org/bluez/hci0"

	var adapterCalls atomic.Int32

	require.NoError(t, bus.ExportMethodTable(map[string]any{
		"ConnectDevice": func(_ map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
			adapterCalls.Add(1)

			return device.Path, nil
		},
	}, device.AdapterPath, bluezAdapterInterface))

	for _, tc := range []struct {
		name  string
		reply *dbus.Error
	}{
		{"connected", nil},
		{"already connected", dbus.NewError("org.bluez.Error.AlreadyConnected", nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bearerCalls atomic.Int32

			require.NoError(t, bus.ExportMethodTable(map[string]any{
				"Connect": func() *dbus.Error {
					bearerCalls.Add(1)

					return tc.reply
				},
			}, device.Path, "org.bluez.Bearer.LE1"))
			require.NoError(t, connectBlueZDevice(bus, device))
			require.EqualValues(t, 1, bearerCalls.Load())
			require.Zero(t, adapterCalls.Load(), "an established LE bearer needs no adapter fallback")
		})
	}
}

func TestBS22ConnectSurfacesLEErrorsWhenAdapterFallbackIsUnavailable(t *testing.T) {
	bus := headsetTestBus(t)
	device, _ := bs22BindingFixture()
	device.AdapterPath = "/org/bluez/hci0"

	require.ErrorContains(t, connectBlueZDevice(bus, device), "no supported BlueZ connect method")

	require.NoError(t, bus.ExportMethodTable(map[string]any{
		"Connect": func() *dbus.Error {
			return dbus.NewError("org.bluez.Error.Failed", []any{"LE connection timed out"})
		},
	}, device.Path, "org.bluez.Bearer.LE1"))
	require.ErrorContains(t, connectBlueZDevice(bus, device), "LE connection timed out")

	require.NoError(t, bus.ExportMethodTable(map[string]any{
		"ConnectDevice": func(map[string]dbus.Variant) *dbus.Error {
			return dbus.NewError("org.bluez.Error.Failed", []any{"adapter could not start discovery"})
		},
	}, device.AdapterPath, bluezAdapterInterface))
	require.ErrorContains(t, connectBlueZDevice(bus, device), "adapter could not start discovery")
}

func TestBS22FindsUnnamedDeviceByAdvertisedService(t *testing.T) {
	device, objects := bs22BindingFixture()
	props := objects[device.Path][bluezDeviceInterface]
	delete(props, "Name")
	delete(props, "Alias")
	require.False(t, isBS22Device(bs22DeviceInfo{}, props))

	for _, tc := range []struct {
		name  string
		uuids dbus.Variant
		want  bool
	}{
		{name: "unrelated", uuids: dbus.MakeVariant([]string{"0000180f-0000-1000-8000-00805f9b34fb"})},
		{name: "malformed", uuids: dbus.MakeVariant("not an array")},
		{name: "BS-22 service", uuids: dbus.MakeVariant([]string{bs22HMServiceUUID}), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			props["UUIDs"] = tc.uuids
			found, ok := findBS22Device(objects)
			require.Equal(t, tc.want, ok)

			if ok {
				require.Equal(t, device.Path, found.Path)
			}
		})
	}
}
