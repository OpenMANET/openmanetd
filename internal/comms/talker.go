package comms

import (
	"errors"
	"fmt"

	"github.com/openmanet/openmanetd/internal/comms/audio"
	"github.com/openmanet/openmanetd/internal/comms/audiopool"
)

// talker is a party that can transmit to the mesh. One at a time does: whoever
// claims the transmission first has it until it releases it.
type talker uint32

const (
	talkerNobody  talker = iota
	talkerHeadset        // the control source at the node, web and ROIP included
	talkerDevice         // the radio device connected through ROAPI
)

// errNotTransmitting refuses a frame from a device that does not hold the
// transmission.
var errNotTransmitting = errors.New("the device is not transmitting")

// claimTx makes t the transmitter and sets Broadcasting. False when someone else is.
func (rt *CommsRuntime) claimTx(t talker) bool {
	rt.txMu.Lock()
	defer rt.txMu.Unlock()

	if !rt.openTo(t) {
		return false
	}

	rt.txHolder.Store(uint32(t))
	rt.Broadcasting.Store(true)

	return true
}

// releaseTx clears Broadcasting unless the other party holds the transmission. It
// reports whether that ended a transmission.
func (rt *CommsRuntime) releaseTx(t talker) bool {
	rt.txMu.Lock()
	defer rt.txMu.Unlock()

	if !rt.openTo(t) {
		return false
	}

	rt.txHolder.Store(uint32(talkerNobody))

	return rt.Broadcasting.Swap(false)
}

// openTo reports whether t may start, use or end the transmission, which is the case
// unless the other party holds it. The caller holds txMu.
func (rt *CommsRuntime) openTo(t talker) bool {
	holder := rt.transmitting()

	return holder == t || holder == talkerNobody
}

// transmitting returns who holds the transmission. It never waits, so an audio
// callback may call it. Claiming and releasing change the holder just before
// Broadcasting, so without txMu the two can disagree for a moment.
func (rt *CommsRuntime) transmitting() talker {
	return talker(rt.txHolder.Load())
}

// headsetMayEnd reports whether a transmission is open that the headset may end. Only
// the PTT loop asks, and nothing else ends the headset's, so a true answer holds until
// that loop calls releaseTx.
func (rt *CommsRuntime) headsetMayEnd() bool {
	// Not under txMu, or a release would wait for a frame here and for another one in
	// releaseTx.
	if rt.transmitting() == talkerHeadset {
		return true
	}

	// The device may be starting or stopping right now. Read without txMu, its
	// Broadcasting could be seen together with no holder and pass for the headset's.
	rt.txMu.Lock()
	defer rt.txMu.Unlock()

	return rt.openTo(talkerHeadset) && rt.Broadcasting.Load()
}

// headsetGate is the audio.TxGate for the headset's frames. It holds txMu from Acquire
// to Release, and turns a frame away while the device transmits: frames can still wait
// in the encoder when the headset has let go.
type headsetGate struct{ rt *CommsRuntime }

var _ audio.TxGate = headsetGate{}

// Acquire implements audio.TxGate.
func (g headsetGate) Acquire() bool {
	g.rt.txMu.Lock()

	if !g.rt.openTo(talkerHeadset) {
		g.rt.txMu.Unlock()

		return false
	}

	return true
}

// Release implements audio.TxGate.
func (g headsetGate) Release() { g.rt.txMu.Unlock() }

// sendDeviceFrame encodes and multicasts one frame from the radio device, without the
// microphone gain. It fails with errNotTransmitting when the device is not the
// transmitter. It does not keep or change pcm.
func (cfg *CommsConfig) sendDeviceFrame(rt *CommsRuntime, pcm []int16) error {
	rt.txMu.Lock()
	defer rt.txMu.Unlock()

	if rt.transmitting() != talkerDevice {
		return errNotTransmitting
	}

	bufPtr := audiopool.EncBufPool.Get().(*[]byte) //nolint:forcetypeassert // the pool holds nothing else
	defer audiopool.EncBufPool.Put(bufPtr)

	buf := *bufPtr

	n, err := rt.Encoder.EncodeS16(pcm, buf)
	if err != nil {
		return fmt.Errorf("encode frame from the device: %w", err)
	}

	cfg.sendToAllPorts(rt, buf[:n])

	return nil
}
