package control

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"

	"github.com/openmanet/openmanetd/internal/comms/device"
)

// ─── mockHIDDevice ────────────────────────────────────────────────────────────

// mockHIDDevice satisfies HIDDevice. Each call to Read returns the next queued
// report; when the queue is empty it blocks until Close is called.
type mockHIDDevice struct {
	reports    chan []byte
	closed     chan struct{}
	closeErr   error
	closeCalls int
}

func newMockHIDDevice() *mockHIDDevice {
	return &mockHIDDevice{
		reports: make(chan []byte, 16),
		closed:  make(chan struct{}),
	}
}

func (m *mockHIDDevice) queueReport(report []byte) {
	m.reports <- report
}

func (m *mockHIDDevice) Close() error {
	m.closeCalls++

	select {
	case <-m.closed:
	default:
		close(m.closed)
	}

	return m.closeErr
}

func (m *mockHIDDevice) Read(b []byte) (int, error) {
	select {
	case report := <-m.reports:
		n := copy(b, report)

		return n, nil
	case <-m.closed:
		return 0, errors.New("device closed")
	}
}

// ─── errHIDDevice ─────────────────────────────────────────────────────────────

type errHIDDevice struct{}

func (e *errHIDDevice) Read(_ []byte) (int, error) { return 0, errors.New("read error") }
func (e *errHIDDevice) Close() error               { return nil }

// ─── helpers ──────────────────────────────────────────────────────────────────

// makeOpenVLMReport builds a 5-byte OpenVLM report [ReportID, IR0, IR1, IR2, IR3].
// gpio3High sets or clears bit 2 of IR1.
func makeOpenVLMReport(gpio3High bool) []byte {
	return makeOpenVLMReportFull(0x00, gpio3High)
}

// makeOpenVLMReportFull builds a 5-byte OpenVLM report with a caller-supplied
// IR0 byte (volume up = bit 0, volume down = bit 1) and a GPIO3 bit in IR1.
func makeOpenVLMReportFull(ir0 byte, gpio3High bool) []byte {
	ir1 := byte(0x00)
	if gpio3High {
		ir1 |= OpenVLMGPIO3Mask
	}

	return []byte{0x00, ir0, ir1, 0x00, 0x00}
}

func collectAuxEvents(ch <-chan AuxEvent, timeout time.Duration) []AuxEvent {
	var events []AuxEvent

	deadline := time.After(timeout)

	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return events
			}

			events = append(events, ev)
		case <-deadline:
			return events
		}
	}
}

func collectPTTEvents(ch <-chan PTTEvent, timeout time.Duration) []PTTEvent {
	var events []PTTEvent

	deadline := time.After(timeout)

	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return events
			}

			events = append(events, ev)
		case <-deadline:
			return events
		}
	}
}

func openerReturning(dev HIDDevice) HIDOpener {
	return func(_, _ uint16, _ string) (HIDDevice, error) {
		return dev, nil
	}
}

func openerFailing(err error) HIDOpener {
	return func(_, _ uint16, _ string) (HIDDevice, error) {
		return nil, err
	}
}

// ─── Tests ────────────────────────────────────────────────────────────────────

func TestOpenVLMSource_OpenerError_ClosesChannelImmediately(t *testing.T) {
	src := NewOpenVLMSourceWithOpener(openerFailing(errors.New("no device")), zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	ch := src.Events(ctx)

	select {
	case _, ok := <-ch:
		if ok {
			t.Error("expected channel to be closed; received unexpected event")
		}
	case <-time.After(300 * time.Millisecond):
		t.Error("channel was not closed after opener error")
	}
}

func TestOpenVLMSource_OpenerCalledWithCorrectVIDPID(t *testing.T) {
	type vidpid struct{ vid, pid uint16 }

	resultCh := make(chan vidpid, 1)

	mock := newMockHIDDevice()
	opener := func(vid, pid uint16, _ string) (HIDDevice, error) {
		resultCh <- vidpid{vid, pid}

		return mock, nil
	}

	src := NewOpenVLMSourceWithOpener(opener, zerolog.Nop())

	src.Events(t.Context())

	select {
	case r := <-resultCh:
		if r.vid != OpenVLMVendorID {
			t.Errorf("VendorID: got 0x%04X, want 0x%04X", r.vid, OpenVLMVendorID)
		}

		if r.pid != OpenVLMProductID {
			t.Errorf("ProductID: got 0x%04X, want 0x%04X", r.pid, OpenVLMProductID)
		}
	case <-time.After(500 * time.Millisecond):
		t.Error("opener was not called within timeout")
	}
}

func TestOpenVLMSource_GPIO3_LowReport_NoEvent(t *testing.T) {
	mock := newMockHIDDevice()
	mock.queueReport(makeOpenVLMReport(false))

	src := NewOpenVLMSourceWithOpener(openerReturning(mock), zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	ch := src.Events(ctx)
	events := collectPTTEvents(ch, 200*time.Millisecond)

	if len(events) != 0 {
		t.Errorf("expected no events for unchanged LOW state; got %v", events)
	}
}

func TestOpenVLMSource_GPIO3_HighReport_EmitsPTTDown(t *testing.T) {
	mock := newMockHIDDevice()
	mock.queueReport(makeOpenVLMReport(true))

	src := NewOpenVLMSourceWithOpener(openerReturning(mock), zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	ch := src.Events(ctx)

	select {
	case ev := <-ch:
		if ev != PTTDown {
			t.Errorf("expected PTTDown; got %v", ev)
		}
	case <-time.After(400 * time.Millisecond):
		t.Error("timed out waiting for PTTDown event")
	}
}

func TestOpenVLMSource_HighThenLow_EmitsPTTDownThenPTTUp(t *testing.T) {
	mock := newMockHIDDevice()
	mock.queueReport(makeOpenVLMReport(true))
	mock.queueReport(makeOpenVLMReport(false))

	src := NewOpenVLMSourceWithOpener(openerReturning(mock), zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	ch := src.Events(ctx)
	events := collectPTTEvents(ch, 400*time.Millisecond)

	if len(events) < 2 {
		t.Fatalf("expected 2 events; got %d: %v", len(events), events)
	}

	if events[0] != PTTDown {
		t.Errorf("event[0]: got %v, want PTTDown", events[0])
	}

	if events[1] != PTTUp {
		t.Errorf("event[1]: got %v, want PTTUp", events[1])
	}
}

func TestOpenVLMSource_DuplicateState_NoExtraEvent(t *testing.T) {
	mock := newMockHIDDevice()
	mock.queueReport(makeOpenVLMReport(true))  // HIGH → PTTDown
	mock.queueReport(makeOpenVLMReport(true))  // HIGH again → no event
	mock.queueReport(makeOpenVLMReport(false)) // LOW → PTTUp

	src := NewOpenVLMSourceWithOpener(openerReturning(mock), zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	ch := src.Events(ctx)
	events := collectPTTEvents(ch, 400*time.Millisecond)

	if len(events) != 2 {
		t.Fatalf("expected 2 events (no duplicate); got %d: %v", len(events), events)
	}
}

func TestOpenVLMSource_ContextCancel_ClosesChannel(t *testing.T) {
	mock := newMockHIDDevice() // empty queue — will block

	src := NewOpenVLMSourceWithOpener(openerReturning(mock), zerolog.Nop())

	ctx, cancel := context.WithCancel(context.Background())
	ch := src.Events(ctx)

	cancel()

	// Give the goroutine time to observe the cancellation.
	select {
	case _, ok := <-ch:
		if ok {
			t.Error("expected channel to be closed after context cancel")
		}
	case <-time.After(500 * time.Millisecond):
		t.Error("channel not closed after context cancel")
	}
}

func TestOpenVLMSource_ReadError_ClosesChannel(t *testing.T) {
	errDev := &errHIDDevice{}

	src := NewOpenVLMSourceWithOpener(openerReturning(errDev), zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	ch := src.Events(ctx)

	select {
	case _, ok := <-ch:
		if ok {
			t.Error("expected channel to be closed after read error")
		}
	case <-time.After(400 * time.Millisecond):
		t.Error("channel not closed after read error")
	}
}

// ─── Aux event tests (volume up/down) ────────────────────────────────────────

// auxSource is a tiny helper to type-assert an EventSource down to an
// AuxEventSource in tests.
func auxSource(t *testing.T, src EventSource) AuxEventSource {
	t.Helper()

	aux, ok := src.(AuxEventSource)
	if !ok {
		t.Fatalf("EventSource does not implement AuxEventSource: %T", src)
	}

	return aux
}

func TestOpenVLMSource_VolumeUp_PressRelease_EmitsAuxEvents(t *testing.T) {
	mock := newMockHIDDevice()
	mock.queueReport(makeOpenVLMReportFull(0x00, false))             // baseline
	mock.queueReport(makeOpenVLMReportFull(OpenVLMVolUpMask, false)) // press
	mock.queueReport(makeOpenVLMReportFull(0x00, false))             // release

	src := NewOpenVLMSourceWithOpener(openerReturning(mock), zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_ = src.Events(ctx)

	aux := auxSource(t, src).AuxEvents()
	events := collectAuxEvents(aux, 400*time.Millisecond)

	if len(events) < 2 {
		t.Fatalf("expected 2 aux events; got %d: %v", len(events), events)
	}

	if events[0] != VolumeUpPressed {
		t.Errorf("aux[0]: got %v, want VolumeUpPressed", events[0])
	}

	if events[1] != VolumeUpReleased {
		t.Errorf("aux[1]: got %v, want VolumeUpReleased", events[1])
	}
}

func TestOpenVLMSource_VolumeDown_PressRelease_EmitsAuxEvents(t *testing.T) {
	mock := newMockHIDDevice()
	mock.queueReport(makeOpenVLMReportFull(0x00, false))
	mock.queueReport(makeOpenVLMReportFull(OpenVLMVolDnMask, false))
	mock.queueReport(makeOpenVLMReportFull(0x00, false))

	src := NewOpenVLMSourceWithOpener(openerReturning(mock), zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_ = src.Events(ctx)

	aux := auxSource(t, src).AuxEvents()
	events := collectAuxEvents(aux, 400*time.Millisecond)

	if len(events) < 2 {
		t.Fatalf("expected 2 aux events; got %d: %v", len(events), events)
	}

	if events[0] != VolumeDownPressed {
		t.Errorf("aux[0]: got %v, want VolumeDownPressed", events[0])
	}

	if events[1] != VolumeDownReleased {
		t.Errorf("aux[1]: got %v, want VolumeDownReleased", events[1])
	}
}

func TestOpenVLMSource_VolumeUp_DuplicateLevel_NoExtraEvent(t *testing.T) {
	mock := newMockHIDDevice()
	mock.queueReport(makeOpenVLMReportFull(OpenVLMVolUpMask, false)) // press
	mock.queueReport(makeOpenVLMReportFull(OpenVLMVolUpMask, false)) // still pressed → no event
	mock.queueReport(makeOpenVLMReportFull(0x00, false))             // release

	src := NewOpenVLMSourceWithOpener(openerReturning(mock), zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	_ = src.Events(ctx)

	aux := auxSource(t, src).AuxEvents()
	events := collectAuxEvents(aux, 400*time.Millisecond)

	if len(events) != 2 {
		t.Fatalf("expected exactly 2 aux events (no duplicate); got %d: %v", len(events), events)
	}
}

func TestOpenVLMSource_VolumeAndPTT_EmitOnTheirOwnChannels(t *testing.T) {
	mock := newMockHIDDevice()
	// Press VOL+ while GPIO3 is LOW: only an aux event should fire.
	mock.queueReport(makeOpenVLMReportFull(OpenVLMVolUpMask, false))
	// Release VOL+ and assert PTT (GPIO3 HIGH): aux release + PTTDown.
	mock.queueReport(makeOpenVLMReportFull(0x00, true))

	src := NewOpenVLMSourceWithOpener(openerReturning(mock), zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	pttCh := src.Events(ctx)
	auxCh := auxSource(t, src).AuxEvents()

	pttEvents := collectPTTEvents(pttCh, 400*time.Millisecond)
	auxEvents := collectAuxEvents(auxCh, 50*time.Millisecond) // already drained, just to flush

	if len(pttEvents) < 1 || pttEvents[0] != PTTDown {
		t.Errorf("expected PTTDown; got %v", pttEvents)
	}

	wantAux := []AuxEvent{VolumeUpPressed, VolumeUpReleased}

	if len(auxEvents) != len(wantAux) {
		t.Fatalf("expected aux events %v; got %v", wantAux, auxEvents)
	}

	for i, want := range wantAux {
		if auxEvents[i] != want {
			t.Errorf("aux[%d]: got %v, want %v", i, auxEvents[i], want)
		}
	}
}

func TestOpenVLMSource_AuxChannel_ClosedOnContextCancel(t *testing.T) {
	mock := newMockHIDDevice()

	src := NewOpenVLMSourceWithOpener(openerReturning(mock), zerolog.Nop())

	ctx, cancel := context.WithCancel(context.Background())

	_ = src.Events(ctx)

	aux := auxSource(t, src).AuxEvents()

	cancel()

	select {
	case _, ok := <-aux:
		if ok {
			t.Error("expected aux channel to be closed after context cancel")
		}
	case <-time.After(500 * time.Millisecond):
		t.Error("aux channel not closed after context cancel")
	}
}

// ─── Buttons held at the open ─────────────────────────────────────────────────

// statefulHIDDevice is a mockHIDDevice that can also tell the state of its buttons.
type statefulHIDDevice struct {
	*mockHIDDevice

	state    []byte // nil: the request fails
	requests int
	then     func() // runs right after the state was taken
}

func (d *statefulHIDDevice) InputReport(b []byte) (int, error) {
	d.requests++

	if d.state == nil {
		return 0, errors.New("no answer")
	}

	n := copy(b, d.state)

	if d.then != nil {
		d.then()
	}

	return n, nil
}

func TestOpenVLMSource_StartsFromTheStateAtTheOpen(t *testing.T) {
	const (
		up   = OpenVLMVolUpMask
		down = OpenVLMVolDnMask
	)

	report := makeOpenVLMReportFull

	tests := map[string]struct {
		state   []byte
		between []byte // comes after the state was taken and before the first read
		reports [][]byte
		want    []PTTEvent
		wantAux []AuxEvent
		failed  bool // the state could not be used
	}{
		"button held": {
			state:   report(0, true),
			reports: [][]byte{report(up, true), report(0, true), report(0, false), report(0, true)},
			want:    []PTTEvent{PTTUp, PTTDown},
			wantAux: []AuxEvent{VolumeUpPressed, VolumeUpReleased},
		},
		"nothing held": {
			state:   report(0, false),
			reports: [][]byte{report(up, false), report(up, true)},
			want:    []PTTEvent{PTTDown},
			wantAux: []AuxEvent{VolumeUpPressed},
		},
		"volume up held": {
			state:   report(up, false),
			reports: [][]byte{report(up, true), report(0, true), report(up, true)},
			want:    []PTTEvent{PTTDown},
			wantAux: []AuxEvent{VolumeUpReleased, VolumeUpPressed},
		},
		"volume down held": {
			state:   report(down, false),
			reports: [][]byte{report(down, true), report(0, true), report(down, true)},
			want:    []PTTEvent{PTTDown},
			wantAux: []AuxEvent{VolumeDownReleased, VolumeDownPressed},
		},
		"pressed right after the state was taken": {
			state:   report(0, false),
			between: report(0, true),
			want:    []PTTEvent{PTTDown},
		},
		"released right after the state was taken": {
			state:   report(0, true),
			between: report(0, false),
			reports: [][]byte{report(0, true)},
			want:    []PTTEvent{PTTUp, PTTDown},
		},
		"no answer": {
			reports: [][]byte{report(up, true)},
			want:    []PTTEvent{PTTDown},
			wantAux: []AuxEvent{VolumeUpPressed},
			failed:  true,
		},
		"answer without IR1": {
			state:   []byte{0, up},
			reports: [][]byte{report(up, true)},
			want:    []PTTEvent{PTTDown},
			wantAux: []AuxEvent{VolumeUpPressed},
			failed:  true,
		},
		"shortest answer": {
			state:   []byte{0, up, OpenVLMGPIO3Mask},
			reports: [][]byte{report(up, true), report(0, false)},
			want:    []PTTEvent{PTTUp},
			wantAux: []AuxEvent{VolumeUpReleased},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs bytes.Buffer

				dev := &statefulHIDDevice{mockHIDDevice: newMockHIDDevice(), state: tc.state}
				src := NewOpenVLMSourceWithOpener(openerReturning(dev), zerolog.New(&logs).Level(zerolog.DebugLevel))
				dev.then = func() {
					select {
					case <-src.(OpenReporter).Opened(): //nolint:forcetypeassert // checked at compile time
						t.Error("reported as open before the state was taken")
					default:
					}

					if tc.between != nil {
						dev.queueReport(tc.between)
					}
				}

				ctx, cancel := context.WithCancel(t.Context())
				ch := src.Events(ctx)

				synctest.Wait()

				for _, r := range tc.reports {
					dev.queueReport(r)
					synctest.Wait()
				}

				cancel()

				var got []PTTEvent
				for ev := range ch {
					got = append(got, ev)
				}

				var gotAux []AuxEvent
				for ev := range auxSource(t, src).AuxEvents() {
					gotAux = append(gotAux, ev)
				}

				if !slices.Equal(got, tc.want) {
					t.Errorf("button events %v, want %v", got, tc.want)
				}

				if !slices.Equal(gotAux, tc.wantAux) {
					t.Errorf("volume events %v, want %v", gotAux, tc.wantAux)
				}

				if dev.requests != 1 {
					t.Errorf("asked for the state %d times, want once", dev.requests)
				}

				said := false

				for line := range strings.Lines(logs.String()) {
					if strings.Contains(line, "OpenVLM: state of the buttons not known; taking them as released") {
						said = strings.Contains(line, `"level":"debug"`) && strings.Contains(line, `"error":`)
					}
				}

				if said != tc.failed {
					t.Errorf("failed: %t, logged: %s", tc.failed, &logs)
				}
			})
		})
	}
}

// A device that does not answer the request for its state would hold up the stop by up to 5 s.
func TestOpenVLMSource_StopDuringTheOpen(t *testing.T) {
	var logs bytes.Buffer

	ctx, cancel := context.WithCancel(t.Context())
	dev := &statefulHIDDevice{mockHIDDevice: newMockHIDDevice(), state: makeOpenVLMReport(true)}
	src := NewOpenVLMSourceWithOpener(func(uint16, uint16, string) (HIDDevice, error) {
		cancel()

		return dev, nil
	}, zerolog.New(&logs).Level(zerolog.WarnLevel))

	for ev := range src.Events(ctx) {
		t.Errorf("got event %v", ev)
	}

	if dev.requests != 0 {
		t.Errorf("asked for the state %d times", dev.requests)
	}

	select {
	case <-dev.closed:
	default:
		t.Error("the device is still open")
	}

	if logs.Len() != 0 {
		t.Errorf("logged: %s", &logs)
	}
}

// ─── OpenReporter ─────────────────────────────────────────────────────────────

func TestOpenVLM_Opened(t *testing.T) {
	// opened returns the source's channel, and fails when it has none.
	opened := func(t *testing.T, src EventSource) <-chan struct{} {
		t.Helper()

		reporter, ok := src.(OpenReporter)
		if !ok {
			t.Fatalf("%T does not implement OpenReporter", src)
		}

		return reporter.Opened()
	}

	t.Run("opened", func(t *testing.T) {
		release := make(chan struct{})
		src := NewOpenVLMSourceWithOpener(func(_, _ uint16, _ string) (HIDDevice, error) {
			<-release

			return newMockHIDDevice(), nil
		}, zerolog.Nop())

		ctx, cancel := context.WithCancel(context.Background())
		events := src.Events(ctx)

		t.Cleanup(func() {
			cancel()

			for range events {
			}
		})

		select {
		case <-opened(t, src):
			t.Error("Opened was closed before the device was open")
		default:
		}

		close(release)

		select {
		case <-opened(t, src):
		case <-time.After(5 * time.Second):
			t.Error("Opened was not closed after the device was open")
		}
	})

	t.Run("open fails", func(t *testing.T) {
		src := NewOpenVLMSourceWithOpener(openerFailing(errors.New("no device")), zerolog.Nop())

		for range src.Events(context.Background()) {
		}

		select {
		case <-opened(t, src):
			t.Error("Opened was closed although the device could not be opened")
		default:
		}
	})

	t.Run("production constructor", func(t *testing.T) {
		if opened(t, NewOpenVLMSource(zerolog.Nop())) == nil {
			t.Error("Opened is nil, so it would never be closed")
		}
	})
}

// ─── ALSA card detection tests ───────────────────────────────────────────────

func TestDetectAndSetALSACardFromRoot_NoCards(t *testing.T) {
	t.Setenv("ALSA_CARD", "")
	os.Unsetenv("ALSA_CARD") //nolint:errcheck

	tmp := t.TempDir()

	DetectAndSetALSACardFromRoot(tmp, zerolog.Nop())

	if v := os.Getenv("ALSA_CARD"); v != "" {
		t.Errorf("expected ALSA_CARD to remain unset; got %q", v)
	}
}

func TestDetectAndSetALSACardFromRoot_MatchingCard(t *testing.T) {
	os.Unsetenv("ALSA_CARD")                       //nolint:errcheck
	t.Cleanup(func() { os.Unsetenv("ALSA_CARD") }) //nolint:errcheck

	tmp := t.TempDir()
	cardDir := filepath.Join(tmp, "card3")

	if err := os.MkdirAll(cardDir, 0o755); err != nil {
		t.Fatal(err)
	}

	usbidPath := filepath.Join(cardDir, "usbid")

	if err := os.WriteFile(usbidPath, []byte("0D8C:0012\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	DetectAndSetALSACardFromRoot(tmp, zerolog.Nop())

	if v := os.Getenv("ALSA_CARD"); v != "3" {
		t.Errorf("expected ALSA_CARD=3; got %q", v)
	}
}

func TestDetectAndSetALSACardFromRoot_NonMatchingCard(t *testing.T) {
	os.Unsetenv("ALSA_CARD") //nolint:errcheck

	tmp := t.TempDir()
	cardDir := filepath.Join(tmp, "card0")

	if err := os.MkdirAll(cardDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(cardDir, "usbid"), []byte("1234:5678\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	DetectAndSetALSACardFromRoot(tmp, zerolog.Nop())

	if v := os.Getenv("ALSA_CARD"); v != "" {
		t.Errorf("expected ALSA_CARD to remain unset for non-OpenVLM card; got %q", v)
	}
}

func TestDetectAndSetALSACardFromRoot_AlreadySet(t *testing.T) {
	t.Setenv("ALSA_CARD", "7")

	defer os.Unsetenv("ALSA_CARD") //nolint:errcheck

	tmp := t.TempDir()
	cardDir := filepath.Join(tmp, "card0")

	if err := os.MkdirAll(cardDir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(cardDir, "usbid"), []byte("0d8c:013c\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	DetectAndSetALSACardFromRoot(tmp, zerolog.Nop())

	// Should not overwrite the existing value.
	if v := os.Getenv("ALSA_CARD"); v != "7" {
		t.Errorf("expected ALSA_CARD=7 (unchanged); got %q", v)
	}
}

// ─── DetectAndSetALSACardFromSys tests ──────────────────────────────────────

// mkOpenVLMSysFS builds a minimal sysfs tree containing one CM108-family USB
// device located under bus/usb/devices/<name>. The sound child names a
// "card<idx>" so DiscoverCM108 returns ALSACardIdx=idx for the descriptor.
func mkOpenVLMSysFS(name, vendor, product, iface string, alsaCardIdx int) fstest.MapFS {
	fsys := fstest.MapFS{}
	base := "bus/usb/devices/" + name

	fsys[base+"/idVendor"] = &fstest.MapFile{Data: []byte(vendor + "\n")}
	fsys[base+"/idProduct"] = &fstest.MapFile{Data: []byte(product + "\n")}
	fsys[base+"/"+iface+"/sound/card"+strconv.Itoa(alsaCardIdx)+"/id"] =
		&fstest.MapFile{Data: []byte("OpenVLM\n")}

	return fsys
}

func TestDetectAndSetALSACardFromSys_AlreadySet(t *testing.T) {
	t.Setenv("ALSA_CARD", "9")

	fsys := mkOpenVLMSysFS("1-1", "0d8c", "0012", "1-1:1.3", 4)

	if !DetectAndSetALSACardFromSys(fsys, zerolog.Nop()) {
		t.Error("expected true (already-set short-circuit)")
	}

	if v := os.Getenv("ALSA_CARD"); v != "9" {
		t.Errorf("ALSA_CARD = %q, want %q (unchanged)", v, "9")
	}
}

func TestDetectAndSetALSACardFromSys_MatchingCard(t *testing.T) {
	os.Unsetenv("ALSA_CARD")                       //nolint:errcheck
	t.Cleanup(func() { os.Unsetenv("ALSA_CARD") }) //nolint:errcheck

	fsys := mkOpenVLMSysFS("1-1", "0d8c", "0012", "1-1:1.3", 4)

	if !DetectAndSetALSACardFromSys(fsys, zerolog.Nop()) {
		t.Error("expected true after matching card found")
	}

	if v := os.Getenv("ALSA_CARD"); v != "4" {
		t.Errorf("ALSA_CARD = %q, want %q", v, "4")
	}
}

func TestDetectAndSetALSACardFromSys_NoCM108Devices(t *testing.T) {
	os.Unsetenv("ALSA_CARD")                       //nolint:errcheck
	t.Cleanup(func() { os.Unsetenv("ALSA_CARD") }) //nolint:errcheck

	// Empty sysfs — DiscoverCM108 returns no descriptors and the function
	// must report false (caller falls back to FromRoot).
	if DetectAndSetALSACardFromSys(fstest.MapFS{}, zerolog.Nop()) {
		t.Error("expected false on empty sysfs")
	}

	if v := os.Getenv("ALSA_CARD"); v != "" {
		t.Errorf("ALSA_CARD = %q, want unset", v)
	}
}

func TestDetectAndSetALSACardFromSys_NonCM108DeviceSkipped(t *testing.T) {
	os.Unsetenv("ALSA_CARD")                       //nolint:errcheck
	t.Cleanup(func() { os.Unsetenv("ALSA_CARD") }) //nolint:errcheck

	// Vendor matches CM108 family but product ID does not — should be skipped.
	fsys := mkOpenVLMSysFS("1-1", "1d6b", "0002", "1-1:1.0", 1)

	if DetectAndSetALSACardFromSys(fsys, zerolog.Nop()) {
		t.Error("expected false for non-CM108 device")
	}

	if v := os.Getenv("ALSA_CARD"); v != "" {
		t.Errorf("ALSA_CARD = %q, want unset", v)
	}
}

func TestDetectAndSetALSACardFromSys_DeviceWithoutALSACard(t *testing.T) {
	os.Unsetenv("ALSA_CARD")                       //nolint:errcheck
	t.Cleanup(func() { os.Unsetenv("ALSA_CARD") }) //nolint:errcheck

	// CM108 device with no sound child → ALSACardIdx == -1, must be skipped
	// (the function only sets ALSA_CARD for descriptors with ALSACardIdx>=0).
	fsys := fstest.MapFS{
		"bus/usb/devices/1-1/idVendor":  &fstest.MapFile{Data: []byte("0d8c\n")},
		"bus/usb/devices/1-1/idProduct": &fstest.MapFile{Data: []byte("0012\n")},
	}

	if DetectAndSetALSACardFromSys(fsys, zerolog.Nop()) {
		t.Error("expected false when no ALSA card child present")
	}

	if v := os.Getenv("ALSA_CARD"); v != "" {
		t.Errorf("ALSA_CARD = %q, want unset", v)
	}
}

func TestDetectAndSetALSACard_FallsBackToRoot(t *testing.T) {
	// Top-level wrapper: Sys path returns false (empty MapFS would be
	// returned by DirFS("/sys") in production, but we cannot fake DirFS
	// here). Instead, verify the wrapper does not panic and produces a
	// stable observable state when no card is found anywhere.
	os.Unsetenv("ALSA_CARD")                       //nolint:errcheck
	t.Cleanup(func() { os.Unsetenv("ALSA_CARD") }) //nolint:errcheck

	// Just call it — on a CI host without OpenVLM hardware this exercises
	// both the FromSys (likely false) and FromRoot fallback paths without
	// crashing.
	DetectAndSetALSACard(zerolog.Nop())
}

// ─── ForgetDetectedALSACard ───────────────────────────────────────────────────

func TestForgetDetectedALSACard(t *testing.T) {
	fromSys := func(t *testing.T) {
		t.Helper()

		if !DetectAndSetALSACardFromSys(mkOpenVLMSysFS("1-1", "0d8c", "0012", "1-1:1.0", 4), zerolog.Nop()) {
			t.Fatal("no card found")
		}
	}

	fromRoot := func(t *testing.T) {
		t.Helper()

		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "card3"), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(root, "card3", "usbid"), []byte("0d8c:0012\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		DetectAndSetALSACardFromRoot(root, zerolog.Nop())
	}

	setenv := func(value string) func(t *testing.T) {
		return func(t *testing.T) {
			t.Helper()

			if err := os.Setenv("ALSA_CARD", value); err != nil {
				t.Fatal(err)
			}
		}
	}

	tests := []struct {
		name  string
		steps []func(t *testing.T)
		want  string // "" means not set
		empty bool   // set, but to nothing
	}{
		{name: "found in sysfs", steps: []func(t *testing.T){fromSys}},
		{name: "found in procfs", steps: []func(t *testing.T){fromRoot}},
		{name: "nothing set"},
		{name: "set by the operator", steps: []func(t *testing.T){setenv("7")}, want: "7"},
		{name: "set by the operator before detection", steps: []func(t *testing.T){setenv("7"), fromSys, fromRoot}, want: "7"},
		{name: "changed after detection", steps: []func(t *testing.T){fromSys, setenv("7")}, want: "7"},
		{name: "set to nothing by the operator", steps: []func(t *testing.T){setenv("")}, empty: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ALSA_CARD", "") // puts the old value back after the test
			os.Unsetenv("ALSA_CARD")  //nolint:errcheck

			for _, step := range tc.steps {
				step(t)
			}

			ForgetDetectedALSACard()

			if got, set := os.LookupEnv("ALSA_CARD"); got != tc.want || set != (tc.want != "" || tc.empty) {
				t.Errorf("ALSA_CARD = %q (set: %t), want %q", got, set, tc.want)
			}
		})
	}

	// A number that could not be set was not detected. The one before it still is.
	t.Run("a second number cannot be set", func(t *testing.T) {
		t.Setenv("ALSA_CARD", "")
		fromSys(t)

		if err := setDetectedALSACard("5\x00"); err == nil || !strings.HasPrefix(err.Error(), "set ALSA_CARD: ") {
			t.Errorf("got error %v", err)
		}

		if got := os.Getenv("ALSA_CARD"); got != "4" {
			t.Errorf("ALSA_CARD = %q, want 4", got)
		}

		ForgetDetectedALSACard()

		if got, set := os.LookupEnv("ALSA_CARD"); set {
			t.Errorf("ALSA_CARD is still %q", got)
		}
	})

	// What was forgotten once is not forgotten again: the operator may set the number that
	// detection had found.
	t.Run("only once", func(t *testing.T) {
		t.Setenv("ALSA_CARD", "")
		os.Unsetenv("ALSA_CARD") //nolint:errcheck

		fromSys(t)
		ForgetDetectedALSACard()
		setenv("4")(t)
		ForgetDetectedALSACard()

		if got := os.Getenv("ALSA_CARD"); got != "4" {
			t.Errorf("ALSA_CARD = %q, want 4", got)
		}
	})
}

// ─── OpenVLM short-report test ─────────────────────────────────────────────────

func TestOpenVLMSource_ShortReport_SkippedAndContinues(t *testing.T) {
	// A 1-byte report is below the 2-byte minimum and must be skipped.
	// The source should sleep 50 ms then continue processing the queued
	// valid report and emit PTTDown.
	mock := newMockHIDDevice()
	mock.queueReport([]byte{0x00})            // 1-byte short report — skipped
	mock.queueReport(makeOpenVLMReport(true)) // valid HIGH report → PTTDown

	src := NewOpenVLMSourceWithOpener(openerReturning(mock), zerolog.Nop())

	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()

	ch := src.Events(ctx)

	select {
	case ev := <-ch:
		if ev != PTTDown {
			t.Errorf("expected PTTDown after short report skipped; got %v", ev)
		}
	case <-time.After(700 * time.Millisecond):
		t.Error("timed out — short report may not have been skipped correctly")
	}
}

// ─── preferredOpenVLMSerial ────────────────────────────────────────────────────

func TestPreferredOpenVLMSerial_PicksStrappedDevice(t *testing.T) {
	descs := []device.CM108Descriptor{
		{Serial: "GENERIC-CM108", IsOpenVLM: false},
		{Serial: "OPENVLM-001", IsOpenVLM: true},
		{Serial: "OPENVLM-002", IsOpenVLM: true},
	}

	if got := preferredOpenVLMSerial(descs); got != "OPENVLM-001" {
		t.Errorf("preferredOpenVLMSerial = %q, want OPENVLM-001 (first strapped)", got)
	}
}

func TestPreferredOpenVLMSerial_NoStrappedReturnsEmpty(t *testing.T) {
	descs := []device.CM108Descriptor{
		{Serial: "A", IsOpenVLM: false},
		{Serial: "B", IsOpenVLM: false},
	}

	if got := preferredOpenVLMSerial(descs); got != "" {
		t.Errorf("preferredOpenVLMSerial = %q, want empty string", got)
	}
}

func TestPreferredOpenVLMSerial_SkipsStrappedWithoutSerial(t *testing.T) {
	// A strapped device with no serial can't be pinned — skip it and look
	// for a later one. hid.Open(vid, pid, "") would fall back to any match,
	// which defeats the purpose of the preference.
	descs := []device.CM108Descriptor{
		{Serial: "", IsOpenVLM: true},
		{Serial: "OPENVLM-GOOD", IsOpenVLM: true},
	}

	if got := preferredOpenVLMSerial(descs); got != "OPENVLM-GOOD" {
		t.Errorf("preferredOpenVLMSerial = %q, want OPENVLM-GOOD", got)
	}
}

func TestPreferredOpenVLMSerial_EmptyInput(t *testing.T) {
	if got := preferredOpenVLMSerial(nil); got != "" {
		t.Errorf("preferredOpenVLMSerial(nil) = %q, want empty string", got)
	}

	if got := preferredOpenVLMSerial([]device.CM108Descriptor{}); got != "" {
		t.Errorf("preferredOpenVLMSerial([]) = %q, want empty string", got)
	}
}
