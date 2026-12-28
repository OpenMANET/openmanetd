package comms

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openmanet/openmanetd/internal/bluetooth"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBluetoothSetupCannotTransmit(t *testing.T) {
	session := &fakeBluetoothSession{connected: true}
	cfg := newSilentComms()
	cfg.ControlSource = controlSourceBS22
	cfg.BluetoothSession = session
	cfg.PttStartDelayMs = -1
	stream := &mockStream{}
	rt := newTestRuntime(stream)

	src := &mockEventSource{ch: make(chan control.PTTEvent, 2)}
	src.ch <- control.PTTDown

	src.ch <- control.PTTUp

	close(src.ch)
	cfg.Run(context.Background(), rt, src)
	require.Equal(t, []bool{true, false, false}, session.presses)
	require.Zero(t, stream.txEnableCalls, "setup opened microphone TX gate")
	require.False(t, rt.Broadcasting.Load())
	// Even an already encoded frame must not bypass the setup gate.
	cfg.sendToAllPorts(rt, []byte{1, 2, 3})
	sender := rt.Ports[0].RTPSess.(*mockRTPSender)
	require.Empty(t, sender.Payloads)
}

func TestHardwareAudioCleanupRevokesReadinessBeforeClosingStreams(t *testing.T) {
	session := bluetooth.NewSession(true, false)
	_, err := session.Begin()
	require.NoError(t, err)

	lease := session.Lease()
	lease.ObserveAudioReady(true)
	cfg := &CommsConfig{BluetoothSession: lease}
	port := &PortChannel{}
	port.setPlaybackStream(&fakeAudioStream{})
	rt := &CommsRuntime{Ports: []*PortChannel{port}}
	calls := 0
	cleanup := cfg.hardwareAudioCleanup(rt, func() {
		calls++

		require.False(t, session.Snapshot().AudioReady)
		require.False(t, port.playbackStreamInstalled(), "closed hardware must be detached first")
	})
	cleanup()
	require.Equal(t, 1, calls, "cleanup must reach the hardware closer without recursion")
}

func TestBluetoothTransmissionRequiresExplicitActivation(t *testing.T) {
	cfg := newSilentComms()
	cfg.ControlSource = controlSourceBS22
	cfg.PttStartDelayMs = -1
	stream := &mockStream{}
	rt := newTestRuntime(stream)
	cfg.beginTransmission(rt)
	require.Zero(t, stream.txEnableCalls, "missing lifecycle must fail closed")

	cfg.BluetoothSession = &fakeBluetoothSession{connected: true, active: true}
	cfg.beginTransmission(rt)
	require.Equal(t, 1, stream.txEnableCalls)
	cfg.sendToAllPorts(rt, []byte{1})
	require.Len(t, rt.Ports[0].RTPSess.(*mockRTPSender).Payloads, 1)
}

func TestBluetoothStartRequiresConsentBeforeHardware(t *testing.T) {
	cfg := newSilentComms()
	cfg.Enable = true
	cfg.ControlSource = controlSourceBS22
	require.ErrorIs(t, cfg.Start(context.Background()), ErrBluetoothDisabled)
}

func TestSelectedBluetoothAudioUsesExactAccessory(t *testing.T) {
	cfg := NewComms(CommsConfig{ControlSource: controlSourceBS22, BluetoothDevicePath: "/org/bluez/hci0/dev_41_42_86_99_1D_61"})
	cfg.applyDefaults()
	require.Equal(t, "bluealsa:DEV=41:42:86:99:1D:61,PROFILE=sco", cfg.BluetoothInputDevice)
	require.Equal(t, cfg.BluetoothInputDevice, cfg.BluetoothOutputDevice)
	cfg.BluetoothDevicePath = "/org/bluez/hci0/dev_41_42_86_99_1D_61/service1"
	_, err := cfg.selectedBluetoothAudioSpec()
	require.Error(t, err)
}

func TestBluetoothRuntimeRestoresPreviousComms(t *testing.T) {
	started := make(chan *CommsConfig, 3)
	saved := 1 // the talk group in the config file; used with the manager's lock held
	m := &CommsManager{logger: zerolog.Nop(), buildFn: func() *CommsConfig {
		return NewComms(CommsConfig{ControlSource: defaultCtrlSrc, RoapiTalkgroup: saved})
	}, startFn: func(cc *CommsConfig) startFunc {
		started <- cc

		return func(ctx context.Context) error {
			<-ctx.Done()

			if !cc.usesBluetooth() {
				saved = 3 // as with ROAPI, when a talk group was selected a moment ago
			}

			return nil
		}
	}}
	t.Cleanup(m.Disable)
	require.NoError(t, m.Enable())
	require.Equal(t, defaultCtrlSrc, (<-started).ControlSource)

	session := bluetooth.NewSession(true, false)
	_, err := session.Begin()
	require.NoError(t, err)
	require.NoError(t, m.StartBluetooth(context.Background(), bluetooth.Accessory{Path: "/org/bluez/hci0/dev_41_42_86_99_1D_61"}, session.Lease()))

	cfg := <-started
	require.Equal(t, controlSourceBS22, cfg.ControlSource)
	require.False(t, cfg.transmissionAllowed())
	require.Nil(t, cfg.AudioMixerStartup)
	session.Off()
	require.NoError(t, m.StopBluetooth())

	cfg = <-started
	require.Equal(t, defaultCtrlSrc, cfg.ControlSource)
	require.Equal(t, 3, cfg.RoapiTalkgroup, "what comms saved while it stopped")
}

// Bluetooth can start again while it runs, and somebody may have saved other settings by
// then. What comes back afterwards is what ran before the first start, or nothing.
func TestBluetoothRuntimeStartedTwiceRestoresWhatRanBefore(t *testing.T) {
	for name, tt := range map[string]struct {
		running bool
		want    []string // the control source of each run
	}{
		"comms was on":  {true, []string{defaultCtrlSrc, controlSourceBS22, controlSourceBS22, defaultCtrlSrc}},
		"comms was off": {false, []string{controlSourceBS22, controlSourceBS22}},
	} {
		t.Run(name, func(t *testing.T) {
			var started []string

			saved := defaultCtrlSrc
			m := &CommsManager{
				logger:  zerolog.Nop(),
				buildFn: func() *CommsConfig { return NewComms(CommsConfig{ControlSource: saved}) },
				startFn: func(cc *CommsConfig) startFunc {
					started = append(started, cc.ControlSource)

					return func(ctx context.Context) error {
						<-ctx.Done()

						return nil
					}
				},
			}
			t.Cleanup(m.Disable)

			if tt.running {
				require.NoError(t, m.Enable())
			}

			session := bluetooth.NewSession(true, false)
			_, err := session.Begin()
			require.NoError(t, err)

			accessory := bluetooth.Accessory{Path: "/org/bluez/hci0/dev_41_42_86_99_1D_61"}
			require.NoError(t, m.StartBluetooth(t.Context(), accessory, session.Lease()))

			saved = controlSourceWeb

			require.NoError(t, m.StartBluetooth(t.Context(), accessory, session.Lease()))
			require.NoError(t, m.StopBluetooth())
			require.Equal(t, tt.want, started)
			require.Equal(t, tt.running, m.IsRunning())
		})
	}
}

// A radio device that asks while Bluetooth takes comms over, or gives it back, is told to come
// back. It asks here whenever no comms runs. In the end it depends on what is left to run.
func TestBluetoothRuntimeState(t *testing.T) {
	accessory := bluetooth.Accessory{Path: "/org/bluez/hci0/dev_41_42_86_99_1D_61"}

	for name, tt := range map[string]struct {
		saved string // the control source in the config file, which Bluetooth leaves alone
		on    bool   // whether comms is turned on there
		runs  int    // how often comms has run in the end
		after State  // once Bluetooth has gone
	}{
		"comms comes back":                 {defaultCtrlSrc, true, 3, StateOn},
		"comms needs Bluetooth by itself":  {controlSourceBS22, true, 1, StateFailed},
		"comms is turned off without that": {defaultCtrlSrc, false, 1, StateOff},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var runs int

				m, log := newStateManager(t, tt.saved, nil)
				require.NoError(t, m.cfg.PersistCommsConfig(tt.on, tt.saved, nil))

				during := StateOff
				if tt.on {
					during = StateOn
				}

				m.startFn = func(cc *CommsConfig) startFunc {
					if runs++; runs > 1 {
						assert.Equal(t, during, m.State(), "before run %d", runs)
					}

					return func(ctx context.Context) error {
						// Like comms, it looks now and then whether Bluetooth may go on.
						for ctx.Err() == nil && cc.bluetoothConnectionAllowed() {
							select {
							case <-ctx.Done():
							case <-time.After(time.Second):
							}
						}

						assert.Equal(t, during, m.State(), "while a run stops")

						return nil
					}
				}

				if tt.on {
					err := m.Enable()
					assert.Equal(t, tt.saved == controlSourceBS22, err != nil, "%v", err)
				}

				session := bluetooth.NewSession(true, false)
				_, err := session.Begin()
				require.NoError(t, err)
				require.NoError(t, m.StartBluetooth(t.Context(), accessory, session.Lease()))
				assert.Equal(t, during, m.State())

				// The run notices by itself that it may not go on. StopBluetooth comes later.
				session.Off()
				time.Sleep(2 * time.Second)
				assert.Equal(t, during, m.State(), "between the end and StopBluetooth")

				require.NoError(t, m.StopBluetooth())
				assert.Equal(t, tt.after, m.State())
				assert.Equal(t, tt.runs, runs)
				assert.Equal(t, tt.after != StateOn, strings.Contains(log.String(), "nothing to go back to"), log.String())
			})
		})
	}
}

// Bluetooth is turned off again while comms stops for it, so it does not start.
func TestBluetoothRuntimeFailedStartRestoresComms(t *testing.T) {
	session := bluetooth.NewSession(true, false)
	_, err := session.Begin()
	require.NoError(t, err)

	var started []string

	m, _ := newStateManager(t, defaultCtrlSrc, nil)
	m.startFn = func(cc *CommsConfig) startFunc {
		started = append(started, cc.ControlSource)

		return func(ctx context.Context) error {
			<-ctx.Done()
			session.Off()

			return nil
		}
	}
	require.NoError(t, m.Enable())

	accessory := bluetooth.Accessory{Path: "/org/bluez/hci0/dev_41_42_86_99_1D_61"}
	require.ErrorIs(t, m.StartBluetooth(t.Context(), accessory, session.Lease()), ErrBluetoothDisabled)
	assert.Equal(t, []string{defaultCtrlSrc, defaultCtrlSrc}, started)
	assert.True(t, m.IsRunning())
	assert.Equal(t, StateOn, m.State())
}

// Somebody has written a wrong control source into the config file while comms ran.
func TestBluetoothRuntimeCannotRestoreComms(t *testing.T) {
	m, log := newStateManager(t, defaultCtrlSrc, func(ctx context.Context) error {
		<-ctx.Done()

		return nil
	})
	require.NoError(t, m.Enable())
	require.NoError(t, m.cfg.PersistCommsConfig(true, "unsupported-source", nil))

	session := bluetooth.NewSession(true, false)
	_, err := session.Begin()
	require.NoError(t, err)

	accessory := bluetooth.Accessory{Path: "/org/bluez/hci0/dev_41_42_86_99_1D_61"}
	require.NoError(t, m.StartBluetooth(t.Context(), accessory, session.Lease()))
	require.ErrorContains(t, m.StopBluetooth(), "unknown ControlSource")
	assert.Equal(t, StateFailed, m.State())
	assert.Contains(t, log.String(), "unknown ControlSource")
}

func TestBluetoothSetupToneDoesNotOpenTX(t *testing.T) {
	cfg := newSilentComms()
	cfg.ControlSource = controlSourceBS22
	cfg.BluetoothSession = &fakeBluetoothSession{connected: true}
	requests := make(chan chan error, 1)
	cfg.testToneC = requests
	rt := newTestRuntime(&mockStream{})
	events := make(chan control.PTTEvent)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() { defer close(done); cfg.Run(ctx, rt, &mockEventSource{ch: events}) }()

	t.Cleanup(func() { cancel(); close(events); <-done })

	reply := make(chan error, 1)
	requests <- reply

	require.NoError(t, <-reply)
	require.Equal(t, rt.BeepBufferStart, <-rt.Ports[0].PlaybackBuffer)
	require.False(t, rt.Broadcasting.Load())
	cfg.sendToAllPorts(rt, []byte{1})
	require.Empty(t, rt.Ports[0].RTPSess.(*mockRTPSender).Payloads)
}

func TestBluetoothChannelSteps(t *testing.T) {
	for _, tc := range []struct {
		name                string
		current, step, want int
		active, held        bool
	}{
		{"next", 1, 1, 2, true, false}, {"previous", 2, -1, 1, true, false},
		{"wrap next", 3, 1, 1, true, false}, {"wrap previous", 1, -1, 3, true, false},
		{"setup ignored", 1, 1, 1, false, false}, {"held PTT ignored", 1, 1, 1, true, true},
		{"invalid ignored", 1, 5, 1, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newSelectTestService(t, 3)
			svc.Cfg.ControlSource = controlSourceBS22
			svc.Cfg.BluetoothSession = &fakeBluetoothSession{connected: true, active: tc.active}
			svc.Rt.ActiveChannel.Store(int32(tc.current))
			svc.Rt.Broadcasting.Store(tc.held)
			require.NoError(t, svc.Cfg.stepBluetoothChannel(svc.Rt, tc.step))
			require.Equal(t, tc.want, svc.ActiveTalkGroup())
			require.Equal(t, tc.held, svc.Rt.Broadcasting.Load())

			if tc.want != tc.current {
				for i, p := range svc.Rt.Ports {
					require.Equal(t, i+1 == tc.want, p.SendEnabled.Load())
					require.Equal(t, i+1 == tc.want, p.ReceiveEnabled.Load())
				}
			}
		})
	}
}

func TestBluetoothToneRequestLifecycle(t *testing.T) {
	m := &CommsManager{}
	require.ErrorIs(t, m.TestBluetoothTone(t.Context()), ErrNotRunning)

	m.bluetoothRunning = true
	m.bluetoothTone = make(chan chan error, 1)
	toneErr := errors.New("playback stream closed")

	t.Run("playback result", func(t *testing.T) {
		for _, reply := range []error{nil, toneErr} {
			done := make(chan struct{})
			go func() {
				defer close(done)

				request := <-m.bluetoothTone
				request <- reply
			}()

			got := m.TestBluetoothTone(t.Context())

			<-done
			require.ErrorIs(t, got, reply)
		}
	})
	t.Run("queue full", func(t *testing.T) {
		pending := make(chan error, 1)
		m.bluetoothTone <- pending

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		require.ErrorIs(t, m.TestBluetoothTone(ctx), context.Canceled)
		require.Equal(t, pending, <-m.bluetoothTone)
	})
	t.Run("canceled during playback", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		done := make(chan error, 1)
		go func() { done <- m.TestBluetoothTone(ctx) }()

		reply := <-m.bluetoothTone

		cancel()
		require.ErrorIs(t, <-done, context.Canceled)

		select {
		case reply <- nil:
		default:
			t.Fatal("a late playback reply would block the audio worker")
		}
	})
}
