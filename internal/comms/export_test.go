package comms

import (
	"net/netip"
	"testing"

	"github.com/rs/zerolog"

	"github.com/openmanet/openmanetd/internal/comms/audio"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/openmanet/openmanetd/internal/comms/rtp"
)

// This file lets the tests of the whole path, in package comms_test, replace the hardware
// and the network. They cannot be in this package, because they import the API server.

// Bench stands in for the headset and the mesh of a node.
type Bench struct {
	Button    func() (control.EventSource, error)
	FindCard  func()
	OpenSound func(in *audio.Init, slots []audio.PortSlot) (*audio.BroadcastEncoder, func(), error)
	// Connect replaces the sockets in rt. Start calls it last before Run.
	Connect func(rt *CommsRuntime)
}

// UseBench has every later Enable start comms on b, with the five talk groups of the plan.
func (m *CommsManager) UseBench(b Bench) {
	m.buildFn = func() *CommsConfig {
		cfg := m.buildCommsConfig()
		cfg.McastPorts = receivingGroups()
		cfg.eventSourceFn = func(zerolog.Logger) (control.EventSource, error) { return b.Button() }
		cfg.detectALSACardFn = b.FindCard
		cfg.startStreamsFn = b.OpenSound
		cfg.gpioSelectorSupportedFn = func() bool {
			b.Connect(Default().Rt)

			return false
		}

		return cfg
	}
}

// UnsetALSACard is unsetALSACard.
func UnsetALSACard(t *testing.T) {
	t.Helper()
	unsetALSACard(t)
}

// NewMeshReader returns the socket of a talk group, and what puts a packet into it. Like a
// real one it has a buffer, and drops what does not fit.
func NewMeshReader() (socket rtp.PacketReader, deliver func(from netip.AddrPort, packet []byte)) {
	reader := newFakeChanReader()
	reader.packets = make(chan mockPacket, 1000)

	return reader, func(from netip.AddrPort, packet []byte) {
		select {
		case reader.packets <- mockPacket{data: packet, src: from}:
		default:
		}
	}
}

// NewMicEncoder returns a real encoder with a fakeMic, and hands open the function that
// takes the frames of that microphone.
func NewMicEncoder(deps audio.Deps, open func(onFrame func([]int16))) (*audio.BroadcastEncoder, error) {
	return encodeMic(deps, open, audio.NewBroadcastEncoder)
}

// encodeMic is NewMicEncoder with type parameters for the types that the audio package does
// not export. The compiler takes them from build, see openFakeMic.
func encodeMic[Open ~func(func([]int16)) (Stream, error), Stream interface{ Info() Info }, Info any](
	deps audio.Deps, open func(onFrame func([]int16)), build func(audio.Deps, Open) (*audio.BroadcastEncoder, error),
) (*audio.BroadcastEncoder, error) {
	return build(deps, func(onFrame func([]int16)) (Stream, error) {
		open(onFrame)

		return openFakeMic[Stream](onFrame)
	})
}
