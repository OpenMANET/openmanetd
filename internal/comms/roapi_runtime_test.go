package comms

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openmanet/openmanetd/internal/comms/announce"
	"github.com/openmanet/openmanetd/internal/comms/control"
	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/openmanet/openmanetd/internal/comms/talkgroup"
	"github.com/openmanet/openmanetd/internal/config"
)

// These tests run ROAPI the way a node does: through Start and Run, with the real engine,
// jitter buffers and encoders. Only the headset and the network are fakes.

// ─── helpers ─────────────────────────────────────────────────────────────────

// runningNode is comms after Start has reached Run.
type runningNode struct {
	*fakeHeadset
	svc     *Service
	readers []*fakeReader
	cancel  context.CancelFunc
	done    chan struct{} // closed when Start has returned
	err     error         // what Start returned; read after done

	// atClose runs when Start closes the network of the first talk group, the first thing
	// it does after Run.
	atClose func()
}

// receivingGroups returns the five talk groups of the plan, with the first one on, and
// without the sockets for sending. The system gives each of those any free port, now and
// then that of a talk group, and then the receiver of that group cannot open.
func receivingGroups() []McastPortConfig {
	groups := make([]McastPortConfig, 0, 5)

	for i, tg := range config.GetMulticastTalkGroups() {
		on := i == 0
		groups = append(groups, McastPortConfig{
			Address: tg.Address, Port: tg.Port, Receive: true, InitSendEnabled: &on, InitReceiveEnabled: &on,
		})
	}

	return groups
}

// oneWayGroups returns two talk groups, one that receives and one that sends, which is on.
// Built in this order, the sockets cannot get in each other's way, see receivingGroups.
func oneWayGroups() []McastPortConfig {
	groups := receivingGroups()[:2]
	on, off := true, false
	groups[0].InitSendEnabled = &off
	groups[1].Receive, groups[1].Send, groups[1].InitSendEnabled = false, true, &on

	return groups
}

// newRoapiHeadset is newFakeHeadset with a config that Start accepts, and ROAPI on.
func newRoapiHeadset(t *testing.T) *fakeHeadset {
	t.Helper()

	h := newFakeHeadset(t)
	h.cfg.Enable = true
	h.cfg.RoapiEnable = true
	h.cfg.Iface = "lo"
	h.cfg.McastPorts = receivingGroups()
	h.cfg.detectALSACardFn = func() {
		h.step("card detected")
		assert.NoError(t, os.Setenv("ALSA_CARD", "1")) // unsetALSACard puts it back
	}

	return h
}

// startNode runs Start with the five talk groups of the plan, and puts a fake network
// under it just before Run. Then it calls beforeRun, if there is one, still on the
// goroutine of Start. Only for use in a synctest bubble.
func startNode(t *testing.T, h *fakeHeadset, beforeRun func(n *runningNode)) *runningNode {
	t.Helper()

	if !slices.Contains([]string{"", defaultCtrlSrc, defaultControlSourceNanoPTT}, h.cfg.ControlSource) {
		h.cfg.eventSourceFn = nil // the fake button belongs to a headset
	}

	ctx, cancel := context.WithCancel(t.Context())
	n := &runningNode{fakeHeadset: h, cancel: cancel, done: make(chan struct{}), atClose: func() {}}
	ready := make(chan struct{})

	// Start asks this last before Run.
	h.cfg.gpioSelectorSupportedFn = func() bool {
		n.svc = Default()
		if n.svc.Rt.radio != nil {
			h.rt = n.svc.Rt
		}

		for i, pc := range n.svc.Rt.Ports {
			reader := &fakeReader{fakeChanReader: newFakeChanReader(), onClose: func() {
				if i == 0 {
					n.atClose()
				}
			}}
			n.readers = append(n.readers, reader)

			assert.NoError(t, pc.Receiver.Swap(reader).Close())
			pc.RTPSess = &mockRTPSender{}
		}

		if beforeRun != nil {
			beforeRun(n)
		}

		close(ready)

		return false
	}

	go func() {
		defer close(n.done)

		n.err = h.cfg.Start(ctx)
	}()

	t.Cleanup(n.stop)

	select {
	case <-ready:
	case <-n.done:
		require.FailNow(t, "Start returned early", "%v", n.err)
	}

	synctest.Wait()

	return n
}

// startSlowNode is startNode for a node whose network takes a second for each packet, and
// the engine with it. It has no headset, whose loop would wait for the packet on a mutex,
// and then the clock of the bubble stands still.
func startSlowNode(t *testing.T) *runningNode {
	t.Helper()

	h := newRoapiHeadset(t)
	h.next(fakeButton{absent: true})

	return startNode(t, h, func(n *runningNode) {
		n.svc.Rt.Ports[0].RTPSess = &fakeHookSender{onSend: func([]byte) { time.Sleep(time.Second) }}
	})
}

// stop ends comms and returns when Start has.
func (n *runningNode) stop() {
	n.cancel()
	<-n.done
	assert.NoError(n.t, n.err)
	assert.Nil(n.t, Default())
}

// running reports whether Start has not returned.
func (n *runningNode) running() bool {
	synctest.Wait()

	select {
	case <-n.done:
		return false
	default:
		return true
	}
}

// sent returns how many packets have left for each talk group.
func (n *runningNode) sent() []int {
	synctest.Wait()

	var sent []int

	for _, pc := range n.svc.Rt.Ports {
		sender := pc.RTPSess.(*mockRTPSender)

		sender.mu.Lock()
		sent = append(sent, len(sender.Payloads))
		sender.mu.Unlock()
	}

	return sent
}

// talker returns another node on the mesh that talks in the talk group of the port at
// index i.
func (n *runningNode) talker(i int) *meshTalker {
	return &meshTalker{t: n.t, enc: newOpusEncoder(n.t), reader: n.readers[i].fakeChanReader, seq: 65500}
}

// roapiDevice is a device connected to a running node, with a reader that stays until the
// session has ended.
type roapiDevice struct {
	radioClient
	ended chan struct{} // closed when the session has ended and everything was read
	err   error         // why it ended; read after ended
}

// connectTo connects a device to engine.
func connectTo(t *testing.T, engine *roapi.Engine) *roapiDevice {
	t.Helper()

	session, err := engine.Connect(roapi.Device{Name: "test"})
	require.NoError(t, err)

	d := &roapiDevice{radioClient: radioClient{session: session}, ended: make(chan struct{})}

	go func() {
		defer close(d.ended)

		for {
			m, nextErr := session.Next(t.Context())
			if nextErr != nil {
				d.err = nextErr

				return
			}

			m.Release()
			m.PCM = nil

			if m.Kind != roapi.KindHeartbeat {
				d.mu.Lock()
				d.log = append(d.log, m)
				d.mu.Unlock()
			}
		}
	}()

	t.Cleanup(func() { <-d.ended }) // t.Context is done by then

	session.Activate()

	return d
}

// connect connects a device to the node. Only for use in a synctest bubble.
func (n *runningNode) connect() *roapiDevice {
	n.t.Helper()

	d := connectTo(n.t, n.svc.Roapi())

	synctest.Wait()

	return d
}

// ask starts a talk and returns the answer. Only for use in a synctest bubble.
func (d *roapiDevice) ask(t *testing.T, id uint32) roapi.NodeMessage {
	t.Helper()
	d.take()
	d.deliver(t, roapi.DeviceMessage{Kind: roapi.KindTalkStart, TalkID: id})

	log := d.take()
	require.Len(t, log, 1)
	require.Equal(t, roapi.KindTalkResult, log[0].Kind)

	return log[0]
}

// speak sends n frames of the talk, as fast as they are spoken.
func (d *roapiDevice) speak(t *testing.T, id uint32, n int) {
	t.Helper()

	for i := range n {
		d.deliver(t, roapi.DeviceMessage{Kind: roapi.KindAudio, TalkID: id, Sequence: uint32(i), PCM: deviceBytes()})
		time.Sleep(frameDuration)
	}
}

// why returns why the session ended. Only for use in a synctest bubble, where a session
// that never ends fails the test.
func (d *roapiDevice) why() error {
	<-d.ended

	return d.err
}

// groupsOn returns the talk groups that are on, separately for each direction.
func groupsOn(rt *CommsRuntime) (send, receive []int) {
	for i, pc := range rt.Ports {
		if pc.SendEnabled.Load() {
			send = append(send, i+1)
		}

		if pc.ReceiveEnabled.Load() {
			receive = append(receive, i+1)
		}
	}

	return send, receive
}

// aboutRoapi returns the messages above debug level that name Radio over API, each after
// its level.
func aboutRoapi(lines []map[string]any) []string {
	var about []string

	for _, line := range aboveDebug(lines) {
		if strings.Contains(line, "Radio over API") {
			about = append(about, line)
		}
	}

	return about
}

// ─── When ROAPI runs ─────────────────────────────────────────────────────────

func TestRoapiActive(t *testing.T) {
	for _, tt := range []struct {
		src       string
		enable    bool
		bluetooth bool
		want      bool
		optional  bool
	}{
		{src: defaultCtrlSrc, enable: true, want: true, optional: true},
		{src: defaultControlSourceNanoPTT, enable: true, want: true, optional: true},
		{src: controlSourceNone, enable: true, want: true}, // it has no headset
		{src: controlSourceROIP, enable: true},
		{src: controlSourceWeb, enable: true},
		{src: defaultCtrlSrc, enable: true, bluetooth: true},
		{src: defaultCtrlSrc},
		{src: controlSourceNone},
	} {
		cfg := &CommsConfig{ControlSource: tt.src, RoapiEnable: tt.enable, EnableBluetoothPtt: tt.bluetooth}

		assert.Equal(t, tt.want, cfg.roapiActive(), "%+v", tt)
		assert.Equal(t, tt.optional, cfg.headsetOptional(), "%+v", tt)
	}
}

func TestRoapi_Off(t *testing.T) {
	for _, src := range []string{
		defaultCtrlSrc, defaultControlSourceNanoPTT, controlSourceNone, controlSourceROIP, controlSourceWeb,
		controlSourceBS22, controlSourceBlueALSAXEvent,
	} {
		t.Run(src, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := &headsetLog{}
				saver := &fakeSaver{}
				svc := newSelectTestService(t, 3)
				cfg, rt := svc.Cfg, svc.Rt

				cfg.Log = zerolog.New(logs)
				cfg.ControlSource = src
				cfg.RoapiTalkgroup = 3
				cfg.SaveRoapiTalkgroup = saver.save
				cfg.RoapiPrepare = func() error {
					t.Error("prepared")

					return nil
				}
				cfg.eventSourceFn = func(zerolog.Logger) (control.EventSource, error) {
					t.Error("runHeadset runs")

					return control.NewIdleSource(), nil
				}

				rt.Ports[0].SendEnabled.Store(true)
				rt.Ports[0].ReceiveEnabled.Store(true)

				cfg.prepareRoapi()
				require.NoError(t, cfg.setUpRoapi(rt))
				cfg.seedActiveChannel(rt)
				stopSaving := cfg.saveSelections(rt)

				assert.Nil(t, svc.Roapi())
				assert.Nil(t, rt.radio)
				assert.Nil(t, rt.deviceConnected)
				assert.Equal(t, 1, svc.ActiveTalkGroup(), "the saved talk group belongs to ROAPI")

				for _, pc := range rt.Ports {
					assert.Nil(t, pc.radioJitter)
					assert.Nil(t, pc.radioDecoder)
				}

				require.NoError(t, svc.SelectTalkGroup(2, talkgroup.SourceRPC))
				time.Sleep(time.Minute)
				stopSaving()
				assert.Empty(t, saver.take())
				require.NoError(t, svc.SelectTalkGroup(1, talkgroup.SourceRPC))

				// Without ROAPI, Run ends when the button is lost.
				events := make(chan control.PTTEvent)
				close(events)
				cfg.Run(t.Context(), rt, &mockEventSource{ch: events})

				assert.Empty(t, aboutRoapi(logs.take(t)))
			})
		})
	}
}

// A control source without ROAPI starts as if the setting were off, and says so once.
func TestRoapi_NotAvailable(t *testing.T) {
	const warning = "warn: comms: Radio over API is on, but it does not work with this control source"

	for _, tt := range []struct {
		name   string
		enable bool
		want   []string
	}{
		{name: "off", enable: false, want: nil},
		{name: "on", enable: true, want: []string{warning}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := &headsetLog{}
				saver := &fakeSaver{}
				h := newRoapiHeadset(t)
				h.cfg.Log = zerolog.New(logs)
				h.cfg.RoapiEnable = tt.enable
				h.cfg.RoapiTalkgroup = 3
				h.cfg.SaveRoapiTalkgroup = saver.save
				h.cfg.ControlSource = controlSourceROIP
				h.cfg.ROIPVOXThreshold = 0.1 // or the source looks for a HID device
				h.cfg.Loopback = true
				h.cfg.RoapiPrepare = func() error {
					t.Error("prepared")

					return nil
				}

				n := startNode(t, h, nil)

				assert.Nil(t, n.svc.Roapi())
				assert.Nil(t, n.svc.Rt.radio)
				assert.True(t, n.svc.Cfg.Loopback)
				assert.Equal(t, []string{"card detected", "mixer set", "sound opens"}, h.takeNames())
				assert.NotNil(t, n.svc.Rt.audioCleanup)
				assert.True(t, n.running())
				assert.Equal(t, tt.want, aboutRoapi(logs.take(t)))
				assert.Equal(t, 1, n.svc.ActiveTalkGroup(), "the saved talk group belongs to ROAPI")

				require.NoError(t, n.svc.SelectTalkGroup(2, talkgroup.SourceRPC))
				time.Sleep(time.Minute)
				n.stop()
				assert.Empty(t, saver.take())
			})
		})
	}
}

// With its own packets the node would play the device its own voice.
func TestRoapi_LoopbackForcedOff(t *testing.T) {
	for _, tt := range []struct {
		src      string
		enable   bool
		loopback bool
		want     bool
	}{
		{src: defaultCtrlSrc, enable: true, loopback: true, want: false},
		{src: controlSourceNone, enable: true, loopback: true, want: false},
		{src: defaultCtrlSrc, enable: true, loopback: false, want: false},
		{src: controlSourceROIP, enable: true, loopback: true, want: true},
		{src: defaultCtrlSrc, enable: false, loopback: true, want: true},
	} {
		cfg := &CommsConfig{ControlSource: tt.src, RoapiEnable: tt.enable, Loopback: tt.loopback}
		cfg.applyDefaults()

		assert.Equal(t, tt.want, cfg.Loopback, "%+v", tt)
	}
}

func TestRoapi_IgnoresOwnPackets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newRoapiHeadset(t)
		h.cfg.Loopback = true
		n := startNode(t, h, nil)

		n.readers[0].packets <- mockPacket{data: []byte("own"), src: netip.MustParseAddrPort("127.0.0.1:5004")}

		synctest.Wait()

		assert.Equal(t, int64(1), n.svc.Rt.Ports[0].RxLoopback.Load())
		assert.False(t, n.svc.Rt.RemoteRxActive.Load())
	})
}

// Without a limit, one talk could keep everybody else off for good.
func TestRoapi_AlwaysHasATalkLimit(t *testing.T) {
	for _, tt := range []struct {
		enable    bool
		set, want time.Duration
	}{
		{enable: true, set: 0, want: config.DefaultCommsRoapiMaxTalk},
		{enable: true, set: -1, want: config.DefaultCommsRoapiMaxTalk},
		{enable: true, set: 1, want: 1},
		{enable: false, set: 0, want: 0},
	} {
		cfg := &CommsConfig{RoapiEnable: tt.enable, RoapiMaxTalk: tt.set}
		cfg.applyDefaults()

		assert.Equal(t, tt.want, cfg.RoapiMaxTalk, "%+v", tt)
	}
}

func TestNewComms_Roapi(t *testing.T) {
	errSave, errPrepare := errors.New("save"), errors.New("prepare")

	cfg := NewComms(CommsConfig{
		RoapiEnable:        true,
		RoapiTalkgroup:     3,
		SaveRoapiTalkgroup: func(int) error { return errSave },
		RoapiPrepare:       func() error { return errPrepare },
	})

	assert.True(t, cfg.RoapiEnable)
	assert.Equal(t, 3, cfg.RoapiTalkgroup)
	assert.Equal(t, errSave, cfg.SaveRoapiTalkgroup(1))
	assert.Equal(t, errPrepare, cfg.RoapiPrepare())
}

func TestService_Roapi(t *testing.T) {
	var missing *Service

	assert.Nil(t, missing.Roapi())
	assert.Nil(t, (&Service{}).Roapi())
	assert.Nil(t, (&Service{Rt: &CommsRuntime{}}).Roapi())

	engine := roapi.New(roapi.Deps{})
	assert.Same(t, engine, (&Service{Rt: &CommsRuntime{Roapi: engine}}).Roapi())
}

// ─── Starting ────────────────────────────────────────────────────────────────

func TestRoapi_PrepareFailureIsNotFatal(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want []string
	}{
		{name: "works"},
		{
			name: "fails", err: errors.New("no space left"),
			want: []string{"error: comms: the access token for Radio over API could not be prepared; devices are refused while sign-in is required"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := &headsetLog{}
				calls := 0
				h := newRoapiHeadset(t)
				h.cfg.Log = zerolog.New(logs)
				h.cfg.RoapiPrepare = func() error {
					calls++

					assert.Nil(t, Default(), "nobody can ask for the token before it is there")

					return tt.err
				}

				n := startNode(t, h, nil)

				assert.Equal(t, 1, calls)
				assert.True(t, n.connect().ask(t, 1).Granted, "comms runs all the same")

				lines := logs.take(t)
				assert.Equal(t, tt.want, aboutRoapi(lines))

				if tt.err != nil {
					i := slices.IndexFunc(lines, func(line map[string]any) bool { return line["level"] == "error" })
					assert.Equal(t, "no space left", lines[i]["error"])
				}
			})
		})
	}
}

// From SetDefault on, the RPC and the web UI ask the service from goroutines of their own.
// The race detector sees when anything that they read is written later.
func TestRoapi_CompleteFromTheFirstMoment(t *testing.T) {
	for range 10 { // because they have to look at the right moment
		synctest.Test(t, func(t *testing.T) {
			h := newRoapiHeadset(t)
			h.cfg.LinkProbe = (&fakeLinkProbe{}).linkProbe()
			h.cfg.LinkAlerts = cfgWithSettings(linkAlertsOn()).LinkAlerts // or nobody asks for the device

			go func() {
				for t.Context().Err() == nil {
					if svc := Default(); svc != nil {
						assert.NotNil(t, svc.Roapi())
						svc.PTTBlockedNoPeers()

						return
					}

					runtime.Gosched()
				}
			}()

			startNode(t, h, nil)
		})
	}
}

// The real Start with real sockets and no headset. Without ROAPI, the same node does not
// start.
func TestRoapi_StartsWithoutHeadset(t *testing.T) {
	newConfig := func(t *testing.T, src string) *CommsConfig {
		t.Helper()

		return &CommsConfig{
			Log: zerolog.Nop(), Enable: true, Iface: "lo", ControlSource: src, McastPorts: oneWayGroups(),
			NanoPTTDevicePath: filepath.Join(t.TempDir(), "*"), // no button there
			startHardwareAudioFn: func(*CommsRuntime) (func(), error) {
				return nil, errors.New("no sound card")
			},
			detectALSACardFn:  func() { t.Error("a card was looked for before there was a button") },
			AudioMixerStartup: func(*zerolog.Logger) { t.Error("levels were set without a sound card") },
		}
	}

	for _, src := range []string{defaultCtrlSrc, defaultControlSourceNanoPTT, controlSourceNone} {
		t.Run(src, func(t *testing.T) {
			unsetALSACard(t)

			ready := make(chan struct{})
			cfg := newConfig(t, src)
			cfg.RoapiEnable = true
			cfg.gpioSelectorSupportedFn = func() bool {
				close(ready)

				return false
			}

			if src == defaultCtrlSrc { // its button would be looked for on the USB of this computer
				cfg.eventSourceFn = func(log zerolog.Logger) (control.EventSource, error) {
					return &fakeButton{
						log: log, step: func(string) {}, absent: true,
						opened: make(chan struct{}), volume: make(chan control.AuxEvent),
					}, nil
				}
			}

			done, stop := runStart(t, cfg)

			select {
			case <-ready:
			case err := <-done:
				require.FailNow(t, "Start returned early", "%v", err)
			}

			device := connectTo(t, Default().Roapi())
			device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindTalkStart, TalkID: 1})

			require.Eventually(t, func() bool { return Default().Rt.transmitting() == talkerDevice },
				5*time.Second, time.Millisecond)

			stop()
			<-device.ended
			assert.ErrorIs(t, device.err, roapi.ErrStopped)
		})
	}

	t.Run("nanoptt without ROAPI", func(t *testing.T) {
		cfg := newConfig(t, defaultControlSourceNanoPTT)
		cfg.detectALSACardFn, cfg.AudioMixerStartup = nil, nil

		done, _ := runStart(t, cfg)
		assert.ErrorContains(t, <-done, "comms: failed to build event source: ")
	})
}

// runStart runs Start and returns what will tell its result, and a function that ends it.
func runStart(t *testing.T, cfg *CommsConfig) (done <-chan error, stop func()) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1) // so that Start can end when nobody asks
	ended := make(chan struct{})

	go func() {
		defer close(ended)

		result <- cfg.Start(ctx)
	}()

	stop = func() {
		svc := Default()

		cancel()
		<-ended

		// Start leaves the sockets for sending to the garbage collector. Until it runs, they
		// could take the port of a talk group from the next start.
		if svc != nil {
			for _, pc := range svc.Rt.Ports {
				pc.closePartial()
			}
		}
	}
	t.Cleanup(stop)

	return result, stop
}

// Only runHeadset opens the headset, once, and it has closed it before the network goes.
func TestRoapi_HeadsetIsOpenedByItsLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newRoapiHeadset(t)
		n := startNode(t, h, func(n *runningNode) {
			assert.Empty(t, h.takeSteps(), "Start opened something itself")
			assert.Nil(t, n.svc.Rt.audioCleanup)
			assert.Nil(t, n.svc.Rt.Broadcast())
		})

		h.requirePresent()
		assert.Equal(t, []string{"source built", "button open", "card detected", "sound opens", "mixer set"}, h.takeNames())
		assert.Nil(t, n.svc.Rt.audioCleanup, "Start would close the sound card a second time")

		n.stop()
		assert.Equal(t, []string{"button closed", "sound closed"}, h.takeNames())
	})
}

func TestRoapi_None(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newRoapiHeadset(t)
		h.cfg.ControlSource = controlSourceNone
		n := startNode(t, h, nil)
		device := n.connect()

		assert.True(t, device.ask(t, 1).Granted)
		device.speak(t, 1, 10)

		assert.Equal(t, []int{10, 0, 0, 0, 0}, n.sent())
		assert.False(t, n.svc.Rt.radio.headsetOn.Load())
		assert.True(t, n.running())
		assert.Empty(t, h.takeSteps(), "there is no headset to open")
	})
}

// ─── What the engine is connected to ─────────────────────────────────────────

func TestRoapi_DeviceToMesh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := startNode(t, newRoapiHeadset(t), nil)
		device := n.connect()

		require.True(t, device.ask(t, 1).Granted)
		assert.Equal(t, talkerDevice, n.svc.Rt.transmitting())

		device.speak(t, 1, 10)
		assert.Equal(t, []int{10, 0, 0, 0, 0}, n.sent())

		require.NoError(t, n.svc.SelectTalkGroup(2, talkgroup.SourceRPC))
		device.speak(t, 1, 5)
		assert.Equal(t, []int{10, 5, 0, 0, 0}, n.sent())

		device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindTalkEnd, TalkID: 1})
		synctest.Wait()
		assert.Equal(t, talkerNobody, n.svc.Rt.transmitting())
		assert.False(t, n.svc.Rt.Broadcasting.Load())
	})
}

func TestRoapi_CanSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := startNode(t, newRoapiHeadset(t), nil)
		device := n.connect()

		require.NoError(t, n.svc.EnableTalkGroupSend(0, false))
		answer := device.ask(t, 1)
		assert.False(t, answer.Granted)
		assert.Equal(t, roapi.ReasonNotPermitted, answer.Reason)

		require.NoError(t, n.svc.EnableTalkGroupSend(4, true))
		assert.True(t, device.ask(t, 2).Granted)
	})
}

// Sending is turned off for one talk group after the other while someone talks.
func TestRoapi_SendingTurnedOff(t *testing.T) {
	// Without the last group nobody hears the device, so its talk ends.
	t.Run("the device talks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			n := startNode(t, newRoapiHeadset(t), nil)
			device := n.connect()

			require.NoError(t, n.svc.EnableTalkGroupSend(4, true))
			require.True(t, device.ask(t, 1).Granted)

			require.NoError(t, n.svc.EnableTalkGroupSend(0, false))
			device.speak(t, 1, 5)
			assert.Equal(t, []int{0, 0, 0, 0, 5}, n.sent())
			assert.Empty(t, device.take())

			require.NoError(t, n.svc.EnableTalkGroupSend(4, false))
			time.Sleep(frameDuration)
			assert.Equal(t, []roapi.NodeMessage{
				{Kind: roapi.KindTalkStopped, TalkID: 1, Reason: roapi.ReasonNotPermitted},
			}, device.take())
			assert.Equal(t, talkerNobody, n.svc.Rt.transmitting())
			assert.False(t, n.svc.Rt.Broadcasting.Load())

			assert.Equal(t, roapi.ReasonNotPermitted, device.ask(t, 2).Reason)
		})
	})

	// The headset keeps its transmission until the button is released, as without ROAPI.
	// The device is on the radio and hears it only while the mesh could.
	t.Run("the headset talks", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newRoapiHeadset(t)
			h.useRealAudio()
			n := startNode(t, h, nil)
			h.requirePresent()

			device := n.connect()
			mic := n.svc.Rt.Broadcast()

			say := func() { // every Start of the microphone captures one frame
				for range 15 {
					require.NoError(t, mic.Start())
					time.Sleep(frameDuration)
				}
			}

			h.press(control.PTTDown)
			say()
			require.Equal(t, 15, count(device.take(), roapi.KindAudio))

			sent := n.sent()

			require.NoError(t, n.svc.EnableTalkGroupSend(0, false))
			say()

			assert.Equal(t, talkerHeadset, n.svc.Rt.transmitting())
			assert.True(t, n.svc.Rt.Broadcasting.Load())
			assert.Equal(t, sent, n.sent())

			log := device.take()
			require.Len(t, log, 1)
			assert.Equal(t, roapi.KindTalkEnd, log[0].Kind)

			require.NoError(t, n.svc.EnableTalkGroupSend(0, true))
			say()

			log = device.take()
			assert.Equal(t, 1, count(log, roapi.KindTalkStart), "it goes on as a new talk")
			assert.Equal(t, 15, count(log, roapi.KindAudio))

			h.press(control.PTTUp)
			assert.Equal(t, talkerNobody, n.svc.Rt.transmitting())
		})
	})
}

// SelectTalkGroup turns the old talk group off before it turns the new one on. If the engine
// saw the moment in between, it would refuse a talk, or end the one that goes on.
func TestRoapi_WaitsForAGroupChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := startNode(t, newRoapiHeadset(t), nil)
		device := n.connect()

		// What SelectTalkGroup does, only slower. No timer runs while the engine waits for
		// a mutex, so the test cannot sleep here.
		n.svc.Rt.selectMu.Lock()
		n.svc.Rt.Ports[0].SendEnabled.Store(false)
		device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindTalkStart, TalkID: 1})

		for range 100000 {
			runtime.Gosched()
		}

		n.svc.Rt.Ports[1].SendEnabled.Store(true)
		n.svc.Rt.selectMu.Unlock()

		log := device.take()
		require.Len(t, log, 1)
		assert.True(t, log[0].Granted)
	})
}

// The device hears each talk group, and cannot talk meanwhile.
func TestRoapi_MeshToDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := startNode(t, newRoapiHeadset(t), nil)
		device := n.connect()

		for i := range n.readers {
			require.NoError(t, n.svc.SelectTalkGroup(i+1, talkgroup.SourceRPC))
			device.take()

			mesh := n.talker(i)
			for range 20 {
				mesh.say(loud)
				time.Sleep(frameDuration)
			}

			log := device.take()
			require.Equal(t, 1, count(log, roapi.KindTalkStart), "group %d", i+1)
			assert.Equal(t, i+1, log[0].Talkgroup)
			assert.Greater(t, count(log, roapi.KindAudio), 10, "group %d", i+1)

			answer := device.ask(t, 1)
			assert.False(t, answer.Granted)
			assert.Equal(t, roapi.ReasonBusy, answer.Reason)

			time.Sleep(time.Second)
		}
	})
}

// Someone on the mesh is talking, but the device does not hear it yet.
func TestRoapi_MeshBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := startNode(t, newRoapiHeadset(t), nil)
		device := n.connect()

		n.talker(0).say(loud)
		assert.Empty(t, device.take())
		assert.Equal(t, roapi.ReasonBusy, device.ask(t, 1).Reason)
	})
}

func TestRoapi_HeadsetAndDevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newRoapiHeadset(t)
		h.useRealAudio()
		n := startNode(t, h, nil)
		h.requirePresent()

		device := n.connect()
		mic := n.svc.Rt.Broadcast()

		// The headset talks: the device hears it, and may not talk. Every Start of the
		// microphone captures one frame.
		h.press(control.PTTDown)
		require.Equal(t, talkerHeadset, n.svc.Rt.transmitting())

		for range 5 {
			require.NoError(t, mic.Start())
			time.Sleep(frameDuration)
		}

		log := device.take()
		assert.Equal(t, 1, count(log, roapi.KindTalkStart))
		assert.Equal(t, 5, count(log, roapi.KindAudio))
		assert.Equal(t, roapi.ReasonBusy, device.ask(t, 1).Reason)

		h.press(control.PTTUp)
		time.Sleep(time.Second)

		// The device talks: its voice waits for the headset's speaker, and the headset may
		// not talk.
		n.svc.Rt.Ports[0].setPlaybackStream(&fakeAudioStream{})
		n.svc.Rt.Ports[0].markPlaybackRunning()

		require.True(t, device.ask(t, 2).Granted)
		device.speak(t, 2, 5)

		pcm := flatFrame(0)
		require.True(t, n.svc.Rt.radio.speaker.Get(pcm))
		assert.Equal(t, int16(deviceSample), flatValue(t, pcm))

		h.press(control.PTTDown)
		assert.Equal(t, talkerDevice, n.svc.Rt.transmitting())
	})
}

func TestRoapi_TalkLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newRoapiHeadset(t)
		h.cfg.RoapiMaxTalk = 2 * time.Second
		n := startNode(t, h, nil)
		h.requirePresent()

		device := n.connect()

		require.True(t, device.ask(t, 1).Granted)
		device.speak(t, 1, 99)
		assert.Zero(t, count(device.take(), roapi.KindTalkStopped))

		device.speak(t, 1, 2)
		assert.Equal(t, 1, count(device.take(), roapi.KindTalkStopped))

		// The headset has the same limit while the device is there, and none after it left.
		h.press(control.PTTDown)
		time.Sleep(2*time.Second + headsetCheckInterval)
		assert.Equal(t, talkerNobody, n.svc.Rt.transmitting())

		device.session.Close()
		h.press(control.PTTDown)
		time.Sleep(time.Minute)
		assert.Equal(t, talkerHeadset, n.svc.Rt.transmitting())
	})
}

// What was said before the device came does not reach it.
func TestRoapi_ConnectedTurnsTheDeviceOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &headsetLog{}
		h := newRoapiHeadset(t)
		h.cfg.Log = zerolog.New(logs)
		n := startNode(t, h, nil)
		assert.False(t, n.svc.Rt.radio.deviceOn.Load())

		logs.take(t)

		device := n.connect()
		assert.True(t, n.svc.Rt.radio.deviceOn.Load())
		assert.Equal(t, []string{"info: roapi: device connected"}, aboveDebug(logs.take(t)))

		device.session.Close()
		synctest.Wait()
		assert.False(t, n.svc.Rt.radio.deviceOn.Load())
	})
}

func TestRoapi_NoPeersBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		probe := &fakeLinkProbe{} // no peers
		h := newRoapiHeadset(t)
		h.cfg.LinkProbe = probe.linkProbe()
		h.cfg.LinkAlerts = cfgWithSettings(linkAlertsOn()).LinkAlerts
		n := startNode(t, h, nil)
		h.requirePresent()

		pressed := func() talker {
			h.press(control.PTTDown)
			defer h.press(control.PTTUp)

			return n.svc.Rt.transmitting()
		}

		assert.True(t, n.svc.PTTBlockedNoPeers())
		assert.Equal(t, talkerNobody, pressed(), "nobody would hear it")
		assert.Equal(t, int64(1), pttBlocked(t, n.svc.Rt.Link))

		device := n.connect()
		refreshes := probe.getRefreshes()

		assert.False(t, n.svc.PTTBlockedNoPeers())
		assert.Equal(t, talkerHeadset, pressed(), "the device hears it")
		assert.Equal(t, int64(1), pttBlocked(t, n.svc.Rt.Link))
		assert.Equal(t, refreshes, probe.getRefreshes(), "the peers do not matter then")

		device.session.Close()
		assert.True(t, n.svc.PTTBlockedNoPeers())
		assert.Equal(t, talkerNobody, pressed())
	})
}

// ─── The talk group ──────────────────────────────────────────────────────────

func TestRoapi_TalkgroupRestored(t *testing.T) {
	const warning = "warn: comms: the talk group saved for Radio over API does not exist on this node"

	for _, tt := range []struct {
		name   string
		src    string
		enable bool
		saved  int
		want   int
		warns  []string
	}{
		{name: "saved", src: defaultCtrlSrc, enable: true, saved: 3, want: 3},
		{name: "saved, none", src: controlSourceNone, enable: true, saved: 3, want: 3},
		{name: "first", enable: true, saved: 1, want: 1},
		{name: "last", enable: true, saved: 5, want: 5},
		{name: "never saved", enable: true, saved: 0, want: 1},
		{name: "not provisioned", enable: true, saved: 31, want: 1, warns: []string{warning}},
		{name: "impossible", enable: true, saved: 33, want: 1, warns: []string{warning}},
		{name: "off", src: controlSourceNone, enable: false, saved: 3, want: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				logs := &headsetLog{}
				saver := &fakeSaver{}
				h := newRoapiHeadset(t)
				h.cfg.Log = zerolog.New(logs).Hook(zerolog.HookFunc(func(_ *zerolog.Event, _ zerolog.Level, message string) {
					if strings.HasSuffix(warning, message) {
						assert.Nil(t, Default(), "the web UI could see the wrong talk group")
					}
				}))
				h.cfg.ControlSource = tt.src
				h.cfg.RoapiEnable = tt.enable
				h.cfg.RoapiTalkgroup = tt.saved
				h.cfg.SaveRoapiTalkgroup = saver.save

				n := startNode(t, h, nil)

				time.Sleep(10 * time.Second) // long enough for an announcement

				send, receive := groupsOn(n.svc.Rt)
				assert.Equal(t, []int{tt.want}, send)
				assert.Equal(t, []int{tt.want}, receive)
				assert.Equal(t, tt.want, n.svc.ActiveTalkGroup())
				assert.Equal(t, tt.warns, aboutRoapi(logs.take(t)))

				var said announce.Snapshot

				n.svc.Rt.Announcer.Snapshot(&said)
				assert.Zero(t, said.Plays, "announced")

				n.stop()
				assert.Empty(t, saver.take(), "saved")
			})
		})
	}
}

func TestRoapi_TalkgroupSaved(t *testing.T) {
	// each runs a test on a node that has saved the talk group saved.
	each := func(name string, saved int, test func(t *testing.T, n *runningNode, saver *fakeSaver)) {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				saver := &fakeSaver{}
				h := newRoapiHeadset(t)
				h.cfg.RoapiTalkgroup = saved
				h.cfg.SaveRoapiTalkgroup = saver.save
				test(t, startNode(t, h, nil), saver)
			})
		})
	}

	choose := func(t *testing.T, n *runningNode, group int) {
		t.Helper()
		require.NoError(t, n.svc.SelectTalkGroup(group, talkgroup.SourceRPC))
	}

	each("a selection, once", 0, func(t *testing.T, n *runningNode, saver *fakeSaver) {
		choose(t, n, 3)
		time.Sleep(3*time.Second - 1)
		synctest.Wait()
		assert.Empty(t, saver.take(), "too early")
		time.Sleep(1)
		synctest.Wait()
		assert.Equal(t, []int{3}, saver.take())

		choose(t, n, 3)

		// This one does have an effect: it turns the other group off again.
		require.NoError(t, n.svc.EnableTalkGroupSend(1, true))
		choose(t, n, 3)
		time.Sleep(time.Minute)
		assert.Empty(t, saver.take())

		choose(t, n, 1)
		time.Sleep(3 * time.Second)
		n.stop()
		assert.Equal(t, []int{1}, saver.take())
	})

	// A switch that is turned passes groups that nobody wants.
	each("while it is turned", 0, func(t *testing.T, n *runningNode, saver *fakeSaver) {
		for _, group := range []int{2, 3, 4, 5} {
			time.Sleep(3*time.Second - 1)
			choose(t, n, group)
		}

		time.Sleep(3*time.Second - 1)
		synctest.Wait()
		assert.Empty(t, saver.take())
		time.Sleep(1)
		synctest.Wait()
		assert.Equal(t, []int{5}, saver.take())
	})

	each("turned back in time", 2, func(t *testing.T, n *runningNode, saver *fakeSaver) {
		choose(t, n, 3)
		choose(t, n, 2)
		time.Sleep(time.Minute)
		choose(t, n, 3)
		choose(t, n, 2)
		n.stop()
		assert.Empty(t, saver.take())
	})

	each("a talk group turned on or off", 0, func(t *testing.T, n *runningNode, saver *fakeSaver) {
		require.NoError(t, n.svc.EnableTalkGroupSend(1, true))
		require.NoError(t, n.svc.EnableTalkGroupReceive(1, true))
		require.NoError(t, n.svc.EnableTalkGroupSend(0, false))
		n.stop()
		assert.Empty(t, saver.take())
	})

	// The switch reports it as soon as it was started, before Run.
	t.Run("the first position of the hardware switch", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			saver := &fakeSaver{}
			h := newRoapiHeadset(t)
			h.cfg.RoapiTalkgroup = 2
			h.cfg.SaveRoapiTalkgroup = saver.save
			startNode(t, h, func(n *runningNode) {
				positions := make(chan int, 1)
				positions <- 3

				close(positions)
				n.svc.forwardSelections(positions, zerolog.Nop())
			})

			time.Sleep(3 * time.Second)
			synctest.Wait()
			assert.Equal(t, []int{3}, saver.take())
		})
	})

	each("the first position is the saved group", 3, func(t *testing.T, n *runningNode, saver *fakeSaver) {
		require.NoError(t, n.svc.EnableTalkGroupSend(0, true)) // or it would not be a change

		positions := make(chan int, 1)
		positions <- 3

		close(positions)
		n.svc.forwardSelections(positions, zerolog.Nop())
		n.stop()
		assert.Empty(t, saver.take())
	})

	// The stop waits for the file, and not for the 3 s.
	each("just before the stop", 0, func(t *testing.T, n *runningNode, saver *fakeSaver) {
		saver.set(time.Second, nil)
		choose(t, n, 3)

		start := time.Now()

		n.stop()
		assert.Equal(t, time.Second, time.Since(start))
		assert.Equal(t, []int{3}, saver.take())
	})

	// The network is the first thing that closes after Run.
	each("during the stop", 0, func(t *testing.T, n *runningNode, saver *fakeSaver) {
		n.atClose = func() { choose(t, n, 3) }
		n.stop()
		assert.Equal(t, []int{3}, saver.take())
	})

	// A slow write holds up the stop, but nobody can find comms any more.
	t.Run("nobody selects during the last write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			saved := 0
			h := newRoapiHeadset(t)
			h.cfg.SaveRoapiTalkgroup = func(group int) error {
				assert.Nil(t, Default())

				saved = group

				return nil
			}
			n := startNode(t, h, nil)

			choose(t, n, 3)
			n.stop()
			assert.Equal(t, 3, saved)
		})
	})

	// A slow write holds up neither the selections nor the talks. The 3 s of the newest
	// selection begin when it is over.
	each("faster than the file", 0, func(t *testing.T, n *runningNode, saver *fakeSaver) {
		saver.set(time.Second, nil)
		choose(t, n, 2)
		time.Sleep(3 * time.Second)
		synctest.Wait()

		start := time.Now()

		for _, group := range []int{3, 4, 5} {
			choose(t, n, group)
			synctest.Wait()
		}

		assert.True(t, n.connect().ask(t, 1).Granted)
		assert.Zero(t, time.Since(start))

		time.Sleep(time.Second + 3*time.Second + time.Second - 1)
		synctest.Wait()
		assert.Equal(t, []int{2}, saver.take())
		time.Sleep(1)
		synctest.Wait()
		assert.Equal(t, []int{5}, saver.take())
	})

	each("the stop comes during a write", 0, func(t *testing.T, n *runningNode, saver *fakeSaver) {
		saver.set(time.Second, nil)
		choose(t, n, 2)
		time.Sleep(3 * time.Second)
		synctest.Wait()
		choose(t, n, 5)

		start := time.Now()

		n.stop()
		assert.Equal(t, 2*time.Second, time.Since(start))
		assert.Equal(t, []int{2, 5}, saver.take())
	})

	t.Run("a write fails", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := &headsetLog{}
			saver := &fakeSaver{err: errors.New("read-only file system")}
			h := newRoapiHeadset(t)
			h.cfg.Log = zerolog.New(logs)
			h.cfg.SaveRoapiTalkgroup = saver.save
			n := startNode(t, h, nil)

			choose(t, n, 3)
			time.Sleep(3 * time.Second)

			lines := slices.DeleteFunc(logs.take(t), func(line map[string]any) bool { return line["talkgroup"] == nil })
			assert.Equal(t, []string{"warn: comms: the talk group for Radio over API was not saved"}, aboutRoapi(lines))
			assert.Equal(t, "read-only file system", lines[0]["error"])
			assert.Equal(t, []int{3}, saver.take())
			assert.Equal(t, 3, n.svc.ActiveTalkGroup())

			// The file does not hold 3, so choosing 3 again has to write it.
			saver.set(0, nil)
			require.NoError(t, n.svc.EnableTalkGroupSend(0, true)) // or it would not be a change
			choose(t, n, 3)
			time.Sleep(3 * time.Second)
			assert.True(t, n.running())
			assert.Equal(t, []int{3}, saver.take())
		})
	})

	// The stop is the last chance.
	each("a write fails, and the stop tries again", 0, func(t *testing.T, n *runningNode, saver *fakeSaver) {
		saver.set(0, errors.New("no space left on device"))
		choose(t, n, 3)
		time.Sleep(time.Minute)
		assert.Equal(t, []int{3}, saver.take())

		saver.set(0, nil)
		n.stop()
		assert.Equal(t, []int{3}, saver.take())
	})

	t.Run("nothing to save it with", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			n := startNode(t, newRoapiHeadset(t), nil)
			choose(t, n, 3)
			time.Sleep(3 * time.Second)
			assert.True(t, n.running())
			n.stop()
		})
	})
}

// From the moment when comms can be found, a selection is saved.
func TestRoapi_TalkgroupSavedFromTheStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		saver := &fakeSaver{}
		h := newRoapiHeadset(t)
		h.cfg.RoapiTalkgroup = 2
		h.cfg.SaveRoapiTalkgroup = saver.save
		h.cfg.publishFn = func(svc *Service) {
			assert.Equal(t, 2, svc.ActiveTalkGroup())
			SetDefault(svc)
			assert.NoError(t, svc.SelectTalkGroup(3, talkgroup.SourceRPC))
		}

		n := startNode(t, h, nil)
		assert.Equal(t, 3, n.svc.ActiveTalkGroup())
		time.Sleep(3 * time.Second)
		synctest.Wait()
		assert.Equal(t, []int{3}, saver.take())
	})
}

// A selection that is under way when comms stops is saved as well. A later one, by a caller
// that still holds the old service, fails: nobody would save it.
func TestSaveSelections_SelectionUnderWay(t *testing.T) {
	for range 20 { // because the registry calls its listeners in any order
		logs, saver := &headsetLog{}, &fakeSaver{}
		svc := newSelectTestService(t, 3)
		svc.Cfg.RoapiEnable = true
		svc.Cfg.SaveRoapiTalkgroup = saver.save
		svc.Rt.Events = talkgroup.NewRegistry(zerolog.New(logs)) // it reports a listener that panics
		stop := svc.Cfg.saveSelections(svc.Rt)

		underWay, goOn := make(chan struct{}), make(chan struct{})

		slow := svc.Rt.Events.Add(func(talkgroup.Event) {
			close(underWay)
			<-goOn
		})

		var both sync.WaitGroup

		both.Go(func() { assert.NoError(t, svc.SelectTalkGroup(3, talkgroup.SourceRPC)) })
		<-underWay

		stopped := make(chan struct{})

		both.Go(func() {
			defer close(stopped)

			stop()
		})

		select {
		case <-stopped:
			t.Error("it did not wait for the selection")
		case <-time.After(5 * time.Millisecond): // it has to be still waiting then
		}

		close(goOn)
		both.Wait()
		assert.Equal(t, []int{3}, saver.take())

		svc.Rt.Events.Remove(slow)
		require.ErrorIs(t, svc.SelectTalkGroup(2, talkgroup.SourceRPC), ErrNotRunning)
		assert.Equal(t, 3, svc.ActiveTalkGroup())
		assert.Empty(t, saver.take())
		assert.Empty(t, logs.takeNow(t))
	}
}

// A live selection is announced, but without a headset there is nothing to play it.
func TestRoapi_AnnouncementWithoutHeadset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newRoapiHeadset(t)
		h.next(fakeButton{absent: true})
		n := startNode(t, h, nil)

		require.NoError(t, n.svc.SelectTalkGroup(2, talkgroup.SourceRPC))
		time.Sleep(10 * time.Second)

		var said announce.Snapshot

		n.svc.Rt.Announcer.Snapshot(&said)
		assert.Equal(t, int64(1), said.Plays)
		assert.Positive(t, said.FrameDrops)

		for _, pc := range n.svc.Rt.Ports {
			assert.Empty(t, pc.PlaybackBuffer, "it would play when the headset comes back")
		}
	})
}

// ─── Stopping ────────────────────────────────────────────────────────────────

// By the time the network closes, the engine and the headset are done, whichever takes
// longer.
func TestRoapi_StopWaitsForEngine(t *testing.T) {
	// The mesh talks to the device: it gets the end of the talk before the end of the
	// session.
	t.Run("talk of the node", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			n := startNode(t, newRoapiHeadset(t), nil)
			device := n.connect()
			mesh := n.talker(0)

			for range 20 {
				mesh.say(loud)
				time.Sleep(frameDuration)
			}

			require.Equal(t, 1, count(device.take(), roapi.KindTalkStart))

			closed := false
			n.atClose = func() {
				closed = true

				if assert.ErrorIs(t, device.session.Err(), roapi.ErrStopped) {
					assert.ErrorIs(t, device.why(), roapi.ErrStopped)
					assert.Equal(t, 1, count(device.log, roapi.KindTalkEnd))
				}
			}

			n.stop()
			assert.True(t, closed)
		})
	})

	// The engine takes a second longer than the headset's loop, because a frame is still on
	// its way out.
	t.Run("talk of the device", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			n := startSlowNode(t)
			device := n.connect()
			require.True(t, device.ask(t, 1).Granted)
			device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindAudio, TalkID: 1, PCM: deviceBytes()})
			synctest.Wait()

			start := time.Now()
			closed := false
			n.atClose = func() {
				closed = true

				assert.Equal(t, time.Second, time.Since(start))
				assert.Equal(t, talkerNobody, n.svc.Rt.transmitting())
				assert.ErrorIs(t, device.session.Err(), roapi.ErrStopped)
			}

			n.stop()
			assert.True(t, closed)
		})
	})

	// The headset takes three seconds longer than the engine, which does not wait for it.
	t.Run("slow headset", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newRoapiHeadset(t)
			h.next(fakeButton{stopsIn: 3 * time.Second})
			n := startNode(t, h, nil)
			device := n.connect()
			require.True(t, device.ask(t, 1).Granted)

			start := time.Now()
			closed := false
			n.atClose = func() {
				closed = true

				assert.Equal(t, 3*time.Second, time.Since(start))
				assert.Contains(t, h.takeNames(), "sound closed")
			}

			n.cancel()
			require.ErrorIs(t, device.why(), roapi.ErrStopped)
			assert.Zero(t, time.Since(start))
			assert.Equal(t, talkerNobody, n.svc.Rt.transmitting())

			n.stop()
			assert.True(t, closed)
		})
	})
}

// The PTT loop of a control source ends when the source does. That ends the engine too.
func TestRoapi_SourceEndsByItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newFakeHeadset(t)
		h.cfg.ControlSource = controlSourceNone
		h.cfg.RoapiEnable = true
		require.NoError(t, h.cfg.setUpRoapi(h.rt))

		device := connectTo(t, h.rt.Roapi)
		events := make(chan control.PTTEvent)
		close(events)
		h.cfg.Run(t.Context(), h.rt, &mockEventSource{ch: events})
		assert.ErrorIs(t, device.why(), roapi.ErrStopped)

		for _, pc := range h.rt.Ports {
			assert.NoError(t, pc.Receiver.Close())
		}
	})
}

// The engine ends only when comms does. If it ever ended by itself, the node would go on
// without a bridge and look healthy, so comms ends as a whole.
func TestRoapi_EngineEndsByItself(t *testing.T) {
	for _, src := range []string{defaultCtrlSrc, controlSourceNone} {
		t.Run(src, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const message = "error: comms: Radio over API ended by itself; comms stops"

				logs := &headsetLog{}
				h := newRoapiHeadset(t)
				h.cfg.Log = zerolog.New(logs)
				h.cfg.ControlSource = src
				n := startNode(t, h, func(n *runningNode) {
					n.svc.Rt.Ports[0].RTPSess = &fakeHookSender{onSend: func([]byte) { runtime.Goexit() }} // ends the engine's goroutine
				})
				device := n.connect()
				require.True(t, device.ask(t, 1).Granted)
				assert.True(t, n.running())

				device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindAudio, TalkID: 1, PCM: deviceBytes()})
				<-n.done

				assert.NoError(t, n.err)
				assert.ErrorIs(t, device.why(), roapi.ErrStopped)
				assert.Equal(t, talkerNobody, n.svc.Rt.transmitting())
				assert.Contains(t, aboutRoapi(logs.take(t)), message)
			})
		})
	}

	t.Run("not when comms stops", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			logs := &headsetLog{}
			h := newRoapiHeadset(t)
			h.cfg.Log = zerolog.New(logs)
			startNode(t, h, nil).stop()
			assert.Empty(t, aboutRoapi(logs.take(t)))
		})
	})
}

// The RPC finds the engine from SetDefault on, a moment before Run starts it.
func TestRoapi_DeviceBeforeTheEngineRuns(t *testing.T) {
	connectEarly := func(t *testing.T, device **roapiDevice) func(*runningNode) {
		t.Helper()

		return func(n *runningNode) {
			*device = connectTo(t, n.svc.Roapi())

			// More than waits for the engine at once.
			go func() {
				for id := range uint32(40) {
					if (*device).session.Deliver(t.Context(), roapi.DeviceMessage{Kind: roapi.KindTalkStart, TalkID: id}) != nil {
						return
					}
				}
			}()

			synctest.Wait()
			assert.Empty(t, (*device).log)

			_, err := n.svc.Roapi().Connect(roapi.Device{Name: "second"})
			assert.ErrorAs(t, err, new(*roapi.InUseError))
		}
	}

	t.Run("is served as soon as it does", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var device *roapiDevice

			n := startNode(t, newRoapiHeadset(t), connectEarly(t, &device))
			log := device.take()
			require.Len(t, log, 40)
			assert.True(t, log[0].Granted)
			assert.True(t, n.running())
		})
	})

	t.Run("is told when comms stops first", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var device *roapiDevice

			n := startNode(t, newRoapiHeadset(t), func(n *runningNode) {
				connectEarly(t, &device)(n)
				n.cancel()
			})
			<-n.done
			assert.ErrorIs(t, device.why(), roapi.ErrStopped)
		})
	})
}

// One step of Start after SetDefault can fail, and then Run never starts the engine.
func TestRoapi_DeviceWhileStartFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			engine *roapi.Engine
			device *roapiDevice
		)

		h := newRoapiHeadset(t)
		h.cfg.ControlSource = controlSourceNone
		h.cfg.eventSourceFn = func(zerolog.Logger) (control.EventSource, error) {
			engine = Default().Roapi()
			device = connectTo(t, engine)

			return nil, errors.New("no such source")
		}

		require.EqualError(t, h.cfg.Start(t.Context()), "comms: failed to build event source: no such source")
		assert.Nil(t, Default())
		assert.ErrorIs(t, device.why(), roapi.ErrStopped)

		_, err := engine.Connect(roapi.Device{})
		assert.ErrorIs(t, err, roapi.ErrStopped)
	})
}

func TestRoapi_DeviceWhileCommsStops(t *testing.T) {
	// The engine is held up by a frame when comms stops. The first device has left, and
	// the second one gets in, because the engine has not noticed yet.
	t.Run("before the engine has noticed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			n := startSlowNode(t)
			first := n.connect()
			require.True(t, first.ask(t, 1).Granted)
			first.deliver(t, roapi.DeviceMessage{Kind: roapi.KindAudio, TalkID: 1, PCM: deviceBytes()})
			synctest.Wait()

			n.cancel()
			first.session.Close()

			start := time.Now()
			second := n.connect()
			assert.ErrorIs(t, second.why(), roapi.ErrStopped)
			assert.Equal(t, time.Second, time.Since(start))
			assert.Equal(t, talkerNobody, n.svc.Rt.transmitting())
		})
	})

	t.Run("after it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newRoapiHeadset(t)
			h.next(fakeButton{stopsIn: 3 * time.Second})
			n := startNode(t, h, nil)

			n.cancel()
			require.True(t, n.running(), "the headset takes a while")

			_, err := Default().Roapi().Connect(roapi.Device{})
			assert.ErrorIs(t, err, roapi.ErrStopped)

			n.stop()

			_, err = n.svc.Roapi().Connect(roapi.Device{})
			assert.ErrorIs(t, err, roapi.ErrStopped)
		})
	})
}

// Everything as on a node, with real sockets: after each of many starts and stops, no
// goroutine is left.
func TestRoapi_LeavesNoGoroutine(t *testing.T) {
	unsetALSACard(t)

	const rounds = 20

	before := goroutines()

	for round := range rounds {
		src := []string{defaultCtrlSrc, controlSourceNone}[round%2]
		ready := make(chan struct{})
		saver := &fakeSaver{}
		cfg := &CommsConfig{
			Log: zerolog.Nop(), Enable: true, RoapiEnable: true, Iface: "lo", ControlSource: src,
			McastPorts:           oneWayGroups(),
			SaveRoapiTalkgroup:   saver.save,
			LinkProbe:            (&fakeLinkProbe{}).linkProbe(),
			startHardwareAudioFn: func(*CommsRuntime) (func(), error) { return func() {}, nil },
			detectALSACardFn:     func() {},
			eventSourceFn: func(log zerolog.Logger) (control.EventSource, error) {
				return &fakeButton{
					log: log, step: func(string) {}, absent: round%4 == 0,
					opened: make(chan struct{}), volume: make(chan control.AuxEvent),
				}, nil
			},
			gpioSelectorSupportedFn: func() bool {
				close(ready)

				return false
			},
		}

		if src == controlSourceNone {
			cfg.eventSourceFn = nil // it has no button
		}

		_, stop := runStart(t, cfg)

		<-ready

		svc := Default()
		require.NoError(t, svc.SelectTalkGroup(2, talkgroup.SourceRPC))

		if round%3 != 0 { // every third round goes without a device
			device := connectTo(t, svc.Roapi())
			device.deliver(t, roapi.DeviceMessage{Kind: roapi.KindTalkStart, TalkID: 1})
			require.Eventually(t, func() bool { return svc.Rt.transmitting() == talkerDevice },
				5*time.Second, time.Millisecond)
			stop()
			<-device.ended
			require.ErrorIs(t, device.err, roapi.ErrStopped)
		}

		stop()
		require.Equal(t, []int{2}, saver.take())
	}

	left := func() (stacks []string) {
		for id, stack := range goroutines() {
			if _, old := before[id]; !old {
				stacks = append(stacks, stack)
			}
		}

		return stacks
	}

	// The receive loops end just after Start has closed their sockets.
	if !assert.Eventually(t, func() bool { return len(left()) == 0 }, 10*time.Second, 10*time.Millisecond) {
		t.Log(strings.Join(left(), "\n\n"))
	}
}

// goroutines returns the stacks of those that comms or its RTP library has started, by
// their number.
func goroutines() map[string]string {
	buf := make([]byte, 1<<20)
	found := make(map[string]string)

	for _, stack := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if strings.Contains(stack, "created by github.com/openmanet/") || strings.Contains(stack, "created by github.com/pion/") {
			id, _, _ := strings.Cut(stack, " [")
			found[id] = stack
		}
	}

	return found
}
