package control

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	evdev "github.com/gvalkov/golang-evdev"
	"github.com/rs/zerolog"
	"golang.org/x/sys/unix"
)

// fakeEvdev drives NanoPTTSource through its readOne/closeDev seams. Reads
// return queued events, then block until Close unblocks them with an error
// — mirroring a real evdev fd, where a blocked read(2) only returns once
// the file is closed.
type fakeEvdev struct {
	mu       sync.Mutex
	events   []*evdev.InputEvent
	closed   chan struct{}
	once     sync.Once
	reads    atomic.Int64
	closes   atomic.Int64
	readErr  error // when set, every read fails with this error
	blockErr error // error returned when Close unblocks a pending read
}

func newFakeEvdev(events ...*evdev.InputEvent) *fakeEvdev {
	return &fakeEvdev{
		events:   events,
		closed:   make(chan struct{}),
		blockErr: errors.New("file already closed"),
	}
}

func (f *fakeEvdev) readOne() (*evdev.InputEvent, error) {
	f.reads.Add(1)

	if f.readErr != nil {
		return nil, f.readErr
	}

	f.mu.Lock()
	if len(f.events) > 0 {
		ev := f.events[0]
		f.events = f.events[1:]
		f.mu.Unlock()

		return ev, nil
	}
	f.mu.Unlock()

	<-f.closed

	return nil, f.blockErr
}

func (f *fakeEvdev) close() error {
	f.closes.Add(1)
	f.once.Do(func() { close(f.closed) })

	return nil
}

func newTestNanoPTT(f *fakeEvdev, pttKey string) *NanoPTTSource {
	return &NanoPTTSource{
		log:      zerolog.Nop(),
		pttKey:   pttKey,
		readOne:  f.readOne,
		closeDev: f.close,
	}
}

func keyEvent(code uint16, value int32) *evdev.InputEvent {
	return &evdev.InputEvent{Type: evdev.EV_KEY, Code: code, Value: value}
}

// TestNanoPTTSource_EmitsToggleOnPress pins the existing key handling:
// a press (value 1) of the configured key emits PTTToggle; the release
// (value 0) emits nothing.
func TestNanoPTTSource_EmitsToggleOnPress(t *testing.T) {
	f := newFakeEvdev(keyEvent(42, 1), keyEvent(42, 0))
	s := newTestNanoPTT(f, "42")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch := s.Events(ctx)

	select {
	case ev := <-ch:
		if ev != PTTToggle {
			t.Errorf("got event %v, want PTTToggle", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("no PTTToggle emitted for key press")
	}

	// The release must not emit; the channel stays quiet until cancel.
	select {
	case ev, ok := <-ch:
		if ok {
			t.Errorf("unexpected event %v after key release", ev)
		}
	case <-time.After(50 * time.Millisecond):
	}
}

// TestNanoPTTSource_IgnoresOtherKeys pins the key filter: presses of a
// non-matching code emit nothing, and "any" matches every code.
func TestNanoPTTSource_IgnoresOtherKeys(t *testing.T) {
	f := newFakeEvdev(keyEvent(7, 1))
	s := newTestNanoPTT(f, "42")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch := s.Events(ctx)

	select {
	case ev, ok := <-ch:
		if ok {
			t.Errorf("unexpected event %v for non-matching key", ev)
		}
	case <-time.After(50 * time.Millisecond):
	}

	fAny := newFakeEvdev(keyEvent(7, 1))
	sAny := newTestNanoPTT(fAny, "any")

	chAny := sAny.Events(ctx)

	select {
	case ev := <-chAny:
		if ev != PTTToggle {
			t.Errorf("got event %v, want PTTToggle for pttKey=any", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("pttKey=any did not match key press")
	}
}

// TestNanoPTTSource_CancelClosesDeviceAndChannel pins the leak fix: the
// read goroutine blocks in read(2) between key events, so cancellation
// must close the device (unblocking the read) and the event channel must
// close — otherwise every disable/enable cycle leaks a goroutine and an
// open evdev fd.
func TestNanoPTTSource_CancelClosesDeviceAndChannel(t *testing.T) {
	f := newFakeEvdev() // no events: first read blocks immediately
	s := newTestNanoPTT(f, "any")

	ctx, cancel := context.WithCancel(context.Background())
	ch := s.Events(ctx)

	// Let the goroutine reach the blocking read.
	time.Sleep(20 * time.Millisecond)

	cancel()

	select {
	case _, ok := <-ch:
		if ok {
			t.Error("expected channel close, got an event")
		}
	case <-time.After(time.Second):
		t.Fatal("event channel did not close after cancel; blocked read was never unblocked")
	}

	if f.closes.Load() == 0 {
		t.Error("device was not closed on cancel (fd leak)")
	}
}

// TestNanoPTTSource_TerminalOnPersistentReadError pins the busy-spin fix:
// a permanently failing device (e.g. dongle unplugged, read returns
// ENODEV instantly forever) must terminate the source after a bounded
// number of attempts instead of spinning the goroutine at 100% CPU.
func TestNanoPTTSource_TerminalOnPersistentReadError(t *testing.T) {
	f := newFakeEvdev()
	f.readErr = errors.New("no such device")
	s := newTestNanoPTT(f, "any")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	ch := s.Events(ctx)

	select {
	case _, ok := <-ch:
		if ok {
			t.Error("expected channel close, got an event")
		}
	case <-time.After(time.Second):
		t.Fatal("source did not terminate on persistent read errors")
	}

	if got := f.reads.Load(); got > 10 {
		t.Errorf("read attempted %d times before terminating; want a small bounded count", got)
	}
}

// ─── A real device file ──────────────────────────────────────────────────────

// newFIFOButton returns a button whose device file is a FIFO, in the mode in which
// evdev.Open leaves the file, and the end that plays the device.
func newFIFOButton(t *testing.T) (button *evdev.InputDevice, device *os.File) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "event0")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	device, err := os.OpenFile(path, os.O_RDWR, 0) // O_RDWR does not wait for the reader
	if err != nil {
		t.Fatalf("open the device's end: %v", err)
	}

	// Also ends a read that a cancel did not end.
	t.Cleanup(func() { _ = device.Close() })

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open the button's end: %v", err)
	}

	t.Cleanup(func() { _ = file.Close() })

	_ = file.Fd() // evdev.Open calls it for its ioctls

	return &evdev.InputDevice{Fn: path, File: file}, device
}

// sendKey writes one key event the way the kernel does.
func sendKey(t *testing.T, device *os.File, code uint16, value int32) {
	t.Helper()

	var buf bytes.Buffer
	if err := binary.Write(&buf, binary.LittleEndian, keyEvent(code, value)); err != nil {
		t.Fatalf("encode the event: %v", err)
	}

	if _, err := device.Write(buf.Bytes()); err != nil {
		t.Fatalf("send the event: %v", err)
	}
}

// waitForParkedRead returns once a goroutine waits for the next event of a real device.
func waitForParkedRead(t *testing.T) {
	t.Helper()

	stacks := make([]byte, 1<<20)

	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		all := string(stacks[:runtime.Stack(stacks, true)])
		for g := range strings.SplitSeq(all, "\n\n") {
			state, _, _ := strings.Cut(g, "\n")
			waits := strings.Contains(state, "[IO wait") || strings.Contains(state, "[syscall")

			if waits && strings.Contains(g, "(*InputDevice).ReadOne(") {
				return
			}
		}
	}

	t.Fatal("no goroutine waits in ReadOne")
}

// requireNoMoreEvents fails unless ch closes soon, without another event.
func requireNoMoreEvents(t *testing.T, ch <-chan PTTEvent) {
	t.Helper()

	select {
	case ev, ok := <-ch:
		if ok {
			t.Fatalf("got event %v, want the channel closed", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("the channel did not close within 1 s")
	}
}

const (
	nanoPTTReadFailed = "comms: PTT device read failed repeatedly; stopping event source"
	nanoPTTBlocks     = "comms: a stop may not end the wait for the PTT device"
)

func TestNanoPTTSource_RealFile(t *testing.T) {
	// start sends one press, so that the source is known to read.
	start := func(t *testing.T, button *evdev.InputDevice, device *os.File) (<-chan PTTEvent, func(), *bytes.Buffer) {
		t.Helper()

		var logs bytes.Buffer

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		ch := NewNanoPTTSource(button, "42", zerolog.New(&logs).Level(zerolog.InfoLevel)).Events(ctx)

		waitForParkedRead(t)
		sendKey(t, device, 42, 1)
		sendKey(t, device, 42, 0)

		select {
		case ev, ok := <-ch:
			if !ok || ev != PTTToggle {
				t.Fatalf("got event %v (open: %v), want PTTToggle", ev, ok)
			}
		case <-time.After(time.Second):
			t.Fatal("no event for the press")
		}

		waitForParkedRead(t)

		return ch, cancel, &logs
	}

	t.Run("cancel ends a waiting read", func(t *testing.T) {
		button, device := newFIFOButton(t)
		ch, cancel, logs := start(t, button, device)

		cancel()
		requireNoMoreEvents(t, ch)

		if err := button.File.Close(); !errors.Is(err, os.ErrClosed) {
			t.Errorf("closing the device again: %v, want it closed already", err)
		}

		if logs.Len() != 0 {
			t.Errorf("a stop was logged: %s", logs)
		}
	})

	t.Run("device goes away", func(t *testing.T) {
		button, device := newFIFOButton(t)
		ch, _, logs := start(t, button, device)

		if err := device.Close(); err != nil {
			t.Fatal(err)
		}

		requireNoMoreEvents(t, ch)

		want := `{"level":"error","error":"evdev read: EOF","message":"` + nanoPTTReadFailed + `"}` + "\n"
		if logs.String() != want {
			t.Errorf("logged %s, want %s", logs, want)
		}
	})

	t.Run("mode cannot be changed", func(t *testing.T) {
		button, _ := newFIFOButton(t)
		if err := button.File.Close(); err != nil {
			t.Fatal(err)
		}

		var logs bytes.Buffer

		requireNoMoreEvents(t, NewNanoPTTSource(button, "42", zerolog.New(&logs)).Events(t.Context()))

		if !strings.Contains(logs.String(), `"level":"warn","error":"bad file descriptor","message":"`+nanoPTTBlocks+`"`) ||
			!strings.Contains(logs.String(), nanoPTTReadFailed) {
			t.Errorf("logged %s, want a warning and the failed read", &logs)
		}
	})
}
