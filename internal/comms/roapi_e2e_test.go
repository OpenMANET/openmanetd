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
// They run on fake time, so a slow machine does not change what they measure.

const (
	frameTime = 20 * time.Millisecond
	// talkFrames is the length of a talk, one second.
	talkFrames = 50
	// minHeard is how many frames of a talk have to arrive.
	minHeard = 48
	// soon is the limit for what has to end by itself.
	soon = 2 * time.Second
	// loud is the level from which on a frame is sound. The tone has 8000.
	loud = 1000

	startToneHz = 1000
	stopToneHz  = 600
)

const (
	withHeadset = `
meshNetInterface: lo
comms:
  enable: true
  controlSource: openvlm
  roapi:
    enable: true
`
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
	network *bufconn.Listener // to the API port
}

// onNode runs fn on fake time, with a node that has the given config file.
func onNode(t *testing.T, settings string, fn func(t *testing.T, n *node)) {
	t.Helper()

	synctest.Test(t, func(t *testing.T) {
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
			network: bufconn.Listen(1 << 16),
		}

		n.headset.plugIn()
		n.manager.SetRoapiPrepare(n.token.Ensure)
		n.manager.UseBench(comms.Bench{
			Button: n.headset.newButton, FindCard: n.headset.findCard, OpenSound: n.headset.openSound, Connect: n.mesh.connect,
		})

		require.NoError(t, n.manager.Enable())
		t.Cleanup(n.manager.Disable)
		n.serve(t, cfg)
		pass(10 * frameTime) // the headset is ready then

		fn(t, n)
	})
}

// serve runs the API server, which requires a login, as on a new node.
func (n *node) serve(t *testing.T, cfg *config.Config) {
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

		assert.ErrorIs(t, api.ApiServer.Serve(n.network), http.ErrServerClosed)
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

// assertHeard fails unless pcm begins, after any silence, with a talk of the tone that
// roapidevice.Tone makes.
func assertHeard(t *testing.T, who string, pcm []int16) {
	t.Helper()

	begin := 0
	for begin < len(pcm) && max(pcm[begin], -pcm[begin]) < loud {
		begin++
	}

	heard := pitches(pcm[begin:])
	heard = heard[:min(len(heard), talkFrames)]
	good := 0

	for _, hz := range heard {
		if isPitch(hz, roapidevice.ToneHz) {
			good++
		}
	}

	assert.GreaterOrEqual(t, good, minHeard, "%s heard %v", who, heard)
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
// can tell apart, and then around it in steps of 1 Hz.
func pitch(frame []int16) int {
	peak := int16(0)
	for _, sample := range frame {
		peak = max(peak, sample, -sample)
	}

	if peak < loud {
		return 0
	}

	best, most := 0, 0.0
	scan := func(from, to, step int) {
		for hz := from; hz <= to; hz += step {
			if p := power(frame, hz); p > most {
				best, most = hz, p
			}
		}
	}

	scan(25, audiopool.SampleRate/2, 25)
	scan(best-24, best+24, 1)

	return best
}

// power is the Goertzel algorithm: how strong one frequency is in a frame.
func power(frame []int16, hz int) float64 {
	turn := 2 * math.Cos(2*math.Pi*float64(hz)/float64(audiopool.SampleRate))

	var last, before float64
	for _, sample := range frame {
		last, before = float64(sample)+turn*last-before, last
	}

	return last*last + before*before - turn*last*before
}

// ─── The mesh ────────────────────────────────────────────────────────────────

// fakeMesh is the mesh around the node, with one other node on it that can talk.
type fakeMesh struct {
	t *testing.T

	mu     sync.Mutex // protects groups
	groups []*meshGroup
}

// meshGroup is one talk group. It is the socket that the node sends to.
type meshGroup struct {
	deliver func(from netip.AddrPort, packet []byte) // to the node

	mu   sync.Mutex // protects sent
	sent [][]byte   // the packets from the node
}

// connect puts the mesh in the place of the node's sockets.
func (m *fakeMesh) connect(rt *comms.CommsRuntime) {
	var groups []*meshGroup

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

// Write takes a packet from the node. A node also gets back what it sends itself.
func (g *meshGroup) Write(packet []byte) (int, error) {
	packet = append([]byte(nil), packet...)

	g.mu.Lock()
	g.sent = append(g.sent, packet)
	g.mu.Unlock()

	g.deliver(netip.MustParseAddrPort("127.0.0.1:5004"), packet)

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
			Header:  pionrtp.Header{Version: 2, SequenceNumber: uint16(65_500 + i), SSRC: 7}, // wraps around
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
		pass(soon)

		assertHeard(t, "the mesh", n.mesh.heard(1))
		assert.Len(t, n.mesh.packets(1), talkFrames, "nothing is lost on the way to the mesh, and nothing added")
		assertHeard(t, "the headset", n.headset.heard())
	})
}

func TestRoapiE2E_MeshTalk(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		n.mesh.talk(1, talkFrames)
		pass(soon)

		assertHeard(t, "the device", d.Received())
		assertHeard(t, "the headset", n.headset.heard())
	})
}

func TestRoapiE2E_HeadsetTalk(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		n.headset.talk(talkFrames)
		pass(soon)

		assertHeard(t, "the mesh", n.mesh.heard(1))
		assertHeard(t, "the device", d.Received())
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

			require.NotEmpty(t, n.mesh.packets(1))
			assert.Empty(t, d.Talks())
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

// ─── Without a headset ───────────────────────────────────────────────────────

func TestRoapiE2E_NoHeadset(t *testing.T) {
	onNode(t, withoutHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		require.NoError(t, d.SendTone(talkFrames))
		pass(soon)
		assertHeard(t, "the mesh", n.mesh.heard(1))

		n.mesh.talk(1, talkFrames)
		pass(soon)
		assertHeard(t, "the device", d.Received())

		opened, missing := n.headset.counts()
		assert.Zero(t, opened, "the node leaves the sound card alone")
		assert.Zero(t, missing)
		assert.Empty(t, n.headset.heard())
	})
}

func TestRoapiE2E_HeadsetPulledAndReplugged(t *testing.T) {
	onNode(t, withHeadset, func(t *testing.T, n *node) {
		d := n.connect(t)
		talked := make(chan error, 1) // so that the talk can end when nobody waits for it

		go func() { talked <- d.SendTone(3 * talkFrames) }()

		pass(talkFrames * frameTime)
		n.headset.pull()
		require.NoError(t, <-talked, "the node stopped the talk")
		pass(soon)
		assert.Len(t, n.mesh.packets(1), 3*talkFrames)

		// The worst moment: the node has just looked for the headset.
		within(t, time.Minute, func() bool {
			_, missing := n.headset.counts()

			return missing > 0
		}, "the node does not look for the headset")

		before := len(n.headset.heard())
		sent := len(n.mesh.packets(1))
		plugged := time.Now()

		n.headset.plugIn()
		within(t, 15*time.Second, func() bool {
			opened, _ := n.headset.counts()

			return opened == 2
		}, "the headset does not come back")
		pass(5 * frameTime) // the wearer hears the headset come on
		n.headset.talk(talkFrames)
		assert.Less(t, time.Since(plugged), 15*time.Second+talkFrames*frameTime)
		pass(soon)

		assertOnlyTones(t, n.headset.heard()[before:])
		assertHeard(t, "the device", d.Received())
		assert.GreaterOrEqual(t, len(n.mesh.packets(1))-sent, minHeard)
	})
}

// ─── A side that vanishes ────────────────────────────────────────────────────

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
		assertHeard(t, "talk group 2", n.mesh.heard(2))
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
