package handlers_test

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	bluetoothv1 "github.com/openmanet/openmanetd/internal/api/openmanet/bluetooth/v1"
	"github.com/openmanet/openmanetd/internal/bluetooth"
	"github.com/openmanet/openmanetd/internal/openmanet/server/handlers"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestBluetoothUnavailableStatusIsPassive(t *testing.T) {
	svc := &handlers.BluetoothService{Log: zerolog.Nop()}
	status, err := svc.GetBluetoothStatus(context.Background(), &emptypb.Empty{})
	require.NoError(t, err)
	require.False(t, status.Available)
	require.False(t, status.AutoEnable)

	_, err = svc.ExecuteBluetoothAction(context.Background(), &bluetoothv1.ExecuteBluetoothActionRequest{Action: bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_BEGIN_SETUP, ControllerPath: "/org/bluez/hci0"})
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

func TestBluetoothActionsAndPreferences(t *testing.T) {
	manager := &fakeBluetoothManager{}

	svc := &handlers.BluetoothService{Log: zerolog.Nop(), Manager: manager}
	for _, tc := range []struct {
		action bluetoothv1.BluetoothAction
		call   string
	}{
		{bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_BEGIN_SETUP, "begin:/org/bluez/hci0"},
		{bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_DISCOVER, "discover:20s"},
		{bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_CONNECT, "connect:/org/bluez/hci0/dev_AA"},
		{bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_ACTIVATE, "activate"},
		{bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_DISCONNECT, "disconnect"},
		{bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_OFF, "off"},
		{bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_FORGET, "forget"},
		{bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_TEST_TONE, "tone"},
	} {
		_, err := svc.ExecuteBluetoothAction(context.Background(), &bluetoothv1.ExecuteBluetoothActionRequest{Action: tc.action, ControllerPath: "/org/bluez/hci0", DevicePath: "/org/bluez/hci0/dev_AA"})
		require.NoError(t, err)

		calls := manager.BluetoothCalls()
		require.Equal(t, tc.call, calls[len(calls)-1])
	}

	_, err := svc.UpdateBluetoothPreferences(context.Background(), &bluetoothv1.UpdateBluetoothPreferencesRequest{AutoEnable: true})
	require.NoError(t, err)
	require.Contains(t, manager.BluetoothCalls(), "auto:true")
}

func TestBluetoothReadinessFailureIsPrecondition(t *testing.T) {
	svc := &handlers.BluetoothService{Log: zerolog.Nop(), Manager: &fakeBluetoothManager{err: bluetooth.ErrNotReady}}
	_, err := svc.ExecuteBluetoothAction(context.Background(), &bluetoothv1.ExecuteBluetoothActionRequest{Action: bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_ACTIVATE})
	require.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
}

func TestBluetoothActionValidation(t *testing.T) {
	validator := newValidator(t)
	for _, req := range []*bluetoothv1.ExecuteBluetoothActionRequest{
		{}, {Action: 99}, {Action: bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_BEGIN_SETUP}, {Action: bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_CONNECT},
	} {
		require.Error(t, validator.Validate(req))
	}

	require.NoError(t, validator.Validate(&bluetoothv1.ExecuteBluetoothActionRequest{Action: bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_OFF}))
	require.NoError(t, validator.Validate(&bluetoothv1.ExecuteBluetoothActionRequest{Action: bluetoothv1.BluetoothAction_BLUETOOTH_ACTION_CONNECT, DevicePath: "/org/bluez/hci0/dev_AA"}))
}

func TestBluetoothStatusShowsSelectedAccessoryAndReadiness(t *testing.T) {
	controller := bluetooth.Controller{Path: "/org/bluez/hci0", Name: "Node", Powered: true}
	headset := bluetooth.Accessory{Path: "/org/bluez/hci0/dev_AA", Adapter: controller.Path, Address: "AA", Name: "BS-22", Paired: true, Connected: true, Supported: true}
	svc := handlers.BluetoothService{Manager: &fakeBluetoothManager{status: bluetooth.Status{
		Inventory: bluetooth.Inventory{Controllers: []bluetooth.Controller{controller}, Accessories: []bluetooth.Accessory{headset}},
		Selected:  headset, Settings: bluetooth.Settings{DeviceAddress: headset.Address, AutoEnable: true},
		State: bluetooth.State{Enabled: true, ButtonPressed: true, ButtonsReady: true},
	}}}
	got, err := svc.GetBluetoothStatus(t.Context(), &emptypb.Empty{})
	require.NoError(t, err)
	require.True(t, got.Available)
	require.True(t, got.AutoEnable)
	require.True(t, got.ButtonPressed)
	require.True(t, got.ButtonsReady)
	require.False(t, got.AudioReady)
	require.Len(t, got.Controllers, 1)
	require.Equal(t, controller.Name, got.Controllers[0].Name)
	require.Len(t, got.Accessories, 1)
	require.Equal(t, string(controller.Path), got.Accessories[0].ControllerPath)
	require.Equal(t, got.Accessories[0].Path, got.SelectedDevicePath)
	require.Equal(t, headset.Address, got.SavedDeviceAddress)
}

func TestBluetoothErrorsReachClient(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code connect.Code
	}{
		{"canceled", context.Canceled, connect.CodeCanceled},
		{"deadline", context.DeadlineExceeded, connect.CodeDeadlineExceeded},
		{"disabled", bluetooth.ErrDisabled, connect.CodeFailedPrecondition},
		{"bus failure", errors.New("system bus disconnected"), connect.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := handlers.BluetoothService{Log: zerolog.Nop(), Manager: &fakeBluetoothManager{err: tc.err}}
			_, err := svc.GetBluetoothStatus(t.Context(), &emptypb.Empty{})
			require.Equal(t, tc.code, connect.CodeOf(err))
			require.ErrorIs(t, err, tc.err)
			_, err = svc.UpdateBluetoothPreferences(t.Context(), &bluetoothv1.UpdateBluetoothPreferencesRequest{AutoEnable: true})
			require.Equal(t, tc.code, connect.CodeOf(err))
			require.ErrorIs(t, err, tc.err)
		})
	}
}
