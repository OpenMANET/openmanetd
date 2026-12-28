package control

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	hid "github.com/sstallion/go-hid"

	"github.com/openmanet/openmanetd/internal/comms/device"
)

// ─── OpenVLM constants ────────────────────────────────────────────────────────

const (
	// OpenVLMVendorID is the C-Media Electronics USB vendor identifier.
	OpenVLMVendorID uint16 = 0x0D8C
	// OpenVLMProductID identifies the OpenVLM (Open Voice Link Module) USB audio dongle.
	OpenVLMProductID uint16 = 0x0012

	// OpenVLMReportSize is the total HID input report buffer size.
	// The OS prepends a Report ID byte followed by the 4 OpenVLM data bytes
	// (IR0..IR3), giving 5 bytes total.
	OpenVLMReportSize = 5

	// OpenVLMPayloadOffset is the byte index at which the OpenVLM data payload
	// begins when the OS has prepended the one-byte Report ID.
	OpenVLMPayloadOffset = 1

	// OpenVLMGPIO3Mask selects GPIO3 within IR1.
	OpenVLMGPIO3Mask byte = 0x04

	// OpenVLMVolUpMask selects the CM108B volume-up button bit in IR0.
	// When set, the volume-up button is pressed; when clear, released.
	OpenVLMVolUpMask byte = 0x01

	// OpenVLMVolDnMask selects the CM108B volume-down button bit in IR0.
	OpenVLMVolDnMask byte = 0x02
)

// ─── HIDDevice / HIDOpener abstractions ──────────────────────────────────────

// HIDDevice is a minimal interface over a USB HID device.
type HIDDevice interface {
	Read(b []byte) (int, error)
	Close() error
}

// inputReporter is a HIDDevice that can tell its current state at any time.
type inputReporter interface {
	InputReport(b []byte) (int, error)
}

// HIDOpener opens a HID device identified by its Vendor/Product ID pair.
// When serial is non-empty, the opener selects only the device whose USB
// serial number matches; an empty serial means "any matching device".
// Callers pass a non-empty serial once discovery has identified a specific
// unit (e.g., an OpenVLM confirmed via the GPIO1 hardware strap).
type HIDOpener func(vendorID, productID uint16, serial string) (HIDDevice, error)

// hidReadStep is how long a read waits for a report before it looks whether the device was
// closed. It bounds how long Close takes, and wakes the reader of a silent device 5 times
// per second.
const hidReadStep = 200 * time.Millisecond

// hidInterrupted is how HIDAPI reports that a signal ended its wait. The Go runtime signals
// its own threads, for example to collect garbage, so this is no failure of the device.
// HIDAPI passes on only the text of the error.
const hidInterrupted = "Interrupted system call"

var errHIDClosed = errors.New("HID device is closed")

// hidHandle is the part of *hid.Device that hidDeviceWrapper uses.
type hidHandle interface {
	ReadWithTimeout(p []byte, timeout time.Duration) (int, error)
	GetInputReport(p []byte) (int, error)
	Close() error
}

// hidDeviceWrapper makes a *hid.Device safe to close while it is read, and has Close also
// call hid.Exit, keeping HIDAPI initialisation and teardown balanced.
//
// Closing a device in HIDAPI neither ends a waiting read nor waits for it before the device
// is freed. So Read waits in steps, and Close waits for Read.
type hidDeviceWrapper struct {
	inner hidHandle
	exit  func() error
	// inUse holds a value while a method uses inner. It is not a mutex because a read
	// can hold it for as long as the button is not touched.
	inUse   chan struct{}
	closing atomic.Bool // tells the other methods to leave
	closed  bool        // only used while holding inUse
}

var _ inputReporter = (*hidDeviceWrapper)(nil)

func newHIDDevice(inner hidHandle, exit func() error) *hidDeviceWrapper {
	return &hidDeviceWrapper{inner: inner, exit: exit, inUse: make(chan struct{}, 1)}
}

// Read waits for the next report. It returns an error when the device fails or is closed.
func (w *hidDeviceWrapper) Read(b []byte) (int, error) {
	w.inUse <- struct{}{}

	defer func() { <-w.inUse }()

	for !w.closing.Load() {
		n, err := w.inner.ReadWithTimeout(b, hidReadStep)
		if err == nil {
			return n, nil
		}

		if !errors.Is(err, hid.ErrTimeout) && err.Error() != hidInterrupted {
			return 0, fmt.Errorf("hid read: %w", err)
		}
	}

	return 0, errHIDClosed
}

// InputReport asks the device for its current report instead of waiting for the next one. It
// puts the report into b, always behind the report ID. The kernel waits up to 5 s for the
// answer, and so does Close.
func (w *hidDeviceWrapper) InputReport(b []byte) (int, error) {
	w.inUse <- struct{}{}

	defer func() { <-w.inUse }()

	if w.closing.Load() {
		return 0, errHIDClosed
	}

	n, err := w.inner.GetInputReport(b)
	if err != nil {
		return 0, fmt.Errorf("hid input report: %w", err)
	}

	return n, nil
}

// Close ends a waiting Read and closes the device once nothing uses it any more. Only the
// first call does something.
func (w *hidDeviceWrapper) Close() error {
	w.closing.Store(true)

	w.inUse <- struct{}{}

	defer func() { <-w.inUse }()

	if w.closed {
		return nil
	}

	w.closed = true

	hidMu.Lock()
	defer hidMu.Unlock()

	err := w.inner.Close()
	_ = w.exit()

	return err
}

// hidMu keeps the open of one device apart from the close of another. HIDAPI has one error text
// for the whole process, which hid_init, hid_open and hid_exit free and replace.
var hidMu sync.Mutex //nolint:gochecknoglobals // it guards a variable of the C library

// DefaultHIDOpener is the production HIDOpener. It initializes HIDAPI,
// opens the device (optionally filtering by USB serial number), and wraps
// it so that Close() performs cleanup. Pass serial=="" for "any matching
// device"; pass a non-empty serial to pin the open to a specific unit.
func DefaultHIDOpener(vendorID, productID uint16, serial string) (HIDDevice, error) {
	return openHID(hid.Init, func() (hidHandle, error) {
		dev, err := hid.Open(vendorID, productID, serial)
		if err != nil {
			return nil, fmt.Errorf("hid.Open VID=0x%04X PID=0x%04X serial=%q: %w",
				vendorID, productID, serial, err)
		}

		return dev, nil
	}, hid.Exit)
}

// openHID opens a device between init and exit. An open that fails has to call exit itself,
// because no device is left whose Close would do it.
func openHID(init func() error, open func() (hidHandle, error), exit func() error) (HIDDevice, error) {
	hidMu.Lock()
	defer hidMu.Unlock()

	if err := init(); err != nil {
		return nil, fmt.Errorf("hid.Init: %w", err)
	}

	dev, err := open()
	if err != nil {
		_ = exit()

		return nil, err
	}

	return newHIDDevice(dev, exit), nil
}

// preferredOpenVLMSerial returns the USB serial of the first descriptor
// that has been positively identified as an OpenVLM via the GPIO1 strap
// (IsOpenVLM set by a prior CheckOpenVLMIdentity call) and has a non-
// empty serial. Returns "" when no such descriptor is present, in which
// case the caller should fall back to opening by VID/PID alone.
//
// This is the selection policy OpenVLMSource uses to avoid grabbing a
// generic CM108 audio dongle that happens to share the OpenVLM VID/PID
// when a real OpenVLM is also plugged in.
func preferredOpenVLMSerial(descs []device.CM108Descriptor) string {
	for _, d := range descs {
		if d.IsOpenVLM && d.Serial != "" {
			return d.Serial
		}
	}

	return ""
}

// ─── OpenVLMSource ────────────────────────────────────────────────────────────

// OpenVLMSource reads GPIO3 and the volume-button bits of HID_IR0 from an
// OpenVLM (Open Voice Link Module) USB HID audio dongle. It emits PTTDown
// when GPIO3 transitions HIGH and PTTUp when it transitions LOW; it also
// emits AuxEvent values on its AuxEvents() channel for volume up/down
// button transitions.
//
// The aux channel buffer is small (8) and sends are non-blocking — a
// missing or slow consumer cannot stall the HID read loop.
type OpenVLMSource struct {
	log    zerolog.Logger
	opener HIDOpener
	auxCh  chan AuxEvent
	opened chan struct{} // closed once the device is open and its state is known
}

var _ OpenReporter = (*OpenVLMSource)(nil)

const openvlmAuxBufSize = 8

// NewOpenVLMSource constructs an OpenVLMSource backed by the real HIDAPI library.
func NewOpenVLMSource(log zerolog.Logger) EventSource {
	log.Info().Msgf("comms: PTT on OpenVLM HID dongle (VID=0x%04X PID=0x%04X)",
		OpenVLMVendorID, OpenVLMProductID)

	return &OpenVLMSource{
		log:    log,
		opener: DefaultHIDOpener,
		auxCh:  make(chan AuxEvent, openvlmAuxBufSize),
		opened: make(chan struct{}),
	}
}

// NewOpenVLMSourceWithOpener constructs an OpenVLMSource with an injectable opener.
// Intended for unit tests only.
func NewOpenVLMSourceWithOpener(opener HIDOpener, log zerolog.Logger) EventSource {
	return &OpenVLMSource{
		log:    log,
		opener: opener,
		auxCh:  make(chan AuxEvent, openvlmAuxBufSize),
		opened: make(chan struct{}),
	}
}

// AuxEvents implements AuxEventSource. The returned channel is closed when
// the goroutine started by Events exits (context cancel or read error).
func (s *OpenVLMSource) AuxEvents() <-chan AuxEvent { return s.auxCh }

// Opened implements OpenReporter.
func (s *OpenVLMSource) Opened() <-chan struct{} { return s.opened }

// emitAux performs a non-blocking send to the aux channel. If no consumer
// is attached or the buffer is full, the event is dropped with a debug log;
// the HID read loop must never block on aux delivery.
func (s *OpenVLMSource) emitAux(ev AuxEvent) {
	select {
	case s.auxCh <- ev:
	default:
		s.log.Debug().Msg("OpenVLM: aux event dropped (no consumer / buffer full)")
	}
}

// openvlmButtons decodes the first two data bytes of a report. A set bit means pressed.
func openvlmButtons(ir0, ir1 byte) (gpio3, volUp, volDn bool) {
	return ir1&OpenVLMGPIO3Mask != 0, ir0&OpenVLMVolUpMask != 0, ir0&OpenVLMVolDnMask != 0
}

// heldAtOpen returns which buttons of dev are down now. A report tells the state of all
// buttons, so a button that was down before would otherwise look like a new press as soon as
// any other button changes.
//
// No change after this is lost: dev is open already, so the kernel keeps every report for the
// first Read.
func (s *OpenVLMSource) heldAtOpen(dev HIDDevice) (gpio3, volUp, volDn bool) {
	report := make([]byte, OpenVLMReportSize)
	n, err := 0, errors.ErrUnsupported

	if dev, ok := dev.(inputReporter); ok {
		n, err = dev.InputReport(report)
	}

	if err == nil && n < OpenVLMPayloadOffset+2 {
		err = fmt.Errorf("report of %d bytes is too short", n)
	}

	if err != nil {
		s.log.Debug().Err(err).Msg("OpenVLM: state of the buttons not known; taking them as released")

		return false, false, false
	}

	return openvlmButtons(report[OpenVLMPayloadOffset], report[OpenVLMPayloadOffset+1])
}

// Events implements EventSource.
func (s *OpenVLMSource) Events(ctx context.Context) <-chan PTTEvent { //nolint:gocognit
	ch := make(chan PTTEvent, 4)

	go func() {
		defer close(ch)
		defer close(s.auxCh)

		preferredSerial := ""

		if descs, dErr := device.DiscoverCM108(os.DirFS("/sys")); dErr == nil {
			for i := range descs {
				ok, idErr := device.CheckOpenVLMIdentity(descs[i], nil)
				if idErr != nil {
					s.log.Debug().Err(idErr).
						Str("hid_path", descs[i].HIDPath).
						Msg("OpenVLM: identity probe failed")

					continue
				}

				descs[i].IsOpenVLM = ok
				s.log.Debug().
					Str("hid_path", descs[i].HIDPath).
					Bool("openvlm_confirmed", ok).
					Msg("OpenVLM: GPIO1 strap sampled")
			}

			preferredSerial = preferredOpenVLMSerial(descs)

			s.log.Debug().
				Int("cm108_count", len(descs)).
				Str("preferred_serial", preferredSerial).
				Msg("OpenVLM: unified CM108 descriptor scan")
		}

		dev, err := s.opener(OpenVLMVendorID, OpenVLMProductID, preferredSerial)
		if err != nil {
			s.log.Error().Err(err).
				Msgf("OpenVLM: failed to open HID device VID=0x%04X PID=0x%04X serial=%q",
					OpenVLMVendorID, OpenVLMProductID, preferredSerial)

			return
		}

		var closeOnce sync.Once

		closeDevice := func() {
			closeOnce.Do(func() {
				if cerr := dev.Close(); cerr != nil {
					s.log.Warn().Err(cerr).Msg("OpenVLM: error closing HID device")
				}
			})
		}

		stop := context.AfterFunc(ctx, closeDevice)

		defer func() {
			stop()
			closeDevice()
		}()

		s.log.Info().Msgf("OpenVLM: opened HID device VID=0x%04X PID=0x%04X",
			OpenVLMVendorID, OpenVLMProductID)

		// The device can take 5 s to answer heldAtOpen, and the close waits for that.
		if ctx.Err() != nil {
			return
		}

		prevGPIO3, prevVolUp, prevVolDn := s.heldAtOpen(dev)

		close(s.opened)

		buf := make([]byte, OpenVLMReportSize)

		for {
			n, readErr := dev.Read(buf)
			if readErr != nil {
				if ctx.Err() != nil {
					return
				}

				s.log.Error().Err(readErr).Msg("OpenVLM: HID read error; stopping")

				return
			}

			payloadStart := 0
			if n >= OpenVLMReportSize {
				payloadStart = OpenVLMPayloadOffset
			}

			if n < payloadStart+2 {
				s.log.Debug().Msgf("OpenVLM: short report (%d bytes), skipping", n)
				time.Sleep(50 * time.Millisecond)

				continue
			}

			ir0 := buf[payloadStart+0]
			ir1 := buf[payloadStart+1]
			gpio3, volUp, volDn := openvlmButtons(ir0, ir1)

			s.log.Trace().Msgf("OpenVLM: IR0=0x%02X IR1=0x%02X GPIO3=%v VOL+=%v VOL-=%v",
				ir0, ir1, gpio3, volUp, volDn)

			if volUp != prevVolUp {
				if volUp {
					s.log.Debug().Msg("OpenVLM: VOL+ pressed")
					s.emitAux(VolumeUpPressed)
				} else {
					s.log.Debug().Msg("OpenVLM: VOL+ released")
					s.emitAux(VolumeUpReleased)
				}

				prevVolUp = volUp
			}

			if volDn != prevVolDn {
				if volDn {
					s.log.Debug().Msg("OpenVLM: VOL- pressed")
					s.emitAux(VolumeDownPressed)
				} else {
					s.log.Debug().Msg("OpenVLM: VOL- released")
					s.emitAux(VolumeDownReleased)
				}

				prevVolDn = volDn
			}

			if gpio3 == prevGPIO3 {
				continue
			}

			prevGPIO3 = gpio3

			var ev PTTEvent

			if gpio3 {
				ev = PTTDown

				s.log.Debug().Msg("OpenVLM: GPIO3 HIGH → PTTDown")
			} else {
				ev = PTTUp

				s.log.Debug().Msg("OpenVLM: GPIO3 LOW → PTTUp")
			}

			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()

	return ch
}

// ─── OpenVLM ALSA card detection ──────────────────────────────────────────────

// detectedALSACard is the number that detection last put into ALSA_CARD, whoever asked for
// the detection, or "" when there is none to forget.
//
//nolint:gochecknoglobals,govet // the environment variable that it describes outlives a restart of comms; fieldalignment: mu stays above the field that it protects
var detectedALSACard struct {
	mu     sync.Mutex // protects number, and ALSA_CARD while it is compared with number
	number string
}

// setDetectedALSACard puts the number of the card that was found into ALSA_CARD.
func setDetectedALSACard(number string) error {
	detectedALSACard.mu.Lock()
	defer detectedALSACard.mu.Unlock()

	if err := os.Setenv("ALSA_CARD", number); err != nil {
		return fmt.Errorf("set ALSA_CARD: %w", err)
	}

	detectedALSACard.number = number

	return nil
}

// ForgetDetectedALSACard unsets ALSA_CARD if detection has set its current value, so that
// the next detection looks again: a card that is unplugged can come back under another
// number. A value that the operator has set stays.
func ForgetDetectedALSACard() {
	detectedALSACard.mu.Lock()
	defer detectedALSACard.mu.Unlock()

	if detectedALSACard.number != "" && os.Getenv("ALSA_CARD") == detectedALSACard.number {
		_ = os.Unsetenv("ALSA_CARD") // cannot fail on Linux
	}

	detectedALSACard.number = ""
}

// DetectAndSetALSACard probes /proc/asound/card*/usbid to locate the OpenVLM
// by its VID:PID and sets the ALSA_CARD environment variable to its card
// number. If ALSA_CARD is already present it is left unchanged.
func DetectAndSetALSACard(log zerolog.Logger) {
	if DetectAndSetALSACardFromSys(os.DirFS("/sys"), log) {
		return
	}

	DetectAndSetALSACardFromRoot("/proc/asound", log)
}

// DetectAndSetALSACardFromSys attempts to set ALSA_CARD from the unified
// device.DiscoverCM108 walk.
func DetectAndSetALSACardFromSys(fsys fs.FS, log zerolog.Logger) bool {
	if v := os.Getenv("ALSA_CARD"); v != "" {
		log.Debug().Str("ALSA_CARD", v).Msg("OpenVLM: ALSA_CARD already set, skipping auto-detection")

		return true
	}

	descs, err := device.DiscoverCM108(fsys)
	if err != nil {
		log.Debug().Err(err).Msg("OpenVLM: sysfs CM108 discovery failed; falling back")

		return false
	}

	log.Debug().Int("cm108_count", len(descs)).Msg("OpenVLM: sysfs CM108 discovery")

	for _, d := range descs {
		if d.ALSACardIdx < 0 {
			continue
		}

		cardNum := strconv.Itoa(d.ALSACardIdx)
		if setErr := setDetectedALSACard(cardNum); setErr != nil {
			log.Error().Err(setErr).Msg("OpenVLM: failed to set ALSA_CARD")

			return false
		}

		log.Info().
			Str("ALSA_CARD", cardNum).
			Str("hid_path", d.HIDPath).
			Str("sys_path", d.SysPath).
			Msgf("OpenVLM: auto-detected card %s via sysfs (VID=0x%04X PID=0x%04X)",
				cardNum, d.VID, d.PID)

		return true
	}

	return false
}

// DetectAndSetALSACardFromRoot is the testable core of DetectAndSetALSACard.
// root replaces /proc/asound so tests can supply a temporary directory tree.
func DetectAndSetALSACardFromRoot(root string, log zerolog.Logger) {
	if v := os.Getenv("ALSA_CARD"); v != "" {
		log.Debug().Str("ALSA_CARD", v).Msg("OpenVLM: ALSA_CARD already set, skipping auto-detection")

		return
	}

	pattern := filepath.Join(root, "card*", "usbid")

	matches, err := filepath.Glob(pattern)
	if err != nil || len(matches) == 0 {
		log.Warn().Msgf("OpenVLM: no USB audio cards found at %s; ALSA_CARD not set", pattern)

		return
	}

	target := fmt.Sprintf("%04x:%04x", OpenVLMVendorID, OpenVLMProductID)

	for _, path := range matches {
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			log.Debug().Err(readErr).Str("path", path).Msg("OpenVLM: could not read usbid")

			continue
		}

		if strings.TrimSpace(strings.ToLower(string(data))) != target {
			continue
		}

		cardDir := filepath.Base(filepath.Dir(path))
		cardNum := strings.TrimPrefix(cardDir, "card")

		if cardNum == cardDir {
			log.Warn().Str("path", path).Msg("OpenVLM: unexpected usbid path format")

			continue
		}

		if setErr := setDetectedALSACard(cardNum); setErr != nil {
			log.Error().Err(setErr).Msg("OpenVLM: failed to set ALSA_CARD")

			return
		}

		log.Info().
			Str("ALSA_CARD", cardNum).
			Msgf("OpenVLM: auto-detected card %s for VID=0x%04X PID=0x%04X",
				cardNum, OpenVLMVendorID, OpenVLMProductID)

		return
	}

	log.Warn().Msgf("OpenVLM: no card matching VID=0x%04X PID=0x%04X found in %s; ALSA_CARD not set",
		OpenVLMVendorID, OpenVLMProductID, root)
}
