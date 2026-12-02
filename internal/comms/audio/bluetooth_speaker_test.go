package audio

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/openmanet/openmanetd/internal/comms/audiopool"
	"github.com/openmanet/openmanetd/internal/testutil/dbustest"
	"github.com/stretchr/testify/require"
)

func TestSpeakerGatePreservesOnsetAndMutesAfterTail(t *testing.T) {
	g := &speakerGate{wake: make(chan struct{}, 1)}

	frame := make([]int16, audiopool.FrameSize)
	for n := int16(1); n <= 5; n++ {
		for i := range frame {
			frame[i] = n
		}

		g.process(frame)
		require.True(t, g.wanted.Load())
		require.Zero(t, frame[0], "must buffer while the speaker is muted")
	}

	g.ready.Store(true)

	for n := int16(1); n <= 5; n++ {
		clear(frame)
		g.process(frame)
		require.Equal(t, n, frame[0], "first speech/tone frames must survive volume startup")
	}

	for range speakerTailFrames + speakerQueueFrames {
		clear(frame)
		g.process(frame)
	}

	require.False(t, g.wanted.Load())
	require.False(t, g.ready.Load())
	require.Zero(t, g.count)
}

func TestSpeakerGateDoesNotMuteBriefSpeechPause(t *testing.T) {
	g := &speakerGate{wake: make(chan struct{}, 1)}
	g.ready.Store(true)

	frame := make([]int16, audiopool.FrameSize)
	frame[0] = 1
	g.process(frame)

	for range speakerTailFrames - 1 {
		clear(frame)
		g.process(frame)
	}

	require.True(t, g.wanted.Load())

	frame[0] = 2
	g.process(frame)
	require.Equal(t, int16(2), frame[0])
	require.True(t, g.wanted.Load())
}

func TestSpeakerGateBoundsBacklogOnControlFailure(t *testing.T) {
	g := &speakerGate{wake: make(chan struct{}, 1)}

	frame := make([]int16, audiopool.FrameSize)
	for range speakerQueueFrames * 3 {
		frame[0] = 200
		g.process(frame)
		require.Zero(t, frame[0])
		require.LessOrEqual(t, g.count, speakerQueueFrames)
	}

	for range speakerQueueFrames + speakerTailFrames {
		clear(frame)
		g.process(frame)
	}

	require.Zero(t, g.count, "stale speech must expire when control remains unavailable")
	require.False(t, g.wanted.Load())
}

func TestSpeakerWorkerSettlesRetriesAndJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &speakerGate{wake: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		calls := make(chan bool, 8)
		first := true

		go func() {
			defer close(done)

			g.run(ctx, func(_ context.Context, on bool) error {
				calls <- on

				if first {
					first = false

					return errors.New("transient control failure")
				}

				return nil
			})
		}()

		t.Cleanup(func() { cancel(); <-done })
		g.request(true)
		synctest.Wait()
		require.True(t, <-calls)
		require.False(t, g.ready.Load())
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		require.True(t, <-calls)
		require.False(t, g.ready.Load(), "a D-Bus reply alone does not mean the headset has applied gain")
		time.Sleep(speakerSettle)
		synctest.Wait()
		require.True(t, g.ready.Load())
		g.request(false)
		require.False(t, g.ready.Load(), "close the gate before asynchronous mute")
		synctest.Wait()
		require.False(t, <-calls)
		g.request(true)
		synctest.Wait()
		require.True(t, <-calls)
		time.Sleep(speakerSettle)
		synctest.Wait()
		require.True(t, g.ready.Load())
	})
}

func TestSpeakerWorkerCoalescedIdleWakeDoesNotStickMuted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := &speakerGate{wake: make(chan struct{}, 1)}
		ctx, cancel := context.WithCancel(context.Background())

		done := make(chan struct{})
		go func() { defer close(done); g.run(ctx, func(context.Context, bool) error { return nil }) }()

		t.Cleanup(func() { cancel(); <-done })
		g.request(true)
		synctest.Wait()
		time.Sleep(speakerSettle)
		synctest.Wait()
		require.True(t, g.ready.Load())
		g.request(false)
		g.request(true)
		synctest.Wait()
		time.Sleep(speakerSettle)
		synctest.Wait()
		require.True(t, g.ready.Load())
	})
}

func TestSpeakerVolumeChangeRemutesIdleAndKeepsListeningGain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		preferred := uint16(10 << 8)
		g := &speakerGate{wake: make(chan struct{}, 1), volumeChanges: make(chan uint16, 16)}
		g.volumeChanged = func(gain uint16, audible bool) { preferred = preferredSpeakerGain(preferred, gain, audible) }
		calls := make(chan uint16, 16)
		ctx, cancel := context.WithCancel(context.Background())

		done := make(chan struct{})
		go func() {
			defer close(done)

			g.run(ctx, func(_ context.Context, on bool) error {
				gain := speakerIdleGain
				if on {
					gain = preferred
				}

				calls <- gain

				return nil
			})
		}()

		t.Cleanup(func() { cancel(); <-done })

		g.volumeChanges <- 2 << 8

		synctest.Wait()
		require.Equal(t, speakerIdleGain, <-calls, "idle button restores quiet reference")

		g.volumeChanges <- 0

		synctest.Wait()
		require.Equal(t, speakerIdleGain, <-calls, "down press also restores the reference")

		g.volumeChanges <- 2 << 8

		synctest.Wait()
		require.Equal(t, speakerIdleGain, <-calls)
		g.request(true)
		synctest.Wait()
		require.Equal(t, uint16(11<<8), <-calls)
		time.Sleep(speakerSettle)
		synctest.Wait()

		g.volumeChanges <- 7 << 8

		synctest.Wait()
		require.Equal(t, uint16(7<<8), <-calls)
		time.Sleep(speakerSettle)
		synctest.Wait()
		g.request(false)
		synctest.Wait()
		require.Equal(t, speakerIdleGain, <-calls)
		g.request(true)
		synctest.Wait()
		require.Equal(t, uint16(7<<8), <-calls, "next burst keeps user's level")
	})
}

func TestSpeakerVolumeToneUsesUpdatedGain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		preferred := uint16(10 << 8)
		g := &speakerGate{wake: make(chan struct{}, 1), volumeChanges: make(chan uint16, 1)}
		g.volumeChanged = func(gain uint16, audible bool) {
			preferred = preferredSpeakerGain(preferred, gain, audible)
		}

		var appliedGain uint16

		ctx, cancel := context.WithCancel(context.Background())

		done := make(chan struct{})
		go func() {
			defer close(done)

			g.run(ctx, func(_ context.Context, audible bool) error {
				appliedGain = speakerIdleGain
				if audible {
					appliedGain = preferred
				}

				return nil
			})
		}()

		t.Cleanup(func() { cancel(); <-done })

		var frame, silence [audiopool.FrameSize]int16

		for _, press := range []struct {
			report uint16
			want   uint16
		}{{2 << 8, 11 << 8}, {0, 10 << 8}} {
			g.volumeChanges <- press.report

			synctest.Wait()
			g.process(frame[:])
			require.Equal(t, silence, frame, "tone must wait for gain to settle")
			synctest.Wait()
			require.Equal(t, press.want, appliedGain)
			time.Sleep(speakerSettle)
			synctest.Wait()
			g.process(frame[:])
			require.Equal(t, speakerVolumeTone[:audiopool.FrameSize], frame[:])

			for range speakerTailFrames + len(speakerVolumeTone)/audiopool.FrameSize {
				clear(frame[:])
				g.process(frame[:])
			}

			synctest.Wait()
			require.Equal(t, silence, frame)
			require.Equal(t, speakerIdleGain, appliedGain)
		}
	})
}

func TestBluetoothSpeakerRejectsUnusablePCM(t *testing.T) {
	const (
		address  = "41:42:86:99:1D:61"
		selected = dbus.ObjectPath("/org/bluez/hci0/dev_41_42_86_99_1D_61")
		other    = dbus.ObjectPath("/org/bluez/hci0/dev_00_11_22_33_44_55")
	)
	for _, tc := range []struct {
		name, mode, transport string
		device                dbus.ObjectPath
		want                  string
	}{
		{"another headset", "sink", "HFP-AG", other, "selected Bluetooth speaker PCM unavailable"},
		{"microphone", "source", "HFP-AG", selected, "selected Bluetooth speaker PCM unavailable"},
		{"music profile", "sink", "A2DP-source", selected, "selected Bluetooth speaker PCM unavailable"},
		{"malformed volume", "sink", "HFP-AG", selected, "bluetooth speaker volume unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bus := dbustest.Start(t, "org.bluealsa")
			require.NoError(t, bus.ExportMethodTable(map[string]any{
				"GetManagedObjects": func() (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, *dbus.Error) {
					return map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
						"/org/bluealsa/pcm": {"org.bluealsa.PCM1": {
							"Mode": dbus.MakeVariant(tc.mode), "Transport": dbus.MakeVariant(tc.transport),
							"Device": dbus.MakeVariant(tc.device), "Volume": dbus.MakeVariant("invalid"),
						}},
					}, nil
				},
			}, "/org/bluealsa", "org.freedesktop.DBus.ObjectManager"))

			speaker, err := openBluetoothSpeaker("bluealsa:PROFILE=sco,DEV=" + address)
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, speaker)
		})
	}
}

func TestSpeakerStreamQueuesValidVolumeAndIgnoresClosedStream(t *testing.T) {
	gate := &speakerGate{volumeChanges: make(chan uint16, 1)}
	speaker := &bluetoothSpeaker{gate: gate, done: make(chan struct{})}
	stream := &speakerStream{speaker: speaker}

	for _, gain := range []int{-1, 16} {
		stream.SetBluetoothVolume(gain)
		require.Empty(t, gate.volumeChanges)
	}

	stream.SetBluetoothVolume(15)
	stream.SetBluetoothVolume(7)
	require.Len(t, gate.volumeChanges, 1)
	require.Equal(t, uint16(15<<8), <-gate.volumeChanges)

	stream.SetBluetoothVolume(0)
	require.Len(t, gate.volumeChanges, 1)
	require.Zero(t, <-gate.volumeChanges)

	close(speaker.done)
	stream.SetBluetoothVolume(7)
	require.Empty(t, gate.volumeChanges)
}

func TestBluetoothSpeakerMutesOnOpenAndRestoresSavedGainOnClose(t *testing.T) {
	bus := dbustest.Start(t, "org.bluealsa")

	const (
		deviceName = "bluealsa:DEV=01:02:03:04:05:06,PROFILE=sco"
		selected   = dbus.ObjectPath("/org/bluez/hci0/dev_01_02_03_04_05_06")
		pcm        = dbus.ObjectPath("/org/bluealsa/hci0/dev_01_02_03_04_05_06/hfpsco/sink")
		gain       = uint16(10 << 8)
	)

	objects := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		pcm: {"org.bluealsa.PCM1": {
			"Device": dbus.MakeVariant(selected), "Mode": dbus.MakeVariant("sink"),
			"Transport": dbus.MakeVariant("HFP-AG"), "Volume": dbus.MakeVariant(gain),
		}},
	}

	require.NoError(t, bus.ExportMethodTable(map[string]any{
		"GetManagedObjects": func() (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, *dbus.Error) {
			return objects, nil
		},
	}, "/org/bluealsa", "org.freedesktop.DBus.ObjectManager"))

	writes := make(chan uint16, 3)

	require.NoError(t, bus.ExportMethodTable(map[string]any{
		"Set": func(iface, prop string, value dbus.Variant) *dbus.Error {
			volume, ok := value.Value().(uint16)
			if !ok || iface != "org.bluealsa.PCM1" || prop != "Volume" {
				return dbus.NewError("org.freedesktop.DBus.Error.InvalidArgs", nil)
			}

			select {
			case writes <- volume:
				return nil
			default:
				return dbus.NewError("org.freedesktop.DBus.Error.Failed", nil)
			}
		},
	}, pcm, "org.freedesktop.DBus.Properties"))

	store := filepath.Join(t.TempDir(), "volume.json")
	speaker, err := openBluetoothSpeakerWithVolumeStore(deviceName, store)
	require.NoError(t, err)
	t.Cleanup(speaker.close)
	require.Len(t, writes, 1)
	require.Equal(t, speakerIdleGain, <-writes)

	speaker.close()
	speaker.close()
	require.Len(t, writes, 1)
	require.Equal(t, gain, <-writes)
	require.FileExists(t, store)
}
