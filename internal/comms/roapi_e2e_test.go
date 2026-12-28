//go:build integration

package comms_test

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	pionrtp "github.com/pion/rtp"
	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/test/bufconn"

	"github.com/openmanet/openmanetd/internal/auth"
	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/comms/audio"
	"github.com/openmanet/openmanetd/internal/comms/audiopool"
	"github.com/openmanet/openmanetd/internal/comms/codec"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/openmanet/openmanetd/internal/comms/linkwatch"
	"github.com/openmanet/openmanetd/internal/comms/rtp"
	"github.com/openmanet/openmanetd/internal/comms/talkgroup"
	"github.com/openmanet/openmanetd/internal/config"
	"github.com/openmanet/openmanetd/internal/openmanet/server"
	"github.com/openmanet/openmanetd/internal/testutil/roapidevice"
)

// These tests run the whole path of Radio over API: a radio device connects over HTTP/2 to
// the real API server of a node, whose comms manager has started the real comms from a
// config file, with real Opus. Only the edges are fakes: the radio, the headset, the other
// nodes on the mesh, and the network cable.
//
// All but one run on fake time, so a slow machine does not change what they measure.

const (
	frameTime = 20 * time.Millisecond
	// talkFrames is the length of a talk, one second.
	talkFrames = 50
	// minHeard is how many frames of a talk have to arrive.
	minHeard = 48
	// maxTail is how many frames of sound may come with a talk beyond its own: the decoder of
	// a mesh talk conceals what it takes for lost when the packets stop.
	maxTail = 2
	// maxDelay is how long after its end all of a talk has to be heard.
	maxDelay = 100 * time.Millisecond
	// toneLevel is the level of the tone as it is made. The node turns the headset's microphone
	// up by comms.micGain, 2 unless the config says otherwise, so the headset's voice is at
	// twice that.
	toneLevel    = 8000
	headsetLevel = 2 * toneLevel
	// soon is the limit for what has to end by itself.
	soon = 2 * time.Second
	// loud is the level from which on a frame is sound. The tone has 8000.
	loud = 1000

	startToneHz = 1000
	stopToneHz  = 600

	// lowestHz and highestHz enclose startToneHz, stopToneHz and every roapidevice.Pitch.
	lowestHz  = 500
	highestHz = 3500
)

const (
	withHeadset = `
meshNetInterface: lo
comms:
  enable: true
  controlSource: openvlm
  roapi:
    enable: true
    requireToken: true
`
	// A node with the default settings, which asks the device for no token.
	withoutHeadset = `
meshNetInterface: lo
comms:
  enable: true
  controlSource: none
  roapi:
    enable: true
`
)

// ─── The node ────────────────────────────────────────────────────────────────

// node is a node with ROAPI on.
type node struct {
	manager *comms.CommsManager
	mesh    *fakeMesh
	headset *fakeHeadset
	token   *auth.TokenFile
	network *bufconn.Listener // to the API port, for a node on fake time
}

// onNode runs fn on fake time, with a node that has the given config file.
func onNode(t *testing.T, settings string, fn func(t *testing.T, n *node)) {
	t.Helper()

	synctest.Test(t, func(t *testing.T) {
		n, cfg := newNode(t, settings)
		n.network = bufconn.Listen(1 << 16)
		n.serve(t, cfg, n.network)
		pass(10 * frameTime) // the headset is ready then

		fn(t, n)
	})
}

// newNode starts comms from a file with the given settings. Nothing serves the node's API yet.
func newNode(t *testing.T, settings string) (*node, *config.Config) {
	t.Helper()

	comms.UnsetALSACard(t)

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(settings), 0o600))

	v := viper.New()
	v.SetConfigFile(path)
	require.NoError(t, v.ReadInConfig())

	cfg := config.NewWithoutWatch(v)
	n := &node{
		manager: comms.NewCommsManager(cfg, zerolog.Nop(), nil),
		mesh:    &fakeMesh{t: t},
		headset: &fakeHeadset{t: t, presses: make(chan control.PTTEvent)},
		token:   &auth.TokenFile{Path: filepath.Join(dir, "roapi.token")},
	}

	n.headset.plugIn()
	n.manager.SetRoapiPrepare(func() error {
		if !cfg.GetCommsRoapiRequireToken() {
			return nil
		}

		return n.token.Ensure()
	})
	n.manager.UseBench(n.bench(n.headset.openSound))

	require.NoError(t, n.manager.Enable())
	t.Cleanup(n.manager.Disable)

	return n, cfg
}

// bench is the node's hardware, with the sound card opened by open.
func (n *node) bench(open func(in *audio.Init, slots []audio.PortSlot) (*audio.BroadcastEncoder, func(), error)) comms.Bench {
	return comms.Bench{Button: n.headset.newButton, FindCard: n.headset.findCard, OpenSound: open, Connect: n.mesh.connect}
}

// serve runs the API server, which requires a login, as on a new node.
func (n *node) serve(t *testing.T, cfg *config.Config, listener net.Listener) {
	t.Helper()

	api := server.NewAPIServer(server.APIServer{
		Cfg:          cfg,
		Log:          zerolog.Nop(),
		CommsManager: n.manager,
		SessionStore: auth.NewSessionStore(time.Hour, 1),
		AuthEnabled:  true,
		RoapiToken:   n.token.Token,
	})

	served := make(chan struct{})

	go func() {
		defer close(served)

		assert.ErrorIs(t, api.ApiServer.Serve(listener), http.ErrServerClosed)
	}()

	t.Cleanup(func() {
		assert.NoError(t, api.ApiServer.Close())
		<-served
	})
}

// dial connects a device through memory instead of a port.
func (n *node) dial(options ...roapidevice.Option) (*roapidevice.Device, error) {
	return roapidevice.Dial(context.Background(), "http://node:8087", n.token.Token(), append(options, n.throughMemory())...)
}

func (n *node) throughMemory() roapidevice.Option {
	return roapidevice.WithDialer(func(ctx context.Context, _, _ string) (net.Conn, error) {
		return n.network.DialContext(ctx)
	})
}

// headsetOn is what the node's snapshot says about the headset.
func (n *node) headsetOn() bool {
	var s comms.CommsSnapshot

	comms.Default().Snapshot(&s)

	return s.Roapi.HeadsetOn
}

// connect is dial for a device that the node accepts.
func (n *node) connect(t *testing.T, options ...roapidevice.Option) *roapidevice.Device {
	t.Helper()

	d, err := n.dial(options...)
	require.NoError(t, err)
	t.Cleanup(d.Close)
	pass(0)

	return d
}

// pass lets time go by, and what happens at that moment happen.
func pass(d time.Duration) {
	<-time.After(d)
	synctest.Wait()
}

// within waits until condition holds, and fails the test unless that is within limit.
func within(t *testing.T, limit time.Duration, condition func() bool, what string) {
	t.Helper()

	for began := time.Now(); !condition(); pass(frameTime) {
		require.Less(t, time.Since(began), limit, what)
	}
}

// ─── What was heard ──────────────────────────────────────────────────────────

// listener is someone who hears a talk.
type listener struct {
	who   string
	level int            // at which it hears the talk
	heard func() []int16 // everything so far
}

// assertAllHeard is for the moment in which a talker stops. It fails unless every listener
// has the whole talk maxDelay later, and gets little more after that.
func assertAllHeard(t *testing.T, listeners ...listener) {
	t.Helper()

	pass(maxDelay)

	inTime := make([][]int16, len(listeners))
	for i, l := range listeners {
		inTime[i] = l.heard()
	}

	pass(soon)

	for i, l := range listeners {
		assertHeard(t, l.who, l.level, inTime[i])
		assert.LessOrEqual(t, len(sounds(l.heard())), talkFrames+maxTail, "%s heard more than the talk", l.who)
	}
}

// assertHeard fails unless pcm begins, after any silence, with a talk of the tone that
// roapidevice.Tone makes: nearly every frame of it, in its order, at about the level that
// the listener gets it at.
func assertHeard(t *testing.T, who string, level int, pcm []int16) {
	t.Helper()

	good, heard := toneInOrder(pcm)
	assert.GreaterOrEqual(t, good, minHeard, "%s heard %d frames of the talk in order: %v", who, good, sounds(pcm))
	// Opus changes the level of single frames of such a tone a good deal, the average little.
	assert.InDelta(t, level, heard, 0.3*float64(level), "the level of what %s heard", who)
}

// toneInOrder returns how many frames of the tone pcm holds in their order, and the average
// level of the frames with sound among those that it looked at. A codec delays sound by a
// part of a frame, so it takes the best of the beginnings around the first sound.
func toneInOrder(pcm []int16) (frames int, level float64) {
	begin := 0
	for begin < len(pcm) && max(pcm[begin], -pcm[begin]) < loud {
		begin++
	}

	for from := max(0, begin-audiopool.FrameSize); from <= min(begin+audiopool.FrameSize/2, len(pcm)); from += 48 {
		heard := pitches(pcm[from:])
		heard = heard[:min(len(heard), talkFrames+maxTail)]

		good := inOrder(heard)
		if good <= frames {
			continue
		}

		sum, sounding := 0.0, 0

		for i, hz := range heard {
			if hz != 0 {
				sum += amplitude(pcm[from+i*audiopool.FrameSize:][:audiopool.FrameSize])
				sounding++
			}
		}

		frames, level = good, sum/float64(sounding)
		if frames == talkFrames {
			break // no later beginning can hold more, and looking at each costs time
		}
	}

	return frames, level
}

// inOrder is the length of the longest run of frames of the tone, each later than the one
// before it, that is among the heard pitches. Frames that are lost or added may lie between.
func inOrder(heard []int) int {
	// longest[n] is the length for the first n frames of the tone and the pitches so far.
	var longest [talkFrames + 1]int

	for _, hz := range heard {
		before := 0 // longest[n-1] without this pitch

		for n := 1; n <= talkFrames; n++ {
			without := longest[n]
			if isPitch(hz, roapidevice.Pitch(n-1)) {
				longest[n] = before + 1
			}

			longest[n] = max(longest[n], without, longest[n-1])
			before = without
		}
	}

	return longest[talkFrames]
}

// amplitude is the level of a frame as that of a tone with the same power.
func amplitude(frame []int16) float64 {
	squares := 0.0
	for _, sample := range frame {
		squares += float64(sample) * float64(sample)
	}

	return math.Sqrt(2 * squares / float64(len(frame)))
}

// onMesh is what the others have heard in a talk group.
func (n *node) onMesh(group, level int) listener {
	return listener{"the mesh", level, func() []int16 { return n.mesh.heard(group) }}
}

// onRadio is what the device's radio has transmitted.
func onRadio(d *roapidevice.Device, level int) listener {
	return listener{"the radio", level, d.Received}
}

// atHeadset is what the headset has played after its first skip samples.
func (n *node) atHeadset(skip int) listener {
	return listener{"the headset", toneLevel, func() []int16 { return n.headset.heard()[skip:] }}
}

// assertOnlyTones fails unless the speaker played the start tone, the stop tone and nothing
// else.
func assertOnlyTones(t *testing.T, played []int16) {
	t.Helper()

	heard := sounds(played)
	assert.True(t, len(heard) == 2 && isPitch(heard[0], startToneHz) && isPitch(heard[1], stopToneHz),
		"the headset heard %v", heard)
}

// isPitch reports whether hz is within 10 Hz of want.
func isPitch(hz, want int) bool { return max(hz-want, want-hz) <= 10 }

// pitches returns the strongest frequency of every whole frame, 0 for one that is silent.
func pitches(pcm []int16) []int {
	var found []int

	for ; len(pcm) >= audiopool.FrameSize; pcm = pcm[audiopool.FrameSize:] {
		found = append(found, pitch(pcm[:audiopool.FrameSize]))
	}

	return found
}

// sounds returns what pitches does, without the silent frames.
func sounds(pcm []int16) []int {
	var found []int

	for _, hz := range pitches(pcm) {
		if hz != 0 {
			found = append(found, hz)
		}
	}

	return found
}

// pitch looks for the strongest frequency of a frame in steps of 25 Hz, half of what a frame
// can tell apart, and then around it in steps of 1 Hz. It looks only where the tones of the
// tests are, the node's beeps and the talk, because every other step costs time. A frame
// with a sound outside that range still counts as one with sound.
func pitch(frame []int16) int {
	peak := int16(0)
	for _, sample := range frame {
		peak = max(peak, sample, -sample)
	}

	if peak < loud {
		return 0
	}

	best, most := lowestHz, 0.0 // not 0, which says that the frame is silent
	scan := func(from, to, step int) {
		for first := from; first <= to; first += together * step {
			for i, p := range powers(frame, first, step) {
				if hz := first + i*step; hz <= to && p > most {
					best, most = hz, p
				}
			}
		}
	}

	scan(lowestHz, highestHz, 25)
	scan(best-24, best+24, 1)

	return best
}

// together is how many frequencies powers judges in one pass over a frame. The processor
// works on them side by side, so they cost little more than one.
const together = 4

// powers returns how strong each of the frequencies first, first+step and so on is in frame,
// by the Goertzel algorithm.
func powers(frame []int16, first, step int) (found [together]float64) {
	var turn [together]float64

	for i := range turn {
		turn[i] = 2 * math.Cos(2*math.Pi*float64(first+i*step)/float64(audiopool.SampleRate))
	}

	// Spelled out, because a loop over the frequencies for each sample is several times slower.
	t0, t1, t2, t3 := turn[0], turn[1], turn[2], turn[3]

	var a0, a1, a2, a3, b0, b1, b2, b3 float64

	for _, sample := range frame {
		s := float64(sample)
		a0, b0 = s+t0*a0-b0, a0
		a1, b1 = s+t1*a1-b1, a1
		a2, b2 = s+t2*a2-b2, a2
		a3, b3 = s+t3*a3-b3, a3
	}

	last, before := [together]float64{a0, a1, a2, a3}, [together]float64{b0, b1, b2, b3}

	for i := range found {
		found[i] = last[i]*last[i] + before[i]*before[i] - turn[i]*last[i]*before[i]
	}

	return found
}

// ─── The mesh ────────────────────────────────────────────────────────────────

// fakeMesh is the mesh around the node, with one other node on it that can talk.
type fakeMesh struct {
	t *testing.T

	mu       sync.Mutex // protects groups and sequence
	groups   []*meshGroup
	sequence uint16 // of the other node's next packet
}

// meshGroup is one talk group. It is the socket that the node sends to.
type meshGroup struct {
	deliver func(from netip.AddrPort, packet []byte) // to the node

	mu   sync.Mutex // protects sent
	sent [][]byte   // the packets from the node
}

// The node's address on the mesh, and how much later than at once its own packets can come
// back to it: longer than a talk of the tests.
const (
	nodeAddress = "192.0.2.2"
	lateBy      = 1500 * time.Millisecond
)

// connect puts the mesh in the place of the node's sockets.
func (m *fakeMesh) connect(rt *comms.CommsRuntime) {
	var groups []*meshGroup

	address := nodeAddress
	rt.LocalIP.Store(&address)

	for _, port := range rt.Ports {
		reader, deliver := comms.NewMeshReader()
		group := &meshGroup{deliver: deliver}

		session, err := rtp.NewSession(1, group, io.Discard, zerolog.Nop())
		assert.NoError(m.t, err)
		assert.NoError(m.t, port.Receiver.Swap(reader).Close())

		port.RTPSess = session // comms closes it

		groups = append(groups, group)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.groups = groups
}

// Write takes a packet from the node. A node also gets back what it sends itself: at once,
// and once more too late for the talk that it belongs to, from its address on the mesh and
// from the loopback address.
func (g *meshGroup) Write(packet []byte) (int, error) {
	packet = append([]byte(nil), packet...)

	g.mu.Lock()
	g.sent = append(g.sent, packet)
	g.mu.Unlock()

	own := netip.MustParseAddrPort(nodeAddress + ":5004")
	g.deliver(own, packet)
	time.AfterFunc(lateBy, func() {
		g.deliver(own, packet)
		g.deliver(netip.MustParseAddrPort("127.0.0.1:5004"), packet)
	})

	return len(packet), nil
}

func (m *fakeMesh) group(number int) *meshGroup {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.groups[number-1]
}

// packets returns what the node has sent to a talk group.
func (m *fakeMesh) packets(group int) [][]byte {
	g := m.group(group)

	g.mu.Lock()
	defer g.mu.Unlock()

	return append([][]byte(nil), g.sent...)
}

// heard returns the voice that the others have heard from the node in a talk group.
func (m *fakeMesh) heard(group int) []int16 {
	m.t.Helper()

	decoder, err := codec.NewOpusDecoder(audiopool.SampleRate, audiopool.Channels)
	require.NoError(m.t, err)

	var pcm []int16

	for _, data := range m.packets(group) {
		var packet pionrtp.Packet
		require.NoError(m.t, packet.Unmarshal(data))

		frame := make([]int16, audiopool.FrameSize)
		_, err := decoder.DecodeS16(packet.Payload, frame)
		require.NoError(m.t, err)

		pcm = append(pcm, frame...)
	}

	return pcm
}

// connected reports whether comms has taken the mesh for its sockets.
func (m *fakeMesh) connected() bool {
	m.mu.Lock()
	defer m.mu.Unlock()

	return len(m.groups) > 0
}

// number returns the sequence number of the other node's next packet.
func (m *fakeMesh) number() uint16 {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.sequence++

	return 65_499 + m.sequence // wraps around in the first talk
}

// talk has the other node send that many frames of the tone. Then its packets stop.
func (m *fakeMesh) talk(group, frames int) {
	m.t.Helper()

	encoder, err := codec.NewOpusEncoder(audiopool.SampleRate, audiopool.Channels, 24_000, 5, 20)
	require.NoError(m.t, err)

	tick := time.NewTicker(frameTime)
	defer tick.Stop()

	for i := range frames {
		payload := make([]byte, audiopool.EncBufSize)
		size, err := encoder.EncodeS16(roapidevice.Tone(i), payload)
		require.NoError(m.t, err)

		packet, err := (&pionrtp.Packet{
			Header:  pionrtp.Header{Version: 2, SequenceNumber: m.number(), SSRC: 7},
			Payload: payload[:size],
		}).Marshal()
		require.NoError(m.t, err)

		m.group(group).deliver(netip.MustParseAddrPort("192.0.2.1:5004"), packet)
		<-tick.C
	}
}

// ─── The headset ─────────────────────────────────────────────────────────────

// fakeHeadset is the wired headset with its button. While it is plugged in and open, a
// ticker drives its microphone and its speaker, as the clock of a sound card does.
type fakeHeadset struct {
	t       *testing.T
	presses chan control.PTTEvent

	mu      sync.Mutex    // protects the fields below
	cable   chan struct{} // closed when it is pulled, nil while it is out
	played  []int16       // what came out of the speaker
	toSay   int           // frames that the wearer still has to say
	saying  int           // the number of the next one
	said    chan struct{} // closed after the last one
	opened  int           // how often the sound card was opened
	missing int           // how often the button was looked for in vain
}

func (h *fakeHeadset) plugIn() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.cable = make(chan struct{})
}

func (h *fakeHeadset) pull() {
	h.mu.Lock()
	defer h.mu.Unlock()

	close(h.cable)
	h.cable = nil
}

func (h *fakeHeadset) plugged() chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.cable
}

// counts returns how often the sound card was opened and the button was not there.
func (h *fakeHeadset) counts() (opened, missing int) {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.opened, h.missing
}

// heard returns what came out of the speaker, always whole frames.
func (h *fakeHeadset) heard() []int16 {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]int16(nil), h.played...)
}

// talk has the wearer press the button, wait for the start tone, say that many frames of
// the tone, and release the button.
func (h *fakeHeadset) talk(frames int) {
	h.presses <- control.PTTDown

	pass(5 * frameTime)

	said := make(chan struct{})

	h.mu.Lock()
	h.toSay, h.saying, h.said = frames, 0, said
	h.mu.Unlock()

	<-said

	h.presses <- control.PTTUp

	synctest.Wait()
}

func (h *fakeHeadset) findCard() {
	if h.plugged() != nil {
		assert.NoError(h.t, os.Setenv("ALSA_CARD", "1")) // comms.UnsetALSACard puts it back
	} else {
		assert.NoError(h.t, os.Unsetenv("ALSA_CARD"))
	}
}

// openSound stands in for the opening of the sound card. The microphone also picks up what
// the speaker plays, a little.
func (h *fakeHeadset) openSound(in *audio.Init, slots []audio.PortSlot) (*audio.BroadcastEncoder, func(), error) {
	cable := h.plugged()
	if cable == nil {
		return nil, nil, errors.New("no sound card")
	}

	var capture func(frame []int16)

	mic, err := comms.NewMicEncoder(in.Deps, func(onFrame func([]int16)) { capture = onFrame })
	if err != nil {
		return nil, nil, err
	}

	speakers := make([]*fakeSpeaker, len(slots))
	for i, slot := range slots {
		speakers[i] = &fakeSpeaker{slot: slot}
		speakers[i].on.Store(true)
		slot.SetStream(speakers[i])
	}

	h.mu.Lock()
	h.opened++
	h.mu.Unlock()

	var (
		clock sync.WaitGroup
		stop  = make(chan struct{})
	)

	clock.Go(func() {
		tick := time.NewTicker(frameTime)
		defer tick.Stop()

		for {
			select {
			case <-stop:
				return
			case <-cable:
				return
			case <-tick.C:
				capture(h.say(h.play(speakers)))
			}
		}
	})

	return mic, func() {
		close(stop)
		clock.Wait()
		assert.NoError(h.t, mic.Close())
	}, nil
}

// play returns the next frame of the speaker, the sum of all streams that run.
func (h *fakeHeadset) play(speakers []*fakeSpeaker) []int16 {
	sum := make([]int16, audiopool.FrameSize)

	for _, s := range speakers {
		if !s.on.Load() {
			continue
		}

		for i, sample := range s.next() {
			sum[i] += sample
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	h.played = append(h.played, sum...)

	return sum
}

// say returns the next frame of the microphone.
func (h *fakeHeadset) say(around []int16) []int16 {
	h.mu.Lock()
	defer h.mu.Unlock()

	frame := make([]int16, audiopool.FrameSize)
	if h.toSay > 0 {
		copy(frame, roapidevice.Tone(h.saying))

		h.saying++
		h.toSay--

		if h.toSay == 0 {
			close(h.said)
		}
	}

	for i := range frame {
		frame[i] += around[i] / 4
	}

	return frame
}

// fakeSpeaker is the playback stream of one talk group.
type fakeSpeaker struct {
	slot audio.PortSlot
	on   atomic.Bool
}

func (s *fakeSpeaker) Start() error {
	s.on.Store(true)

	return nil
}

func (s *fakeSpeaker) Stop() error {
	s.on.Store(false)

	return nil
}

func (s *fakeSpeaker) Close() error { return s.Stop() }

// next takes a frame the way the real playback callback does: a tone goes first.
func (s *fakeSpeaker) next() []int16 {
	select {
	case tone := <-s.slot.BeepBuf:
		return tone
	default:
		frame := make([]int16, audiopool.FrameSize)
		s.slot.PlayoutFrame(frame)

		return frame
	}
}

// fakeButton is the headset's button, for as long as the cable stays in.
type fakeButton struct {
	presses <-chan control.PTTEvent
	cable   <-chan struct{} // nil when the headset is not there
	opened  chan struct{}
}

var _ control.OpenReporter = (*fakeButton)(nil)

func (h *fakeHeadset) newButton() (control.EventSource, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.cable == nil {
		h.missing++
	}

	return &fakeButton{presses: h.presses, cable: h.cable, opened: make(chan struct{})}, nil
}

func (b *fakeButton) Opened() <-chan struct{} { return b.opened }

func (b *fakeButton) Events(ctx context.Context) <-chan control.PTTEvent {
	events := make(chan control.PTTEvent)

	go func() {
		defer close(events)

		if b.cable == nil {
			return
		}

		close(b.opened)

		for {
			select {
			case <-ctx.Done():
				return
			case <-b.cable:
				return
			case ev := <-b.presses:
				select {
				case events <- ev:
				case <-ctx.Done():
					return
				}
			}
		}
	}()

	return events
}

// ─── Who hears whom ──────────────────────────────────────────────────────────

func TestRoapiE2E_DeviceTalk(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		require.NoError(t, d.SendTone(talkFrames))
		assertAllHeard(t, n.onMesh(1, toneLevel), n.atHeadset(0))
		assert.Len(t, n.mesh.packets(1), talkFrames, "nothing is lost on the way to the mesh, and nothing added")
	})
}

func TestRoapiE2E_MeshTalk(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		n.mesh.talk(1, talkFrames)
		assertAllHeard(t, onRadio(d, toneLevel), n.atHeadset(0))
	})
}

func TestRoapiE2E_HeadsetTalk(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		n.headset.talk(talkFrames)
		assertAllHeard(t, n.onMesh(1, headsetLevel), onRadio(d, headsetLevel))
		assertOnlyTones(t, n.headset.heard())

		for _, hz := range sounds(d.Received()) {
			assert.False(t, isPitch(hz, startToneHz) || isPitch(hz, stopToneHz), "the device got a tone of %d Hz", hz)
		}
	})
}

func TestRoapiE2E_NobodyHearsThemselves(t *testing.T) {
	t.Run("device", func(t *testing.T) {
		onNode(t, withHeadset, func(t *testing.T, n *node) {
			d := n.connect(t)
			require.NoError(t, d.SendTone(talkFrames))
			pass(soon)

			played := len(sounds(n.headset.heard()))

			pass(soon)

			require.NotEmpty(t, n.mesh.packets(1))
			assert.Empty(t, d.Talks())
			assert.LessOrEqual(t, played, talkFrames+maxTail, "the headset hears the device's talk once")
			assert.Len(t, sounds(n.headset.heard()), played)
		})
	})

	t.Run("mesh", func(t *testing.T) {
		onNode(t, withHeadset, func(t *testing.T, n *node) {
			d := n.connect(t)
			n.mesh.talk(1, talkFrames)
			pass(soon)

			require.NotEmpty(t, d.Received())

			for group := 1; group <= 5; group++ {
				assert.Empty(t, n.mesh.packets(group), "talk group %d", group)
			}
		})
	})

	t.Run("headset", func(t *testing.T) {
		onNode(t, withHeadset, func(t *testing.T, n *node) {
			n.connect(t)
			n.headset.talk(talkFrames)
			pass(soon)

			require.NotEmpty(t, n.mesh.packets(1))
			assertOnlyTones(t, n.headset.heard())
		})
	})
}

func TestRoapiE2E_NodeSoundsStayOffTheRadio(t *testing.T) {
	t.Run("announcement of a talk group", func(t *testing.T) {
		onNode(t, withHeadset, func(t *testing.T, n *node) {
			d := n.connect(t)
			before := len(n.headset.heard())

			require.NoError(t, comms.Default().SelectTalkGroup(2, talkgroup.SourceRPC))
			pass(5 * time.Second)

			assert.NotEmpty(t, sounds(n.headset.heard()[before:]), "the node announces nothing")
			assert.Empty(t, d.Talks())
		})
	})

	t.Run("link alert", func(t *testing.T) {
		settings := withHeadset + `  linkAlerts:
    restoredAfterSeconds: 30
`

		onNode(t, settings, func(t *testing.T, n *node) {
			var peers atomic.Int32

			n.manager.Disable()
			n.manager.SetLinkProbe(comms.LinkProbe{Counts: func(time.Duration) (linkwatch.Counts, error) {
				return linkwatch.Counts{Neighbors: int(peers.Load()), Reachable: int(peers.Load())}, nil
			}})
			require.NoError(t, n.manager.Enable())
			pass(10 * frameTime)

			d := n.connect(t)

			pass(40 * time.Second) // without any other node

			before := len(n.headset.heard())

			peers.Store(1)
			pass(10 * time.Second)

			assert.NotEmpty(t, sounds(n.headset.heard()[before:]), "the node does not say that the link is back")
			require.NoError(t, d.Err(), "the radio could have heard it")
			assert.Empty(t, d.Talks())
		})
	})
}

// A node that hears no other node refuses the headset's button, if it is told to. The
// radio's voice still has somebody to reach: whoever wears the headset.
func TestRoapiE2E_DeviceTalksWithoutPeers(t *testing.T) {
	settings := withHeadset + `  linkAlerts:
    noPeersBlock: true
`

	onNode(t, settings, func(t *testing.T, n *node) {
		n.manager.Disable()
		n.manager.SetLinkProbe(comms.LinkProbe{Counts: func(time.Duration) (linkwatch.Counts, error) {
			return linkwatch.Counts{}, nil
		}})
		require.NoError(t, n.manager.Enable())
		pass(20 * time.Second)
		require.True(t, comms.Default().PTTBlockedNoPeers(), "the node does not block the button")

		d := n.connect(t)
		before := len(n.headset.heard())

		require.NoError(t, d.SendTone(talkFrames))
		assertAllHeard(t, n.onMesh(1, toneLevel), n.atHeadset(before))
		assert.Len(t, n.mesh.packets(1), talkFrames)
	})
}

// ─── Without a headset ───────────────────────────────────────────────────────

func TestRoapiE2E_NoHeadset(t *testing.T) {
	onNode(t, withoutHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		require.NoError(t, d.SendTone(talkFrames))
		assertAllHeard(t, n.onMesh(1, toneLevel))

		n.mesh.talk(1, talkFrames)
		assertAllHeard(t, onRadio(d, toneLevel))

		opened, missing := n.headset.counts()
		assert.Zero(t, opened, "the node leaves the sound card alone")
		assert.Zero(t, missing)
		assert.Empty(t, n.headset.heard())
		assert.False(t, n.headsetOn())
	})
}

func TestRoapiE2E_HeadsetPulledAndReplugged(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		talked := make(chan error, 1) // so that the talk can end when nobody waits for it

		require.True(t, n.headsetOn())

		go func() { talked <- d.SendTone(3 * talkFrames) }()

		pass(talkFrames * frameTime)
		n.headset.pull()
		require.NoError(t, <-talked, "the node stopped the talk")
		pass(soon)
		assert.Len(t, n.mesh.packets(1), 3*talkFrames)
		assert.False(t, n.headsetOn(), "pulled")

		// The worst moment: the node has just looked for the headset.
		within(t, time.Minute, func() bool {
			_, missing := n.headset.counts()

			return missing > 0
		}, "the node does not look for the headset")
		assert.False(t, n.headsetOn(), "after it was looked for")

		before := len(n.headset.heard())
		sent := len(n.mesh.packets(1))
		plugged := time.Now()

		n.headset.plugIn()
		within(t, 15*time.Second, func() bool {
			opened, _ := n.headset.counts()

			return opened == 2
		}, "the headset does not come back")
		pass(5 * frameTime) // the wearer hears the headset come on
		assert.True(t, n.headsetOn(), "back")
		n.headset.talk(talkFrames)
		assert.Less(t, time.Since(plugged), 15*time.Second+talkFrames*frameTime)
		assertAllHeard(t, onRadio(d, headsetLevel))
		assertOnlyTones(t, n.headset.heard()[before:])
		assert.GreaterOrEqual(t, len(n.mesh.packets(1))-sent, minHeard)

		// And the wearer hears the mesh again.
		before = len(n.headset.heard())
		n.mesh.talk(1, talkFrames)
		assertAllHeard(t, n.atHeadset(before))
	})
}

// A sound card can hang while it is opened. The bridge between the radio and the mesh goes
// on meanwhile.
func TestRoapiE2E_SoundCardThatHangs(t *testing.T) {
	const hang = 30 * time.Second

	onNode(t, withHeadset, func(t *testing.T, n *node) {
		n.manager.Disable()

		var opening atomic.Bool

		n.manager.UseBench(n.bench(func(in *audio.Init, slots []audio.PortSlot) (*audio.BroadcastEncoder, func(), error) {
			opening.Store(true)
			time.Sleep(hang) // fake time, as everything here

			return n.headset.openSound(in, slots)
		}))
		require.NoError(t, n.manager.Enable())
		synctest.Wait()
		require.True(t, opening.Load())

		opened, _ := n.headset.counts()
		d := n.connect(t)

		require.NoError(t, d.SendTone(talkFrames))
		assertAllHeard(t, n.onMesh(1, toneLevel))

		n.mesh.talk(1, talkFrames)
		assertAllHeard(t, onRadio(d, toneLevel))

		still, _ := n.headset.counts()
		require.Equal(t, opened, still, "the sound card is open, so the test has proven nothing")
	})
}

// ─── openmanetd stops ────────────────────────────────────────────────────────

func TestRoapiE2E_StopWhileTheMeshTalks(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		talked := make(chan struct{})

		go func() {
			defer close(talked)

			n.mesh.talk(1, 10*talkFrames)
		}()

		pass(talkFrames * frameTime)
		require.Len(t, d.Talks(), 1)
		require.False(t, d.Talks()[0].Ended)

		stopped := time.Now()

		n.manager.Disable()
		<-d.Done()

		assert.Less(t, time.Since(stopped), frameTime, "the radio stays keyed")
		assert.True(t, d.Talks()[0].Ended, "the device got no TalkEnd before the end of its session")
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(d.Err()), "%v", d.Err())
		<-talked
	})
}

func TestRoapiE2E_StopWhileTheDeviceTalks(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		talked := make(chan error, 1)

		go func() { talked <- d.SendTone(10 * talkFrames) }()

		pass(talkFrames * frameTime)

		sent := len(n.mesh.packets(1))
		require.NotZero(t, sent)

		n.manager.Disable()
		assert.LessOrEqual(t, len(n.mesh.packets(1))-sent, 1, "the talk went on after the stop")

		sent = len(n.mesh.packets(1))

		assert.Error(t, <-talked)
		pass(soon)
		assert.Len(t, n.mesh.packets(1), sent)
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(d.Err()), "%v", d.Err())
	})
}

// ─── A side that vanishes ────────────────────────────────────────────────────

// The node cannot see whether a device still reads. One that answers no heartbeat has to make
// room for the next, and its author is told why. One that answers stays, though nobody talks.
func TestRoapiE2E_DeviceThatDoesNotAnswer(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		d := n.connect(t, roapidevice.WithoutAnswers())
		began := time.Now()

		select {
		case <-d.Done():
		case <-time.After(time.Minute):
			require.Fail(t, "the session goes on")
		}

		assert.InDelta(t, 20, time.Since(began).Seconds(), 0.1)
		assert.ErrorContains(t, d.Err(), "deadline_exceeded: a heartbeat had no answer for 15 s: send each one back")

		next := n.connect(t)

		pass(5 * time.Minute)
		require.NoError(t, next.Err())
		require.NoError(t, next.SendTone(talkFrames))
	})
}

func TestRoapiE2E_DeviceKilled(t *testing.T) {
	for name, kill := range map[string]func(d *roapidevice.Device){
		"its program is killed": (*roapidevice.Device).Kill,
		"it loses power":        (*roapidevice.Device).CutPower,
	} {
		t.Run(name, func(t *testing.T) {
			onNode(t, withHeadset, func(t *testing.T, n *node) {
				d := n.connect(t)
				talked := make(chan struct{})

				go func() {
					defer close(talked)

					_ = d.SendTone(10 * talkFrames) // how it ends is the business of the node
				}()

				pass(talkFrames * frameTime)
				require.True(t, comms.Default().IsBroadcasting())
				kill(d)
				within(t, soon, func() bool { return !comms.Default().IsBroadcasting() }, "the node still transmits")

				sent := len(n.mesh.packets(1))

				pass(soon)
				assert.Len(t, n.mesh.packets(1), sent)
				<-talked
			})
		})
	}
}

func TestRoapiE2E_MeshCut(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		n.mesh.talk(1, talkFrames)

		talks := d.Talks()
		require.Len(t, talks, 1)
		require.False(t, talks[0].Ended)
		assert.EqualValues(t, 1, talks[0].Talkgroup)

		within(t, soon, func() bool { return d.Talks()[0].Ended }, "the device gets no TalkEnd")
		assert.Len(t, d.Talks(), 1)
	})
}

// ─── Talk groups ─────────────────────────────────────────────────────────────

func TestRoapiE2E_HelloSelectsTalkgroup(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		require.Equal(t, 1, comms.Default().ActiveTalkGroup())

		d := n.connect(t, roapidevice.WithTalkgroup(2))
		assert.EqualValues(t, 2, d.Ready().GetActiveTalkgroup())
		assert.Equal(t, 2, comms.Default().ActiveTalkGroup())

		require.NoError(t, d.SendTone(talkFrames))
		assert.Empty(t, n.mesh.packets(1))
		assertAllHeard(t, n.onMesh(2, toneLevel))
	})
}

func TestRoapiE2E_RefusedDeviceKeepsTalkgroup(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		first := n.connect(t)
		require.EqualValues(t, 1, first.Ready().GetActiveTalkgroup())

		_, err := n.dial(roapidevice.WithTalkgroup(2))
		assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err), "%v", err)
		pass(0)
		assert.Equal(t, 1, comms.Default().ActiveTalkGroup())
		assert.NoError(t, first.SendTone(1), "the first device stays connected")
	})
}

func TestRoapiE2E_CommsRestart(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		require.NoError(t, comms.Default().SelectTalkGroup(3, talkgroup.SourceRPC))

		d := n.connect(t)
		require.EqualValues(t, 3, d.Ready().GetActiveTalkgroup())

		// What the node does when somebody saves the settings.
		n.manager.Disable()
		require.NoError(t, n.manager.Enable())

		<-d.Done()
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(d.Err()), "%v", d.Err())

		readToken := func() (string, error) { return n.token.Token(), nil }
		again, err := roapidevice.Redial(t.Context(), "http://node:8087", readToken, n.throughMemory())
		require.NoError(t, err)
		t.Cleanup(again.Close)

		assert.EqualValues(t, 3, again.Ready().GetActiveTalkgroup())
	})
}

// A device that asks during a restart must not be told that comms is off, because its user
// would look for a setting that is wrong. It asks whenever there is no comms: before the new
// one has been told to start, and before that is ready.
func TestRoapiE2E_AsksDuringARestart(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		var asked int

		ask := func() {
			asked++

			_, err := n.dial()
			assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))
			assert.ErrorContains(t, err, "comms is starting")
		}

		n.manager.SetRoapiPrepare(func() error {
			ask()

			return n.token.Ensure()
		})

		for range 3 {
			n.manager.Disable()
			ask()
			require.NoError(t, n.manager.Enable())
			pass(frameTime)
			n.connect(t).Close()
		}

		assert.Equal(t, 6, asked)
	})
}

// The talk group that a device asked for is in the config file once it has stood for 3 s,
// and at the latest when comms stops. openmanetd comes back with it.
func TestRoapiE2E_TalkgroupOfHelloSurvivesARestart(t *testing.T) {
	for name, beforeTheStop := range map[string]func(t *testing.T, saved func() int){
		"saved after 3 s": func(t *testing.T, saved func() int) {
			pass(3*time.Second - frameTime)
			assert.Zero(t, saved(), "saved early")
			pass(2 * frameTime)
			assert.Equal(t, 3, saved())
		},
		"saved by the stop": func(t *testing.T, saved func() int) {
			assert.Zero(t, saved(), "saved early, so the stop proves nothing")
		},
	} {
		t.Run(name, func(t *testing.T) {
			onNode(t, withHeadset, func(t *testing.T, n *node) {
				path := filepath.Join(filepath.Dir(n.token.Path), "config.yml")
				readFile := func() *viper.Viper {
					v := viper.New()
					v.SetConfigFile(path)
					require.NoError(t, v.ReadInConfig())

					return v
				}
				saved := func() int { return readFile().GetInt("comms.roapi.talkgroup") }

				d := n.connect(t, roapidevice.WithTalkgroup(3))
				require.EqualValues(t, 3, d.Ready().GetActiveTalkgroup())
				beforeTheStop(t, saved)

				n.manager.Disable()
				<-d.Done()
				require.Equal(t, 3, saved())

				// A new openmanetd knows nothing but the file.
				token := &auth.TokenFile{Path: n.token.Path}
				second := comms.NewCommsManager(config.NewWithoutWatch(readFile()), zerolog.Nop(), nil)
				second.SetRoapiPrepare(token.Ensure)
				second.UseBench(n.bench(n.headset.openSound))
				require.NoError(t, second.Enable())
				t.Cleanup(second.Disable)
				synctest.Wait()

				readToken := func() (string, error) { return token.Token(), nil }
				again, err := roapidevice.Redial(t.Context(), "http://node:8087", readToken, n.throughMemory())
				require.NoError(t, err)
				t.Cleanup(again.Close)

				assert.EqualValues(t, 3, again.Ready().GetActiveTalkgroup())
			})
		})
	}
}

// ─── A real clock and a real connection ──────────────────────────────────────

// This test runs comms, the API server and the device on the real clock, over TCP. A busy
// machine delays all of them, so it only asks that voice gets through each way, however
// long that takes and however much of it is lost.
func TestRoapiE2E_RealClock(t *testing.T) {
	const (
		patience = 30 * time.Second
		enough   = 10 // frames
	)

	// frames returns how many frames of pcm hold the tone.
	frames := func(pcm []int16) int {
		found := 0

		for _, hz := range sounds(pcm) {
			for i := range talkFrames {
				if isPitch(hz, roapidevice.Pitch(i)) {
					found++

					break
				}
			}
		}

		return found
	}

	n, cfg := newNode(t, withHeadset)
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	n.serve(t, cfg, listener)
	require.Eventually(t, n.mesh.connected, patience, frameTime, "comms does not start")

	d, err := roapidevice.Dial(t.Context(), "http://"+listener.Addr().String(), n.token.Token())
	require.NoError(t, err)
	t.Cleanup(d.Close)

	// The node stops a talk whose audio is late, so the device may have to talk again.
	for began := time.Now(); frames(n.mesh.heard(1)) < enough; {
		require.Less(t, time.Since(began), patience, "the mesh does not hear the device")

		_ = d.SendTone(talkFrames)

		require.NoError(t, d.Err())
	}

	for began := time.Now(); frames(d.Received()) < enough; {
		require.Less(t, time.Since(began), patience, "the device does not hear the mesh")
		require.NoError(t, d.Err())
		n.mesh.talk(1, talkFrames)
	}
}
