package control

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	hid "github.com/sstallion/go-hid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeHIDHandle stands in for an open device of HIDAPI. It gives its answers one after
// the other and is silent once they are used up.
type fakeHIDHandle struct {
	mu       sync.Mutex // protects the fields below
	answers  []hidAnswer
	timeouts []time.Duration // the timeout of every read
	calls    []string        // what ended the device, in order
	reading  bool
	closed   bool
	closeErr error
	state    hidAnswer // to GetInputReport
	asked    [][]byte  // what GetInputReport was called with
}

// hidAnswer is what a read returns when it has waited for that long. The wait can span
// several reads.
type hidAnswer struct {
	after  time.Duration
	report []byte
	err    error
}

func (f *fakeHIDHandle) ReadWithTimeout(p []byte, timeout time.Duration) (int, error) {
	answer, wait := f.enter(timeout)

	time.Sleep(wait)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.reading = false
	f.requireHIDMu(false, "a read")

	if f.closed {
		f.calls = append(f.calls, "the handle was freed under a read")
	}

	return copy(p, answer.report), answer.err
}

func (f *fakeHIDHandle) GetInputReport(p []byte) (int, error) {
	f.mu.Lock()
	f.asked = append(f.asked, bytes.Clone(p))
	f.reading = true
	f.mu.Unlock()

	time.Sleep(f.state.after)

	f.mu.Lock()
	defer f.mu.Unlock()

	f.reading = false

	if f.closed {
		f.calls = append(f.calls, "the handle was freed under a request")
	}

	return copy(p, f.state.report), f.state.err
}

// enter returns the answer of this read and how long it takes.
func (f *fakeHIDHandle) enter(timeout time.Duration) (hidAnswer, time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.timeouts = append(f.timeouts, timeout)
	f.reading = true

	if f.closed {
		f.calls = append(f.calls, "read of a freed handle")
	}

	if len(f.answers) == 0 {
		return hidAnswer{err: hid.ErrTimeout}, timeout
	}

	if next := &f.answers[0]; next.after > timeout {
		next.after -= timeout

		return hidAnswer{err: hid.ErrTimeout}, timeout
	}

	answer := f.answers[0]
	f.answers = f.answers[1:]

	return answer, answer.after
}

func (f *fakeHIDHandle) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	call := "hid_close"
	if f.reading {
		call = "hid_close during a read"
	}

	f.calls = append(f.calls, call)
	f.closed = true
	f.requireHIDMu(true, call)

	return f.closeErr
}

func (f *fakeHIDHandle) exit() error {
	return f.call("hid_exit", errors.New("hid_exit failed")) // which nobody hears about
}

// call notes a call that has to run with hidMu, and returns err.
func (f *fakeHIDHandle) call(name string, err error) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls = append(f.calls, name)
	f.requireHIDMu(true, name)

	return err
}

// requireHIDMu notes when call runs without hidMu, or with it although it must not. The
// caller holds f.mu.
func (f *fakeHIDHandle) requireHIDMu(held bool, call string) {
	free := hidMu.TryLock()
	if free {
		hidMu.Unlock()
	}

	if free == held {
		f.calls = append(f.calls, fmt.Sprintf("%s with hidMu held: %t", call, !free))
	}
}

func (f *fakeHIDHandle) takeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()

	calls := f.calls
	f.calls = nil

	return calls
}

func (f *fakeHIDHandle) takeTimeouts() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()

	timeouts := f.timeouts
	f.timeouts = nil

	return timeouts
}

// hidRead is how a read of a device ended.
type hidRead struct {
	report []byte
	err    error
	took   time.Duration
}

// readHID reads one report from dev in the background.
func readHID(dev HIDDevice) <-chan hidRead {
	done := make(chan hidRead, 1)

	go func() {
		start := time.Now()
		buf := make([]byte, OpenVLMReportSize)

		n, err := dev.Read(buf)
		done <- hidRead{report: buf[:n], err: err, took: time.Since(start)}
	}()

	return done
}

// ends is what must happen to a device, once and in this order.
var ends = []string{"hid_close", "hid_exit"} //nolint:gochecknoglobals // a constant list

const hidStep = 200 * time.Millisecond

func TestHIDDevice_Read(t *testing.T) {
	report := []byte{0, 1, 4, 0, 0}
	unplugged := errors.New("hid_read_timeout: unexpected poll error (device disconnected)")

	tests := map[string]struct {
		answers  []hidAnswer
		want     hidRead
		timeouts int // reads of the handle
	}{
		"data at once":           {[]hidAnswer{{report: report}}, hidRead{report: report}, 1},
		"data in the first step": {[]hidAnswer{{after: hidStep, report: report}}, hidRead{report: report, took: hidStep}, 1},
		"data after several timeouts": {
			[]hidAnswer{{after: 700 * time.Millisecond, report: report}},
			hidRead{report: report, took: 700 * time.Millisecond}, 4,
		},
		"short report":         {[]hidAnswer{{report: report[:2]}}, hidRead{report: report[:2]}, 1},
		"device error at once": {[]hidAnswer{{err: unplugged}}, hidRead{err: unplugged}, 1},
		"device error after several timeouts": {
			[]hidAnswer{{after: 500 * time.Millisecond, err: unplugged}, {report: report}},
			hidRead{err: unplugged, took: 500 * time.Millisecond}, 3,
		},
		"a signal ends a step early": {
			[]hidAnswer{{after: 50 * time.Millisecond, err: errors.New("Interrupted system call")}, {report: report}},
			hidRead{report: report, took: 50 * time.Millisecond}, 2,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				handle := &fakeHIDHandle{answers: tc.answers}
				got := <-readHID(newHIDDevice(handle, handle.exit))

				assert.Equal(t, tc.want.took, got.took)

				if tc.want.err != nil {
					require.ErrorIs(t, got.err, tc.want.err)
					assert.EqualError(t, got.err, "hid read: "+tc.want.err.Error())
					assert.Empty(t, got.report)
				} else {
					require.NoError(t, got.err)
					assert.Equal(t, tc.want.report, got.report)
				}

				timeouts := handle.takeTimeouts()
				assert.Len(t, timeouts, tc.timeouts)

				for _, timeout := range timeouts {
					assert.Equal(t, hidStep, timeout)
				}

				assert.Empty(t, handle.takeCalls())
			})
		})
	}
}

func TestHIDDevice_InputReport(t *testing.T) {
	report := []byte{0, 1, 4, 0, 0}

	// ask requests the state of dev in the background.
	ask := func(dev *hidDeviceWrapper) <-chan hidRead {
		done := make(chan hidRead, 1)

		go func() {
			start := time.Now()
			buf := make([]byte, OpenVLMReportSize)

			n, err := dev.InputReport(buf)
			done <- hidRead{report: buf[:n], err: err, took: time.Since(start)}
		}()

		return done
	}

	t.Run("answer", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handle := &fakeHIDHandle{state: hidAnswer{after: time.Second, report: report}}

			assert.Equal(t, hidRead{report: report, took: time.Second}, <-ask(newHIDDevice(handle, handle.exit)))
			assert.Equal(t, [][]byte{make([]byte, OpenVLMReportSize)}, handle.asked, "report ID 0")
		})
	})

	t.Run("device error", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			stalled := errors.New("ioctl (GINPUT): Broken pipe")
			handle := &fakeHIDHandle{state: hidAnswer{report: report, err: stalled}}

			got := <-ask(newHIDDevice(handle, handle.exit))
			require.ErrorIs(t, got.err, stalled)
			assert.EqualError(t, got.err, "hid input report: "+stalled.Error())
			assert.Empty(t, got.report)
		})
	})

	t.Run("closed meanwhile", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handle := &fakeHIDHandle{state: hidAnswer{after: 5 * time.Second, report: report}}
			dev := newHIDDevice(handle, handle.exit)
			answer := ask(dev)

			time.Sleep(time.Second)

			start := time.Now()

			require.NoError(t, dev.Close())
			assert.Equal(t, 4*time.Second, time.Since(start))
			assert.Equal(t, ends, handle.takeCalls())
			require.NoError(t, (<-answer).err)
		})
	})

	t.Run("closed before", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handle := &fakeHIDHandle{state: hidAnswer{report: report}}
			dev := newHIDDevice(handle, handle.exit)

			require.NoError(t, dev.Close())
			require.Error(t, (<-ask(dev)).err)
			assert.Empty(t, handle.asked)
		})
	})
}

// requireGuarded fails unless f waits until mu is free.
func requireGuarded(t *testing.T, mu *sync.Mutex, f func()) {
	t.Helper()

	done := make(chan struct{})

	mu.Lock()

	go func() {
		defer close(done)

		f()
	}()

	select {
	case <-done:
		t.Error("it did not wait for the mutex")
	case <-time.After(50 * time.Millisecond):
	}

	mu.Unlock()
	<-done
}

func TestDefaultHIDOpener_Guarded(t *testing.T) {
	requireGuarded(t, &hidMu, func() {
		// No machine has a device with this ID.
		_, err := DefaultHIDOpener(0xFFFF, 0xFFFF, "")
		assert.Error(t, err)
	})
}

// Every init of HIDAPI gets its exit, and both run while hidMu is held.
func TestOpenHID(t *testing.T) {
	broken := errors.New("broken")

	tests := map[string]struct {
		initErr, openErr error
		wantErr          string
		want             []string // the calls until openHID returns
	}{
		"opened":     {want: []string{"hid_init", "hid_open"}},
		"init fails": {initErr: broken, wantErr: "hid.Init: broken", want: []string{"hid_init"}},
		"open fails": {openErr: broken, wantErr: "broken", want: []string{"hid_init", "hid_open", "hid_exit"}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			handle := &fakeHIDHandle{}

			dev, err := openHID(
				func() error { return handle.call("hid_init", tc.initErr) },
				func() (hidHandle, error) { return handle, handle.call("hid_open", tc.openErr) },
				handle.exit,
			)
			assert.Equal(t, tc.want, handle.takeCalls())

			if tc.wantErr != "" {
				require.ErrorIs(t, err, broken)
				require.EqualError(t, err, tc.wantErr)
				assert.Nil(t, dev)

				return
			}

			require.NoError(t, err)
			require.NoError(t, dev.Close())
			assert.Equal(t, ends, handle.takeCalls())
		})
	}
}

// HIDAPI keeps the text of its last error until hid_exit.
func TestDefaultHIDOpener_FailedOpen(t *testing.T) {
	noError := hid.Error()

	// No machine has a device with this ID.
	dev, err := DefaultHIDOpener(0xFFFF, 0xFFFF, "17")
	require.ErrorContains(t, err, `hid.Open VID=0xFFFF PID=0xFFFF serial="17": `)
	assert.Nil(t, dev)
	assert.Equal(t, noError, hid.Error(), "hid_exit was not called")
}

func TestDetectedALSACard_Guarded(t *testing.T) {
	t.Setenv("ALSA_CARD", "") // puts the old value back after the test

	requireGuarded(t, &detectedALSACard.mu, func() { assert.NoError(t, setDetectedALSACard("3")) })
	requireGuarded(t, &detectedALSACard.mu, ForgetDetectedALSACard)
	assert.Empty(t, os.Getenv("ALSA_CARD"))
}

func TestHIDDevice_Close(t *testing.T) {
	// requireClosed fails unless a read of dev returns an error at once and does not
	// reach the handle.
	requireClosed := func(t *testing.T, dev HIDDevice, handle *fakeHIDHandle) {
		t.Helper()
		handle.takeTimeouts()

		got := <-readHID(dev)
		require.Error(t, got.err)
		require.NotErrorIs(t, got.err, hid.ErrTimeout)
		assert.Empty(t, got.report)
		assert.Zero(t, got.took)
		assert.Empty(t, handle.takeTimeouts())
		assert.Empty(t, handle.takeCalls())
	}

	t.Run("during a read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handle := &fakeHIDHandle{}
			dev := newHIDDevice(handle, handle.exit)
			read := readHID(dev)

			time.Sleep(2*hidStep + 50*time.Millisecond)

			start := time.Now()

			require.NoError(t, dev.Close())
			assert.Equal(t, hidStep-50*time.Millisecond, time.Since(start), "the rest of the step")
			assert.Equal(t, ends, handle.takeCalls())

			got := <-read
			require.Error(t, got.err)
			require.NotErrorIs(t, got.err, hid.ErrTimeout)
			assert.Equal(t, 3*hidStep, got.took)

			requireClosed(t, dev, handle)
		})
	})

	t.Run("without a read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handle := &fakeHIDHandle{answers: []hidAnswer{{report: []byte{1}}, {report: []byte{2}}}}
			dev := newHIDDevice(handle, handle.exit)

			require.NoError(t, (<-readHID(dev)).err)

			start := time.Now()

			require.NoError(t, dev.Close())
			assert.Zero(t, time.Since(start))
			assert.Equal(t, ends, handle.takeCalls())
			requireClosed(t, dev, handle) // although there is a report
		})
	})

	t.Run("twice", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handle := &fakeHIDHandle{}
			dev := newHIDDevice(handle, handle.exit)

			require.NoError(t, dev.Close())
			require.NoError(t, dev.Close())
			assert.Equal(t, ends, handle.takeCalls())
		})
	})

	t.Run("twice at the same time during a read", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handle := &fakeHIDHandle{}
			dev := newHIDDevice(handle, handle.exit)
			read := readHID(dev)

			synctest.Wait()

			var closes sync.WaitGroup
			for range 2 {
				closes.Go(func() {
					assert.NoError(t, dev.Close())

					handle.mu.Lock()
					defer handle.mu.Unlock()

					assert.True(t, handle.closed, "Close returned before the device was closed")
				})
			}

			closes.Wait()
			assert.Equal(t, ends, handle.takeCalls())
			require.Error(t, (<-read).err)
		})
	})

	t.Run("fails", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			handle := &fakeHIDHandle{closeErr: errors.New("close failed")}
			dev := newHIDDevice(handle, handle.exit)

			require.ErrorIs(t, dev.Close(), handle.closeErr)
			assert.Equal(t, ends, handle.takeCalls())
			requireClosed(t, dev, handle)
		})
	})
}

// The two sources that read the OpenVLM, on the device that DefaultHIDOpener returns.
func TestHIDSources_RealDevice(t *testing.T) {
	never := func() bool { return false }

	sources := map[string]struct {
		build      func(open HIDOpener, log zerolog.Logger) EventSource
		readFailed string
	}{
		"openvlm": {NewOpenVLMSourceWithOpener, "OpenVLM: HID read error; stopping"},
		"roip": {
			func(open HIDOpener, log zerolog.Logger) EventSource {
				return NewROIPSourceWithOpener(open, OpenVLMGPIO3Mask, never, never, log)
			},
			"ROIP: HID read error; stopping",
		},
	}
	for name, source := range sources {
		// start returns once the source has reported the press at 300 ms and waits again.
		start := func(t *testing.T, handle *fakeHIDHandle) (<-chan PTTEvent, func(), *bytes.Buffer) {
			t.Helper()

			var logs bytes.Buffer

			ctx, cancel := context.WithCancel(t.Context())
			src := source.build(func(uint16, uint16, string) (HIDDevice, error) {
				return newHIDDevice(handle, handle.exit), nil
			}, zerolog.New(&logs).Level(zerolog.WarnLevel))
			began := time.Now()
			ch := src.Events(ctx)

			assert.Equal(t, PTTDown, <-ch)
			assert.Equal(t, 300*time.Millisecond, time.Since(began))

			return ch, cancel, &logs
		}
		press := hidAnswer{after: 300 * time.Millisecond, report: makeOpenVLMReport(true)}

		t.Run(name+"/cancel", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				handle := &fakeHIDHandle{answers: []hidAnswer{press}}
				ch, cancel, logs := start(t, handle)

				time.Sleep(time.Minute + 50*time.Millisecond) // the silence is not an error

				began := time.Now()

				cancel()

				_, ok := <-ch
				assert.False(t, ok)
				assert.Equal(t, 150*time.Millisecond, time.Since(began))
				assert.Equal(t, ends, handle.takeCalls())
				assert.Empty(t, logs.String())
			})
		})

		t.Run(name+"/unplugged", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				handle := &fakeHIDHandle{answers: []hidAnswer{press, {after: time.Second, err: errors.New("gone")}}}

				ch, cancel, logs := start(t, handle)
				defer cancel()

				began := time.Now()

				_, ok := <-ch
				assert.False(t, ok)
				assert.Equal(t, time.Second, time.Since(began))
				assert.Equal(t, ends, handle.takeCalls())
				assert.JSONEq(t, `{"level":"error","error":"hid read: gone","message":"`+source.readFailed+`"}`, logs.String())
			})
		})
	}
}
