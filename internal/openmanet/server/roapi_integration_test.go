//go:build integration

package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	commsv1 "github.com/openmanet/openmanetd/internal/api/openmanet/comms/v1"
	"github.com/openmanet/openmanetd/internal/api/openmanet/comms/v1/commsv1connect"
	roapiv1 "github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1"
	"github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1/roapiv1connect"
	"github.com/openmanet/openmanetd/internal/auth"
	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/config"
	"github.com/openmanet/openmanetd/internal/openmanet/server"
	"github.com/openmanet/openmanetd/internal/openmanet/server/handlers"
	"github.com/rs/zerolog"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

const (
	// soon is how long the tests wait for something that has to happen at once. It is
	// also the time in which a session has to be gone, however it ended.
	soon = 2 * time.Second
	// tooLong ends a call that hangs, so that its test fails instead of the whole run.
	tooLong = 30 * time.Second
	// frameTime is the length of one frame.
	frameTime = 20 * time.Millisecond
)

const roapiOn = `
comms:
  enable: true
  controlSource: openvlm
  roapi:
    enable: true
`

const roapiLocked = roapiOn + "    requireToken: true\n"

// ── the node ─────────────────────────────────────────────────────────────────

// testServer is the real API server with the real ROAPI engine on a fake node.
type testServer struct {
	url     string
	api     *server.APIServer
	comms   *fakeComms
	node    *fakeNode
	log     *fakeLog
	token   string // the device token
	session string // a login session
	dial    dialFunc
	http2   *http.HTTP2Config // for the clients
	patient bool              // calls may take as long as they like
}

type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

type serverOptions struct {
	settings    string // the config file; roapiOn when empty
	auth        bool
	commsOff    bool
	readTimeout time.Duration // 1 s when zero, so that a stream has to outlive it
	listener    net.Listener  // a TCP port of 127.0.0.1 when nil
	dial        dialFunc
	clientHTTP2 *http.HTTP2Config
}

func startServer(t *testing.T, o serverOptions) *testServer {
	t.Helper()

	srv := &testServer{node: newFakeNode(), log: &fakeLog{}, dial: o.dial, http2: o.clientHTTP2}
	log := zerolog.New(srv.log)
	srv.comms = &fakeComms{node: srv.node, log: log}

	if !o.commsOff {
		require.NoError(t, srv.comms.Enable())
	}

	t.Cleanup(srv.comms.Disable)

	token := &auth.TokenFile{Path: filepath.Join(t.TempDir(), "roapi.token")}
	require.NoError(t, token.Ensure())
	srv.token = token.Token()

	sessions := auth.NewSessionStore(time.Hour, 10)
	srv.session = sessions.Create("root")

	srv.api = server.NewAPIServer(server.APIServer{
		Cfg:          newConfig(t, o.settings),
		Log:          log,
		CommsManager: srv.comms,
		SessionStore: sessions,
		AuthEnabled:  o.auth,
		RoapiToken:   token.Token,
	})

	srv.api.ApiServer.ReadTimeout = max(o.readTimeout, time.Second)

	listener := o.listener
	if listener == nil {
		var err error

		listener, err = (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
	}

	srv.url = "http://" + listener.Addr().String()
	served := make(chan struct{})

	go func() {
		defer close(served)

		assert.ErrorIs(t, srv.api.ApiServer.Serve(listener), http.ErrServerClosed)
	}()

	t.Cleanup(func() {
		assert.NoError(t, srv.api.ApiServer.Close())
		<-served
	})

	return srv
}

// stop shuts the server down, which waits for every stream to end. It looks only every
// 500 ms, so it may notice that much later.
func (s *testServer) stop(t *testing.T) {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), soon+time.Second)
	defer cancel()

	assert.NoError(t, s.api.Stop(ctx))
}

func newConfig(t *testing.T, settings string) *config.Config {
	t.Helper()

	if settings == "" {
		settings = roapiOn
	}

	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(settings), 0o600))

	v := viper.New()
	v.SetConfigFile(path)
	require.NoError(t, v.ReadInConfig())

	return config.NewWithoutWatch(v)
}

// transport returns an HTTP/2 client of its own, and a function that closes its
// connection the hard way.
func (s *testServer) transport(t *testing.T) (client *http.Client, conns *connections) {
	t.Helper()

	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)

	conns = &connections{dial: s.dial}
	if conns.dial == nil {
		conns.dial = (&net.Dialer{}).DialContext
	}

	t.Cleanup(conns.cut)

	return &http.Client{
		Transport:     &http.Transport{Protocols: protocols, HTTP2: s.http2, DialContext: conns.open},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, conns
}

// connections remembers the connections of one client.
type connections struct {
	dial dialFunc

	mu    sync.Mutex // protects conns
	conns []net.Conn
}

func (c *connections) open(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := c.dial(ctx, network, address)
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.conns = append(c.conns, conn)

	return conn, nil
}

func (c *connections) cut() {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, conn := range c.conns {
		_ = conn.Close() // it may be closed already
	}
}

// count returns how many connections there were.
func (c *connections) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return len(c.conns)
}

func (c *connections) address() string {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.conns[0].LocalAddr().String()
}

// rpc returns a client that sends the given headers with each call.
func (s *testServer) rpc(t *testing.T, header http.Header) (client roapiv1connect.RoapiServiceClient, ctx context.Context, conns *connections) {
	t.Helper()

	httpClient, conns := s.transport(t)

	// No deadline, because connect would send it to the node.
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	if !s.patient {
		hung := time.AfterFunc(tooLong, cancel)

		t.Cleanup(func() { hung.Stop() })
	}

	ctx, call := connect.NewClientContext(ctx)
	for key, values := range header {
		call.RequestHeader()[key] = values
	}

	return roapiv1connect.NewRoapiServiceClient(httpClient, s.url), ctx, conns
}

func bearer(token string) http.Header {
	return http.Header{"Authorization": {"Bearer " + token}}
}

func cookie(token string) http.Header {
	return http.Header{"Cookie": {auth.SessionCookieName + "=" + token}}
}

// waitForNobody waits until no goroutine of a stream is left.
func waitForNobody(t *testing.T) {
	t.Helper()

	assert.Eventually(t, func() bool { return len(streamGoroutines()) == 0 }, soon, frameTime/4)

	for _, stack := range streamGoroutines() {
		t.Log("still there:\n" + stack)
	}
}

// streamGoroutines returns the stacks of all goroutines that serve a stream or were
// started by one that does. That includes the server's own, which write the last frames
// after the handler has returned.
func streamGoroutines() []string {
	var all bytes.Buffer

	_ = pprof.Lookup("goroutine").WriteTo(&all, 2) // a buffer takes every write

	var found []string

	for stack := range strings.SplitSeq(all.String(), "\n\n") {
		for _, part := range []string{"RoapiService).StreamAudio", "http2serverConn).runHandler", "CloseNotify"} {
			if strings.Contains(stack, part) {
				found = append(found, stack)

				break
			}
		}
	}

	return found
}

func eventually(t *testing.T, condition func() bool, message string) {
	t.Helper()

	require.Eventually(t, condition, soon, frameTime/4, message)
}

// ── the device ───────────────────────────────────────────────────────────────

// device is the other end of a stream. One goroutine may send while another receives.
type device struct {
	stream  *connect.BidiStreamForClientSimple[roapiv1.StreamAudioRequest, roapiv1.StreamAudioResponse]
	conns   *connections
	sending sync.Mutex // held during a Send, of which the stream allows one at a time
}

// open starts a stream and sends nothing yet.
func (s *testServer) open(t *testing.T, header http.Header) *device {
	t.Helper()

	client, ctx, conns := s.rpc(t, header)

	stream, err := client.StreamAudio(ctx)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = stream.CloseRequest() // the stream may be over already
		_ = stream.CloseResponse()
	})

	return &device{stream: stream, conns: conns}
}

// connect opens a session and waits until the node lets it talk.
func (s *testServer) connect(t *testing.T, name string) *device {
	t.Helper()

	d := s.open(t, bearer(s.token))
	d.send(t, hello(name))
	require.NotNil(t, d.receive(t).GetReady())
	eventually(t, s.node.hasDevice, "the node knows the device")

	return d
}

func hello(name string) *roapiv1.StreamAudioRequest {
	return helloFrom(&roapiv1.Hello{Name: name, Version: "1.2.3", Format: roapiv1.AudioFormat_AUDIO_FORMAT_PCM_S16LE_48K_MONO_20MS})
}

func helloFrom(h *roapiv1.Hello) *roapiv1.StreamAudioRequest {
	return &roapiv1.StreamAudioRequest{Message: &roapiv1.StreamAudioRequest_Hello{Hello: h}}
}

func talkStart(id uint32) *roapiv1.StreamAudioRequest {
	return &roapiv1.StreamAudioRequest{Message: &roapiv1.StreamAudioRequest_TalkStart{TalkStart: &roapiv1.DeviceTalkStart{TalkId: id}}}
}

func talkEnd(id uint32) *roapiv1.StreamAudioRequest {
	return &roapiv1.StreamAudioRequest{Message: &roapiv1.StreamAudioRequest_TalkEnd{TalkEnd: &roapiv1.DeviceTalkEnd{TalkId: id}}}
}

func audio(id, sequence uint32, pcm []byte) *roapiv1.StreamAudioRequest {
	return &roapiv1.StreamAudioRequest{Message: &roapiv1.StreamAudioRequest_Audio{Audio: &roapiv1.Audio{TalkId: id, Sequence: sequence, Data: pcm}}}
}

// heartbeat is the answer to the node's heartbeat with that id, or with 0 one of the
// device's own.
func heartbeat(id uint32) *roapiv1.StreamAudioRequest {
	return &roapiv1.StreamAudioRequest{Message: &roapiv1.StreamAudioRequest_Heartbeat{Heartbeat: &roapiv1.Heartbeat{Id: id}}}
}

func (d *device) send(t *testing.T, m *roapiv1.StreamAudioRequest) {
	t.Helper()

	d.sending.Lock()
	defer d.sending.Unlock()

	require.NoError(t, d.stream.Send(m))
}

// sendLast sends a message for which the node ends the stream. The node may do that before
// the client has written all of the message, and Send then fails with io.EOF.
func (d *device) sendLast(t *testing.T, m *roapiv1.StreamAudioRequest) {
	t.Helper()

	if err := d.stream.Send(m); !errors.Is(err, io.EOF) {
		require.NoError(t, err)
	}
}

// receive returns the next message from the node that is not a heartbeat. It answers those.
func (d *device) receive(t *testing.T) *roapiv1.StreamAudioResponse {
	t.Helper()

	for {
		m, err := d.stream.Receive()
		require.NoError(t, err)

		if m.GetHeartbeat() == nil {
			return m
		}

		d.send(t, heartbeat(m.GetHeartbeat().GetId()))
	}
}

// receiveEnd reads whatever still comes and returns the messages before the end of the
// stream, and how the node ended it.
func (d *device) receiveEnd(t *testing.T) (before []*roapiv1.StreamAudioResponse, end error) {
	t.Helper()

	for {
		m, err := d.stream.Receive()
		if errors.Is(err, io.EOF) {
			return before, nil
		}

		if err != nil {
			return before, err
		}

		before = append(before, m)
	}
}

// startTalk opens a talk and checks that the node grants it.
func (d *device) startTalk(t *testing.T, id uint32) {
	t.Helper()

	d.send(t, talkStart(id))

	result := d.receive(t).GetTalkResult()
	require.NotNil(t, result)
	assert.Equal(t, id, result.GetTalkId())
	assert.True(t, result.GetGranted())
	assert.Equal(t, roapiv1.TalkReason_TALK_REASON_UNSPECIFIED, result.GetReason())
}

// say sends that many frames in real time, frame(0) first.
func (d *device) say(t *testing.T, id uint32, frames int) {
	t.Helper()

	ticker := time.NewTicker(frameTime)
	defer ticker.Stop()

	for number := range frames {
		d.send(t, audio(id, uint32(number), frame(number)))
		<-ticker.C
	}
}

func assertCode(t *testing.T, want connect.Code, err error) {
	t.Helper()

	var connectErr *connect.Error

	require.ErrorAs(t, err, &connectErr)
	assert.Equal(t, want, connectErr.Code(), connectErr.Message())
}

func assertRefused(t *testing.T, want connect.Code, text string, err error) {
	t.Helper()

	assertCode(t, want, err)
	assert.ErrorContains(t, err, text)
}

// assertFrames checks that got is frame(0) and the following ones, without printing them.
func assertFrames(t *testing.T, want int, got [][]byte) {
	t.Helper()

	assert.Len(t, got, want)

	for number, pcm := range got {
		assert.True(t, bytes.Equal(frame(number), pcm), "frame %d arrives as it was sent", number)
	}
}

// ── the tests ────────────────────────────────────────────────────────────────

func TestRoapi_TalkEachWay(t *testing.T) {
	const frames = 50

	srv := startServer(t, serverOptions{auth: true})
	d := srv.open(t, bearer(srv.token))
	d.send(t, hello("gateway"))

	ready := d.receive(t).GetReady()
	require.NotNil(t, ready)
	assert.EqualValues(t, activeGroup, ready.GetActiveTalkgroup())
	assert.Equal(t, maxTalk, ready.GetMaxTalk().AsDuration())

	d.startTalk(t, 7)
	assert.True(t, srv.node.isTransmitting())
	d.say(t, 7, frames)
	d.send(t, talkEnd(7))
	eventually(t, func() bool { return !srv.node.isTransmitting() }, "the end of the talk gives the transmission back")
	assertFrames(t, frames, srv.node.sentFrames())

	srv.node.mesh.say(frames)

	start := d.receive(t).GetTalkStart()
	require.NotNil(t, start)
	assert.EqualValues(t, 1, start.GetTalkId())
	assert.EqualValues(t, meshGroup, start.GetTalkgroup())

	var got [][]byte

	for number := range frames {
		m := d.receive(t).GetAudio()
		require.NotNil(t, m)
		assert.EqualValues(t, 1, m.GetTalkId())
		assert.EqualValues(t, number, m.GetSequence())

		got = append(got, m.GetData())
	}

	assertFrames(t, frames, got)

	end := d.receive(t).GetTalkEnd()
	require.NotNil(t, end)
	assert.EqualValues(t, 1, end.GetTalkId())
	assert.Equal(t, roapiv1.TalkReason_TALK_REASON_UNSPECIFIED, end.GetReason())
}

func TestRoapi_OutlivesReadTimeout(t *testing.T) {
	srv := startServer(t, serverOptions{})
	d := srv.connect(t, "gateway")

	d.startTalk(t, 1)
	d.say(t, 1, int(3*time.Second/frameTime))
	d.send(t, talkEnd(1))
	eventually(t, func() bool { return !srv.node.isTransmitting() }, "the talk ends")
	assertFrames(t, 150, srv.node.sentFrames())

	require.NoError(t, d.stream.CloseRequest())

	before, err := d.receiveEnd(t)
	require.NoError(t, err)
	assert.Empty(t, before, "the node never stopped the talk")
}

func TestRoapi_Refusals(t *testing.T) {
	refuse := func(t *testing.T, srv *testServer, first *roapiv1.StreamAudioRequest) error {
		t.Helper()

		d := srv.open(t, bearer(srv.token))
		if first != nil {
			d.sendLast(t, first)
		}

		before, err := d.receiveEnd(t)
		assert.Empty(t, before, "a refused device gets no message")
		waitForNobody(t)

		return err
	}

	t.Run("comms off", func(t *testing.T) {
		srv := startServer(t, serverOptions{commsOff: true})
		assertRefused(t, connect.CodeFailedPrecondition, "comms is off", refuse(t, srv, hello("gateway")))
	})

	// Its user must not look for a setting that is wrong.
	t.Run("comms starting", func(t *testing.T) {
		srv := startServer(t, serverOptions{commsOff: true})
		srv.comms.setState(comms.StateOn)
		assertRefused(t, connect.CodeUnavailable, "comms is starting", refuse(t, srv, hello("gateway")))

		require.NoError(t, srv.comms.Enable())
		srv.connect(t, "gateway").startTalk(t, 1)
	})

	// The setting is right here. The user has to look at the node's log.
	t.Run("comms failed", func(t *testing.T) {
		srv := startServer(t, serverOptions{commsOff: true})
		srv.comms.setState(comms.StateFailed)
		assertRefused(t, connect.CodeFailedPrecondition, "comms has failed: the node's log has the reason",
			refuse(t, srv, hello("gateway")))
	})

	// What counts is what comms runs with. The saved settings have ROAPI on in each case.
	// The last one is a node on which a Bluetooth headset is being set up.
	notRunning := map[string]struct {
		cfg  comms.CommsConfig
		text string
	}{
		"off":                            {comms.CommsConfig{ControlSource: "openvlm"}, "Radio over API is off"},
		"off and unavailable":            {comms.CommsConfig{ControlSource: "web"}, "Radio over API is off"},
		"unavailable":                    {comms.CommsConfig{ControlSource: "web", RoapiEnable: true}, "not available with this control source"},
		"with a Bluetooth PTT":           {comms.CommsConfig{ControlSource: "openvlm", EnableBluetoothPtt: true, RoapiEnable: true}, "not available with this control source"},
		"with other settings than saved": {comms.CommsConfig{ControlSource: "bs22", RoapiEnable: true}, "not available with this control source"},
	}
	for name, tt := range notRunning {
		t.Run(name, func(t *testing.T) {
			srv := startServer(t, serverOptions{commsOff: true})
			srv.comms.setState(comms.StateOn) // the manager does not know about the service

			comms.SetDefault(&comms.Service{Cfg: &tt.cfg, Rt: &comms.CommsRuntime{}})
			t.Cleanup(func() { comms.SetDefault(nil) })

			assertRefused(t, connect.CodeFailedPrecondition, tt.text, refuse(t, srv, hello("gateway")))
		})
	}

	srv := startServer(t, serverOptions{auth: true})

	invalid := map[string]struct {
		first *roapiv1.StreamAudioRequest
		text  string
	}{
		"audio first":         {audio(1, 0, frame(0)), "the first message must be a hello"},
		"empty first message": {&roapiv1.StreamAudioRequest{}, "the first message must be a hello"},
		"empty name":          {hello(""), "name"},
		"no format":           {helloFrom(&roapiv1.Hello{Name: "gateway"}), "format"},
		"too big":             {hello(strings.Repeat("x", 20<<10)), "hello"},
		"talk group 31":       {helloFrom(&roapiv1.Hello{Name: "gateway", Format: 1, Talkgroup: 31}), "31"},
	}
	for name, tt := range invalid {
		t.Run(name, func(t *testing.T) {
			assertRefused(t, connect.CodeInvalidArgument, tt.text, refuse(t, srv, tt.first))
			assert.False(t, srv.comms.status().Connected, "the slot is free again")
		})
	}

	t.Run("closed without a hello", func(t *testing.T) {
		d := srv.open(t, bearer(srv.token))
		require.NoError(t, d.stream.CloseRequest())

		_, err := d.receiveEnd(t)
		assertRefused(t, connect.CodeInvalidArgument, "the first message must be a hello", err)
	})

	t.Run("no hello", func(t *testing.T) {
		began := time.Now()
		err := refuse(t, srv, nil)

		assertRefused(t, connect.CodeDeadlineExceeded, "no hello within 5s", err)
		assert.InDelta(t, 5, time.Since(began).Seconds(), 1)
	})

	t.Run("in use", func(t *testing.T) {
		first := srv.connect(t, "first")

		// Group 31 does not exist. That the answer is not about it shows that a refused
		// device never gets to choose the group.
		second := srv.open(t, bearer(srv.token))
		second.send(t, helloFrom(&roapiv1.Hello{Name: "second", Format: 1, Talkgroup: 31}))

		before, err := second.receiveEnd(t)
		assert.Empty(t, before)
		assertRefused(t, connect.CodeResourceExhausted, "in use by first", err)

		first.startTalk(t, 1) // the first device does not notice
	})
}

// TestRoapi_OpenByDefault shows whom a node lets in that requires a login but no token: every
// device, whatever it sends, and only into the stream.
func TestRoapi_OpenByDefault(t *testing.T) {
	const (
		stream   = roapiv1connect.RoapiServiceStreamAudioProcedure
		status   = roapiv1connect.RoapiServiceGetRoapiStatusProcedure
		settings = "/openmanet.comms.v1.CommsService/GetCommsConfig"
		other    = "/openmanet.roapi.v1.RoapiService/Other"
	)

	srv := startServer(t, serverOptions{auth: true})
	client, _ := srv.transport(t)

	credentials := map[string]http.Header{
		"nothing":             nil,
		"empty token":         bearer(""),
		"wrong token":         bearer("wrong"),
		"token":               bearer(srv.token),
		"session":             bearer(srv.session),
		"session in a cookie": cookie(srv.session),
		"old session":         cookie("gone"),
	}
	for name, header := range credentials {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, http.StatusOK, srv.post(t, client, stream, header).StatusCode)
		})
	}

	assert.EqualValues(t, len(credentials), srv.comms.counters().Sessions, "each was a session")

	for _, path := range []string{status, settings, other, "/"} {
		for _, name := range []string{"nothing", "wrong token", "token", "old session"} {
			assert.Equal(t, http.StatusUnauthorized, srv.post(t, client, path, credentials[name]).StatusCode, "%s, %s", path, name)
		}
	}

	assert.Equal(t, http.StatusOK, srv.post(t, client, status, credentials["session"]).StatusCode)

	d := srv.open(t, nil)
	d.send(t, hello("gateway"))
	assert.NotNil(t, d.receive(t).GetReady())
	d.startTalk(t, 1)
}

func TestRoapi_TokenRequired(t *testing.T) {
	const (
		stream   = roapiv1connect.RoapiServiceStreamAudioProcedure
		status   = roapiv1connect.RoapiServiceGetRoapiStatusProcedure
		settings = "/openmanet.comms.v1.CommsService/GetCommsConfig"
	)

	srv := startServer(t, serverOptions{auth: true, settings: roapiLocked})
	client, _ := srv.transport(t)

	tests := map[string]struct {
		path   string
		header http.Header
		want   int
	}{
		"stream, no token":             {stream, nil, http.StatusUnauthorized},
		"stream, empty token":          {stream, bearer(""), http.StatusUnauthorized},
		"stream, wrong token":          {stream, bearer(srv.token + "x"), http.StatusUnauthorized},
		"stream, session":              {stream, bearer(srv.session), http.StatusUnauthorized},
		"stream, session in a cookie":  {stream, cookie(srv.session), http.StatusUnauthorized},
		"stream, token in a cookie":    {stream, cookie(srv.token), http.StatusUnauthorized},
		"stream, token":                {stream, bearer(srv.token), http.StatusOK},
		"status, no token":             {status, nil, http.StatusUnauthorized},
		"status, token":                {status, bearer(srv.token), http.StatusUnauthorized},
		"status, token in a cookie":    {status, cookie(srv.token), http.StatusUnauthorized},
		"status, session":              {status, bearer(srv.session), http.StatusOK},
		"status, session in a cookie":  {status, cookie(srv.session), http.StatusOK},
		"settings, token":              {settings, bearer(srv.token), http.StatusUnauthorized},
		"settings, token in a cookie":  {settings, cookie(srv.token), http.StatusUnauthorized},
		"settings, session":            {settings, bearer(srv.session), http.StatusOK},
		"unknown service, token":       {"/", bearer(srv.token), http.StatusUnauthorized},
		"unknown rpc, token":           {"/openmanet.roapi.v1.RoapiService/Other", bearer(srv.token), http.StatusUnauthorized},
		"unknown rpc, session":         {"/openmanet.roapi.v1.RoapiService/Other", bearer(srv.session), http.StatusNotFound},
		"stream, token and a session":  {stream, http.Header{"Authorization": {"Bearer " + srv.session, "Bearer " + srv.token}}, http.StatusUnauthorized},
		"stream, token as a parameter": {stream + "?access_token=" + srv.token, nil, http.StatusUnauthorized},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, srv.post(t, client, tt.path, tt.header).StatusCode)
		})
	}

	t.Run("login off", func(t *testing.T) {
		open := startServer(t, serverOptions{settings: roapiLocked})
		d := open.open(t, nil)
		d.send(t, hello("gateway"))
		assert.NotNil(t, d.receive(t).GetReady())
	})
}

// post sends a hello to the path, or an empty message if the path is not the stream's,
// and returns the answer.
func (s *testServer) post(t *testing.T, client *http.Client, path string, header http.Header) *http.Response {
	t.Helper()

	contentType, body := "application/proto", []byte(nil)

	if strings.Contains(strings.ToLower(path), "stream") {
		message, err := proto.Marshal(hello("gateway"))
		require.NoError(t, err)

		// Connect puts a byte of flags and the length before each message of a stream.
		contentType = "application/connect+proto"

		body = append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...)
	}

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, s.url+path, bytes.NewReader(body))
	require.NoError(t, err)

	for key, values := range header {
		request.Header[key] = values
	}

	request.Header.Set("Content-Type", contentType)

	response, err := client.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })

	_, err = io.Copy(io.Discard, response.Body) // to its end, so that the session is over
	require.NoError(t, err)

	return response
}

// TestRoapi_OnlyOnePath shows that no other spelling of the path leads to the stream. On a
// node that requires the token the caller has a login session, so everything but the
// stream's own path lets it in. On a node that does not, it has nothing, and only the
// stream's own path lets it in.
func TestRoapi_OnlyOnePath(t *testing.T) {
	const (
		service = "/openmanet.roapi.v1.RoapiService"
		stream  = service + "/StreamAudio"
	)

	srv := startServer(t, serverOptions{auth: true, settings: roapiLocked})
	client, _ := srv.transport(t)

	tests := map[string]struct {
		path     string
		want     int
		location string
	}{
		"itself":                 {stream, http.StatusUnauthorized, ""},
		"with a query":           {stream + "?a=b", http.StatusUnauthorized, ""},
		"percent-encoded letter": {service + "/Stream%41udio", http.StatusUnauthorized, ""},
		"percent-encoded slash":  {service + "%2FStreamAudio", http.StatusUnauthorized, ""},
		"trailing slash":         {stream + "/", http.StatusNotFound, ""},
		"another case":           {service + "/streamaudio", http.StatusNotFound, ""},
		"service in upper case":  {strings.ToUpper(service) + "/StreamAudio", http.StatusNotFound, ""},
		"encoded twice":          {service + "/Stream%2541udio", http.StatusNotFound, ""},
		"parameter":              {stream + ";a=b", http.StatusNotFound, ""},
		"double slash in front":  {"/" + stream, http.StatusTemporaryRedirect, stream},
		"double slash inside":    {service + "//StreamAudio", http.StatusTemporaryRedirect, stream},
		"dot segment":            {service + "/./StreamAudio", http.StatusTemporaryRedirect, stream},
		"two dots":               {service + "/x/../StreamAudio", http.StatusTemporaryRedirect, stream},
		"encoded dot segment":    {service + "/%2e/StreamAudio", http.StatusNotFound, ""},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			response := srv.post(t, client, tt.path, bearer(srv.session))

			assert.Equal(t, tt.want, response.StatusCode)
			assert.Equal(t, tt.location, response.Header.Get("Location"))
		})
	}

	assert.Zero(t, srv.comms.counters().Sessions, "no request got a session")

	open := startServer(t, serverOptions{auth: true})
	client, _ = open.transport(t)

	var sessions int64

	for name, tt := range tests {
		want := http.StatusUnauthorized

		if tt.want == http.StatusUnauthorized { // another spelling that HTTP itself takes for the same path
			want = http.StatusOK
			sessions++
		}

		assert.Equal(t, want, open.post(t, client, tt.path, nil).StatusCode, "no token required: %s", name)
	}

	assert.EqualValues(t, sessions, open.comms.counters().Sessions)
}

// TestRoapi_LoginFirst shows that the stream's own route changes nothing for the others: a
// caller without a login learns nothing about them, not even that a path is misspelled.
func TestRoapi_LoginFirst(t *testing.T) {
	srv := startServer(t, serverOptions{auth: true})
	client, _ := srv.transport(t)

	for _, path := range []string{"/", "//", "/nothing", "/openmanet.comms.v1.CommsService//GetCommsConfig", "/a/../b"} {
		assert.Equal(t, http.StatusUnauthorized, srv.post(t, client, path, nil).StatusCode, path)
	}
}

// TestRoapi_HTTP1 shows that a device that speaks HTTP/1.1 is told so at once. It keeps
// its request open, as a stream does. A web page speaks HTTP/1.1 to the node too, so this
// also keeps web pages out while no token is required, whichever protocol they try.
func TestRoapi_HTTP1(t *testing.T) {
	const connectProto = "application/connect+proto"

	locked := startServer(t, serverOptions{auth: true, settings: roapiLocked, readTimeout: tooLong})
	srv := startServer(t, serverOptions{auth: true, readTimeout: tooLong})

	for name, tt := range map[string]struct {
		srv         *testServer
		token       string
		contentType string
		want        int
	}{
		"with the token":      {locked, locked.token, connectProto, http.StatusHTTPVersionNotSupported},
		"without it":          {locked, "", connectProto, http.StatusUnauthorized},
		"none required":       {srv, "", connectProto, http.StatusHTTPVersionNotSupported},
		"none, Connect JSON":  {srv, "", "application/connect+json", http.StatusHTTPVersionNotSupported},
		"none, gRPC":          {srv, "", "application/grpc", http.StatusHTTPVersionNotSupported},
		"none, gRPC-Web":      {srv, "", "application/grpc-web+proto", http.StatusHTTPVersionNotSupported},
		"none, no stream":     {srv, "", "application/proto", http.StatusHTTPVersionNotSupported},
		"none, a web's guess": {srv, "", "text/plain", http.StatusHTTPVersionNotSupported},
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", strings.TrimPrefix(tt.srv.url, "http://"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			require.NoError(t, conn.SetDeadline(time.Now().Add(soon)))

			_, err = io.WriteString(conn, "POST "+roapiv1connect.RoapiServiceStreamAudioProcedure+" HTTP/1.1\r\nHost: node\r\n"+
				"Content-Type: "+tt.contentType+"\r\nAuthorization: Bearer "+tt.token+"\r\nTransfer-Encoding: chunked\r\n\r\n")
			require.NoError(t, err)

			response, err := http.ReadResponse(bufio.NewReader(conn), nil)
			require.NoError(t, err)

			_, err = io.Copy(io.Discard, response.Body)
			require.NoError(t, err)
			assert.Equal(t, tt.want, response.StatusCode)
			assert.True(t, response.Close, "the connection is of no more use")
		})
	}

	t.Run("ConnectRPC client", func(t *testing.T) {
		client := roapiv1connect.NewRoapiServiceClient(&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}, srv.url)

		ctx, cancel := context.WithTimeout(t.Context(), soon)
		defer cancel()

		stream, err := client.StreamAudio(ctx)
		require.NoError(t, err)

		_, err = stream.Receive()
		require.Error(t, err)
		assert.NoError(t, ctx.Err(), "the answer comes before the time is up")
	})

	assert.Zero(t, srv.comms.counters().Sessions, "nobody got a session")
}

func TestRoapi_ClosedByDevice(t *testing.T) {
	srv := startServer(t, serverOptions{})
	d := srv.connect(t, "gateway")
	d.startTalk(t, 1)
	require.NoError(t, d.stream.CloseRequest())

	before, err := d.receiveEnd(t)
	require.NoError(t, err, "the device ended the session, so there is no error")
	assert.Empty(t, before)
	waitForNobody(t)
	eventually(t, func() bool { return !srv.node.isTransmitting() }, "the talk ends with the session")

	srv.connect(t, "next").startTalk(t, 1)
}

func TestRoapi_ClientDropsMidTalk(t *testing.T) {
	srv := startServer(t, serverOptions{})
	d := srv.connect(t, "gateway")
	d.startTalk(t, 1)
	d.say(t, 1, 5)
	require.True(t, srv.node.isTransmitting())

	d.conns.cut()
	eventually(t, func() bool { return !srv.node.isTransmitting() }, "the transmission is given back")
	waitForNobody(t)

	srv.connect(t, "next").startTalk(t, 1)
}

func TestRoapi_StoppedEngine(t *testing.T) {
	srv := startServer(t, serverOptions{})
	d := srv.connect(t, "gateway")

	srv.node.mesh.say(1000)
	require.NotNil(t, d.receive(t).GetTalkStart())
	require.NotNil(t, d.receive(t).GetAudio())

	srv.comms.Disable()

	before, err := d.receiveEnd(t)
	assertRefused(t, connect.CodeUnavailable, "stopped", err)
	require.NotEmpty(t, before)
	assert.NotNil(t, before[len(before)-1].GetTalkEnd(), "the device is told to stop transmitting before the stream ends")
	waitForNobody(t)

	srv.stop(t)
}

// TestRoapi_StoppedEngineRefuses covers the moment in which comms is going down: the
// engine has stopped, but the service is still there.
func TestRoapi_StoppedEngineRefuses(t *testing.T) {
	srv := startServer(t, serverOptions{})
	service := comms.Default()

	srv.comms.Disable()
	comms.SetDefault(service)
	t.Cleanup(func() { comms.SetDefault(nil) })

	d := srv.open(t, nil)
	d.send(t, hello("gateway"))

	_, err := d.receiveEnd(t)
	assertRefused(t, connect.CodeUnavailable, "stopped", err)
}

// TestRoapi_StuckClient has a device that stops reading its stream. HTTP/2 then holds
// the node back, because the device has not made room for more.
func TestRoapi_StuckClient(t *testing.T) {
	srv := startServer(t, serverOptions{clientHTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: 64 << 10}})
	srv.connect(t, "gateway")
	srv.node.mesh.say(10_000)
	eventually(t, srv.isStuck, "the node cannot send any more")

	srv.comms.Disable()
	waitForNobody(t)
	srv.stop(t)
}

// TestRoapi_StuckConnection has a device that stops reading from its socket, which is also
// what one that lost its radio link looks like. The node can then not even send the frame
// that ends the stream. The server has the settings of the daemon.
func TestRoapi_StuckConnection(t *testing.T) {
	deaf := make(chan struct{})

	srv := startServer(t, serverOptions{
		readTimeout: 30 * time.Second,
		listener:    smallBuffers(t),
		dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
			if err != nil {
				return nil, fmt.Errorf("dial: %w", err)
			}

			assert.NoError(t, conn.(*net.TCPConn).SetReadBuffer(4<<10))

			return &deafConn{Conn: conn, deaf: deaf, closed: make(chan struct{})}, nil
		},
	})
	srv.connect(t, "gateway")
	close(deaf)
	srv.node.mesh.say(10_000)
	eventually(t, srv.isStuck, "the node cannot send any more")

	srv.comms.Disable()

	var stopping sync.WaitGroup

	stopping.Go(func() { srv.stop(t) }) // both limits count from the moment when comms stopped
	waitForNobody(t)
	stopping.Wait()
}

// isStuck reports whether the node waits to send: only then does its queue overflow.
func (s *testServer) isStuck() bool { return s.comms.counters().DroppedQueueFull > 0 }

// smallBuffers returns a listener whose connections hold little data for a device that
// does not read.
func smallBuffers(t *testing.T) net.Listener {
	t.Helper()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)

	return smallBufferListener{listener}
}

type smallBufferListener struct{ net.Listener }

func (l smallBufferListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, fmt.Errorf("accept: %w", err)
	}

	if err := conn.(*net.TCPConn).SetWriteBuffer(4 << 10); err != nil {
		return nil, fmt.Errorf("limit the send buffer: %w", err)
	}

	return conn, nil
}

// deafConn stops reading once deaf is closed.
type deafConn struct {
	net.Conn
	deaf, closed chan struct{}
	once         sync.Once
}

func (c *deafConn) Read(p []byte) (int, error) {
	select {
	case <-c.deaf:
		<-c.closed

		return 0, net.ErrClosed
	default:
		return c.Conn.Read(p) //nolint:wrapcheck // a connection returns the errors of the one inside
	}
}

func (c *deafConn) Close() error {
	c.once.Do(func() { close(c.closed) })

	return c.Conn.Close()
}

func TestRoapi_Status(t *testing.T) {
	srv := startServer(t, serverOptions{})
	client, ctx, _ := srv.rpc(t, nil)

	status := func() *roapiv1.GetRoapiStatusResponse {
		response, err := client.GetRoapiStatus(ctx, &roapiv1.GetRoapiStatusRequest{})
		require.NoError(t, err)

		return response
	}
	nobody := &roapiv1.GetRoapiStatusResponse{Talker: roapiv1.Talker_TALKER_NOBODY}

	assert.True(t, proto.Equal(nobody, status()), "nobody is connected: %v", status())

	began := time.Now()
	d := srv.connect(t, "gateway")
	first := status()
	assert.True(t, first.GetConnected())
	assert.Equal(t, "gateway", first.GetName())
	assert.Equal(t, "1.2.3", first.GetVersion())
	assert.Equal(t, d.conns.address(), first.GetAddress())
	assert.Equal(t, roapiv1.Talker_TALKER_NOBODY, first.GetTalker())
	assert.Positive(t, first.GetConnectedFor().AsDuration())
	assert.LessOrEqual(t, first.GetConnectedFor().AsDuration(), time.Since(began))

	talks := func(talker roapiv1.Talker) {
		t.Helper()
		eventually(t, func() bool { return status().GetTalker() == talker }, talker.String())
	}

	d.startTalk(t, 1)
	talks(roapiv1.Talker_TALKER_DEVICE)
	d.send(t, talkEnd(1))
	talks(roapiv1.Talker_TALKER_NOBODY)

	srv.node.mesh.say(10_000)
	talks(roapiv1.Talker_TALKER_MESH)
	srv.node.headset.say(10_000)
	talks(roapiv1.Talker_TALKER_HEADSET)

	assert.Greater(t, status().GetConnectedFor().AsDuration(), first.GetConnectedFor().AsDuration())

	srv.comms.Disable()
	assert.True(t, proto.Equal(nobody, status()), "comms is off: %v", status())
}

func TestRoapi_Log(t *testing.T) {
	const name = "a \"b\"\n{\"level\":\"x\"}"

	srv := startServer(t, serverOptions{auth: true})

	// Devices that are refused, before and after the slot was theirs.
	for _, first := range []*roapiv1.StreamAudioRequest{
		audio(1, 0, nil),
		helloFrom(&roapiv1.Hello{Name: "lost", Format: 1, Talkgroup: 31}),
	} {
		_, err := func() ([]*roapiv1.StreamAudioResponse, error) {
			d := srv.open(t, bearer(srv.token))
			d.send(t, first)

			return d.receiveEnd(t)
		}()
		require.Error(t, err)
	}

	assert.Empty(t, srv.log.entries(t), "a device that keeps trying does not fill the log")

	ends := []struct {
		reason string
		end    func(d *device)
	}{
		{"the device ended the session", func(d *device) { require.NoError(t, d.stream.CloseRequest()) }},
		{"the connection to the device was lost", func(d *device) { d.conns.cut() }},
		{"the connection to the device was lost", func(d *device) { require.NoError(t, d.stream.CloseResponse()) }},
		{"the connection to the device was lost", func(d *device) {
			srv.node.mesh.say(1000)
			require.NotNil(t, d.receive(t).GetTalkStart())
			d.conns.cut()
		}},
		{"radio over API stopped", func(*device) { srv.comms.Disable() }},
	}
	for i, tt := range ends {
		d := srv.connect(t, name)
		tt.end(d)
		waitForNobody(t)
		eventually(t, func() bool { return !srv.node.hasDevice() }, "the engine has cleaned up")

		entries := srv.log.entries(t)
		require.Len(t, entries, 2*(i+1), "one line when it connects and one when it leaves")

		for j, message := range []string{"roapi: device connected", "roapi: device left"} {
			entry := entries[2*i+j]
			assert.Equal(t, message, entry["message"])
			assert.Equal(t, "info", entry["level"])
			assert.Equal(t, name, entry["device"])
			assert.Equal(t, "1.2.3", entry["version"])
			assert.Equal(t, d.conns.address(), entry["address"])
		}

		assert.Equal(t, tt.reason, entries[2*i+1]["reason"])
	}

	assert.False(t, strings.Contains(srv.log.String(), srv.token), "the token is never logged")
}

// TestRoapi_SettingsChange saves the settings while a device is connected, which restarts
// comms.
func TestRoapi_SettingsChange(t *testing.T) {
	srv := startServer(t, serverOptions{})
	d := srv.connect(t, "gateway")
	httpClient, _ := srv.transport(t)
	settings := commsv1connect.NewCommsServiceClient(httpClient, srv.url)

	_, err := settings.UpdateCommsConfig(t.Context(), &commsv1.UpdateCommsConfigRequest{EnableComms: true})
	require.NoError(t, err)

	_, err = d.receiveEnd(t)
	assertRefused(t, connect.CodeUnavailable, "stopped", err)

	srv.connect(t, "gateway").startTalk(t, 1)
}

// TestRoapi_TokenBecomesRequired requires the token while devices without one are there. None
// may stay or get in, not even one that has opened its stream before and says hello after.
func TestRoapi_TokenBecomesRequired(t *testing.T) {
	srv := startServer(t, serverOptions{auth: true, readTimeout: tooLong})
	httpClient, _ := srv.transport(t)
	settings := commsv1connect.NewCommsServiceClient(httpClient, srv.url)

	setRequired := func(token bool) {
		t.Helper()

		ctx, call := connect.NewClientContext(t.Context())
		call.RequestHeader().Set("Authorization", "Bearer "+srv.session)

		_, err := settings.UpdateCommsConfig(ctx, &commsv1.UpdateCommsConfigRequest{EnableComms: true, RoapiTokenRequired: &token})
		assert.NoError(t, err)
	}

	connected := srv.open(t, nil)
	connected.send(t, hello("connected"))
	assert.NotNil(t, connected.receive(t).GetReady())

	early := srv.open(t, nil)
	earlyWithToken := srv.open(t, bearer(srv.token))

	eventually(t, func() bool { return handlersRunning() == 3 }, "the streams are open")
	setRequired(true)

	_, err := connected.receiveEnd(t)
	assertRefused(t, connect.CodeUnavailable, "stopped", err)

	early.send(t, hello("early"))
	_, err = early.receiveEnd(t)
	assertRefused(t, connect.CodeUnauthenticated, "access token", err)
	assert.Zero(t, srv.comms.counters().Sessions, "it never had the session")

	earlyWithToken.send(t, hello("early"))
	assert.NotNil(t, earlyWithToken.receive(t).GetReady(), "it has the token")

	late := srv.open(t, nil)
	_, err = late.receiveEnd(t)
	assertCode(t, connect.CodeUnauthenticated, err)

	setRequired(false)
	_, err = earlyWithToken.receiveEnd(t)
	assertRefused(t, connect.CodeUnavailable, "stopped", err)

	again := srv.open(t, nil)
	again.send(t, hello("again"))
	assert.NotNil(t, again.receive(t).GetReady(), "no token is required any more")
}

// TestRoapi_AsksForTheTokenLast requires the token while the stream asks for the engine. The
// engine that it gets may be the new one, so it has to look at the token after that.
func TestRoapi_AsksForTheTokenLast(t *testing.T) {
	var required atomic.Bool

	srv := startHandler(t, spyCodec{}, handlers.WithResponseController, func(s *handlers.RoapiService) {
		s.Service = func() *comms.Service {
			required.Store(true)

			return comms.Default()
		}
		s.Allowed = func(http.Header) bool { return !required.Load() }
	})

	d := srv.open(t, nil)
	d.send(t, hello("gateway"))
	_, err := d.receiveEnd(t)
	assertRefused(t, connect.CodeUnauthenticated, "access token", err)
	assert.Zero(t, srv.comms.counters().Sessions)
}

// handlersRunning returns how many streams have reached StreamAudio.
func handlersRunning() int {
	count := 0

	for _, stack := range streamGoroutines() {
		if strings.Contains(stack, "RoapiService).StreamAudio(") {
			count++
		}
	}

	return count
}

// TestRoapi_Compression checks that the node sends everything as it is. To compress costs a
// small router much more than all else that it does with a frame. It still understands a
// device that compresses. Every ConnectRPC client says that it accepts gzip.
func TestRoapi_Compression(t *testing.T) {
	const frames = 3

	for name, tt := range map[string]struct {
		options []connect.ClientOption
		sends   string
	}{
		"a client with the defaults":    {nil, ""},
		"a client that compresses, too": {[]connect.ClientOption{connect.WithSendGzip()}, "gzip"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := startServer(t, serverOptions{})
			httpClient, _ := srv.transport(t)
			spy := &spyTransport{RoundTripper: httpClient.Transport}

			ctx, cancel := context.WithTimeout(t.Context(), tooLong)
			defer cancel()

			stream, err := roapiv1connect.NewRoapiServiceClient(&http.Client{Transport: spy}, srv.url, tt.options...).StreamAudio(ctx)
			require.NoError(t, err)

			d := &device{stream: stream}
			d.send(t, hello("gateway"))
			require.NotNil(t, d.receive(t).GetReady())
			require.Contains(t, spy.request.Get("Connect-Accept-Encoding"), "gzip")
			require.Equal(t, tt.sends, spy.request.Get("Connect-Content-Encoding"))
			eventually(t, srv.node.hasDevice, "the node knows the device")

			d.startTalk(t, 1)

			for number := range frames {
				d.send(t, audio(1, uint32(number), frame(number)))
			}

			d.send(t, talkEnd(1))
			eventually(t, func() bool { return !srv.node.isTransmitting() }, "the talk ends")
			assertFrames(t, frames, srv.node.sentFrames())

			srv.node.mesh.say(frames)
			require.NotNil(t, d.receive(t).GetTalkStart())

			for number := range frames {
				assert.True(t, bytes.Equal(frame(number), d.receive(t).GetAudio().GetData()))
			}

			require.NotNil(t, d.receive(t).GetTalkEnd())
			srv.comms.Disable()

			_, err = d.receiveEnd(t)
			assertCode(t, connect.CodeUnavailable, err)

			// Connect puts a byte of flags and the length before each message.
			messages := 0

			for rest := spy.response.Bytes(); len(rest) > 0; messages++ {
				assert.Zero(t, rest[0]&1, "message %d is not compressed", messages)
				rest = rest[5+binary.BigEndian.Uint32(rest[1:]):]
			}

			assert.GreaterOrEqual(t, messages, 1+1+1+frames+1+1, "Ready, the result, a talk and the reason")
		})
	}
}

// spyTransport keeps the headers of the last request and the body of its answer.
type spyTransport struct {
	http.RoundTripper

	request  http.Header
	response bytes.Buffer
}

func (s *spyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	s.request = r.Header.Clone()

	response, err := s.RoundTripper.RoundTrip(r)
	if err != nil {
		return nil, fmt.Errorf("round trip: %w", err)
	}

	response.Body = struct {
		io.Reader
		io.Closer
	}{io.TeeReader(response.Body, &s.response), response.Body}

	return response, nil
}

// TestRoapi_Preflight shows that the stream's own route leaves the preflight of a browser
// as it is for every other call, which means before any token or login.
func TestRoapi_Preflight(t *testing.T) {
	const origin = "http://10.41.1.1:8081"

	srv := startServer(t, serverOptions{auth: true})
	client, _ := srv.transport(t)

	preflight := func(path string) (int, http.Header) {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, srv.url+path, http.NoBody)
		require.NoError(t, err)
		request.Header.Set("Origin", origin)
		request.Header.Set("Access-Control-Request-Method", http.MethodPost)

		response, err := client.Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		response.Header.Del("Date")

		return response.StatusCode, response.Header
	}

	status, header := preflight(roapiv1connect.RoapiServiceStreamAudioProcedure)
	assert.Equal(t, http.StatusNoContent, status)
	assert.Equal(t, origin, header.Get("Access-Control-Allow-Origin"))

	wantStatus, want := preflight(dashboardStatusPath)
	assert.Equal(t, wantStatus, status)
	assert.Equal(t, want, header)
}

// TestRoapi_IgnoredMessages sends what a node has to ignore.
func TestRoapi_IgnoredMessages(t *testing.T) {
	unknown := &roapiv1.StreamAudioRequest{}
	unknown.ProtoReflect().SetUnknown(protowire.AppendBytes(protowire.AppendTag(nil, 99, protowire.BytesType), []byte("new")))

	srv := startServer(t, serverOptions{})
	d := srv.connect(t, "gateway")

	d.startTalk(t, 1)

	for _, m := range []*roapiv1.StreamAudioRequest{{}, unknown, hello("another"), {Message: &roapiv1.StreamAudioRequest_Heartbeat{}}} {
		d.send(t, m)
	}

	d.send(t, audio(1, 0, frame(0)))
	eventually(t, func() bool { return len(srv.node.sentFrames()) == 1 }, "the talk goes on")
	assert.Equal(t, "gateway", srv.comms.status().Device.Name)
}

// TestRoapi_MessageSize sends messages of the largest size that the node takes and one
// byte more.
func TestRoapi_MessageSize(t *testing.T) {
	const limit = 16 << 10

	sized := func(size int) *roapiv1.StreamAudioRequest {
		m := audio(1, 0, make([]byte, size))
		for proto.Size(m) > size {
			m.GetAudio().Data = m.GetAudio().GetData()[1:]
		}

		require.Equal(t, size, proto.Size(m))

		return m
	}

	srv := startServer(t, serverOptions{})
	d := srv.connect(t, "gateway")
	d.startTalk(t, 1)
	d.send(t, sized(limit))
	eventually(t, func() bool { return srv.comms.counters().DroppedSize == 1 }, "it is no frame, so the engine drops it")
	require.True(t, srv.comms.status().Connected)

	d.sendLast(t, sized(limit+1))

	_, err := d.receiveEnd(t)
	assertCode(t, connect.CodeResourceExhausted, err)
	waitForNobody(t)
}

// TestRoapi_InvalidMessage sends a message that breaks the rules of the proto file.
func TestRoapi_InvalidMessage(t *testing.T) {
	srv := startServer(t, serverOptions{})
	d := srv.connect(t, "gateway")
	d.send(t, hello(""))

	_, err := d.receiveEnd(t)
	assertCode(t, connect.CodeInvalidArgument, err)
	waitForNobody(t)
}

// TestRoapi_CutOffMessage ends the stream in the middle of a message. That is a mistake of
// the device, not the end of the session that it is when the message is complete.
func TestRoapi_CutOffMessage(t *testing.T) {
	srv := startServer(t, serverOptions{})
	client, _ := srv.transport(t)

	message, err := proto.Marshal(hello("gateway"))
	require.NoError(t, err)

	whole := append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...)

	for name, tt := range map[string]struct {
		more []byte
		want string
	}{
		"complete":            {nil, "{}"},
		"within its length":   {whole[:3], "invalid_argument"},
		"within its contents": {whole[:len(whole)-1], "invalid_argument"},
	} {
		t.Run(name, func(t *testing.T) {
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.url+roapiv1connect.RoapiServiceStreamAudioProcedure,
				bytes.NewReader(slices.Concat(whole, tt.more)))
			require.NoError(t, err)
			request.Header.Set("Content-Type", "application/connect+proto")

			response, err := client.Do(request)
			require.NoError(t, err)
			t.Cleanup(func() { _ = response.Body.Close() })

			answer, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			assert.Contains(t, string(answer), tt.want)
			waitForNobody(t)
		})
	}
}

// ── the handler without the server ───────────────────────────────────────────

// spyCodec is the codec for protobuf messages. It also shows each audio message to the
// test, right before it is written out or after it was read.
type spyCodec struct {
	writing  func(m *roapiv1.StreamAudioResponse) error
	read     func()
	readyErr error // why Ready cannot be written
}

func (c spyCodec) Name() string { return "proto" }

func (c spyCodec) Marshal(v any) ([]byte, error) {
	if m, ok := v.(*roapiv1.StreamAudioResponse); ok {
		switch {
		case m.GetAudio() != nil:
			if err := c.writing(m); err != nil {
				return nil, err
			}
		case m.GetReady() != nil && c.readyErr != nil:
			return nil, c.readyErr
		}
	}

	return proto.Marshal(v.(proto.Message)) //nolint:wrapcheck // connect's own codec returns it like this
}

func (c spyCodec) Unmarshal(data []byte, v any) error {
	if err := proto.Unmarshal(data, v.(proto.Message)); err != nil {
		return fmt.Errorf("unmarshal: %w", err)
	}

	if m, ok := v.(*roapiv1.StreamAudioRequest); ok && m.GetAudio() != nil {
		c.read()
	}

	return nil
}

// startHandler serves the handler alone. wrap is what stands between it and the server.
func startHandler(t *testing.T, codec connect.Codec, wrap func(http.Handler) http.Handler, changes ...func(*handlers.RoapiService)) *testServer {
	t.Helper()

	srv := &testServer{node: newFakeNode(), log: &fakeLog{}}
	log := zerolog.New(srv.log)
	srv.comms = &fakeComms{node: srv.node, log: log}
	require.NoError(t, srv.comms.Enable())
	t.Cleanup(srv.comms.Disable)

	service := &handlers.RoapiService{Log: log, Service: comms.Default, Allowed: func(http.Header) bool { return true }}
	for _, change := range changes {
		change(service)
	}

	_, handler := roapiv1connect.NewRoapiServiceHandler(service, connect.WithCodec(codec))

	listening := httptest.NewUnstartedServer(wrap(handler))
	listening.Config.Protocols = new(http.Protocols)
	listening.Config.Protocols.SetUnencryptedHTTP2(true)
	listening.Config.ConnContext = handlers.WithConn
	listening.Start()
	t.Cleanup(listening.Close)

	srv.url = listening.URL

	return srv
}

// TestRoapi_FramesKeepTheirData lets frames wait in the engine while more arrive. If the
// handler used the memory of a frame again, those that wait would change.
func TestRoapi_FramesKeepTheirData(t *testing.T) {
	const frames = 12

	var read atomic.Int32

	srv := startHandler(t, spyCodec{read: func() { read.Add(1) }}, handlers.WithResponseController)
	d := srv.connect(t, "gateway")
	d.startTalk(t, 1)

	resume := srv.node.holdSending()
	t.Cleanup(resume)

	for number := range frames {
		d.send(t, audio(1, uint32(number), frame(number)))
	}

	eventually(t, func() bool { return read.Load() == frames }, "the handler has read all of them")
	assert.Empty(t, srv.node.sentFrames(), "the engine still waits with the first one")
	resume()

	eventually(t, func() bool { return len(srv.node.sentFrames()) == frames }, "the engine has carried them")
	assertFrames(t, frames, srv.node.sentFrames())
}

// TestRoapi_LostHasOneName loses the connection. The reader, the writer and the request's
// context all show it, and which is noticed first is up to chance. Here only one of them
// can be, and the reason in the log has to be the same.
func TestRoapi_LostHasOneName(t *testing.T) {
	lose := func(t *testing.T, talk bool, before func(r *http.Request) *http.Request, after func()) {
		t.Helper()

		srv := startHandler(t, spyCodec{writing: func(*roapiv1.StreamAudioResponse) error { return nil }}, func(next http.Handler) http.Handler {
			return handlers.WithResponseController(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, before(r))
			}))
		})
		d := srv.connect(t, "gateway")

		if talk {
			srv.node.mesh.say(10_000)
			require.NotNil(t, d.receive(t).GetTalkStart())
		}

		d.conns.cut()
		eventually(t, func() bool { return !srv.node.hasDevice() }, "the session has ended")
		after()
		waitForNobody(t)

		entries := srv.log.entries(t)
		require.Len(t, entries, 2)
		assert.Equal(t, "the connection to the device was lost", entries[1]["reason"])
	}

	// The server breaks the request's body a moment before it cancels the context.
	t.Run("reader", func(t *testing.T) {
		lose(t, false, func(r *http.Request) *http.Request {
			return r.WithContext(context.WithoutCancel(r.Context()))
		}, func() {})
	})

	t.Run("writer", func(t *testing.T) {
		ended := make(chan struct{})

		lose(t, true, func(r *http.Request) *http.Request {
			r = r.WithContext(silentContext{Context: context.WithoutCancel(r.Context()), request: r.Context()})
			r.Body = silentBody{ReadCloser: r.Body, ended: ended}

			return r
		}, func() { close(ended) })
	})
}

// silentContext is canceled with the request, but does not wake anybody who waits for it.
type silentContext struct {
	context.Context //nolint:containedctx // it is a context

	request context.Context //nolint:containedctx // as above
}

func (c silentContext) Err() error { return c.request.Err() } //nolint:wrapcheck // the context's own error is what callers compare

// silentBody keeps an error to itself until the session has ended.
type silentBody struct {
	io.ReadCloser

	ended chan struct{}
}

func (b silentBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		<-b.ended
	}

	return n, err //nolint:wrapcheck // the error is passed on as it is
}

// TestRoapi_EndsWhileTheEngineIsBehind loses a device while its messages pile up in front
// of the engine. The stream must not wait for the engine then.
func TestRoapi_EndsWhileTheEngineIsBehind(t *testing.T) {
	// One frame is with the engine and 16 wait for it. The handler has the next one.
	const taken = 1 + 16 + 1

	var read atomic.Int32

	srv := startHandler(t, spyCodec{read: func() { read.Add(1) }}, handlers.WithResponseController)
	d := srv.connect(t, "gateway")
	d.startTalk(t, 1)

	resume := srv.node.holdSending()
	t.Cleanup(resume)

	for number := range 2 * taken {
		d.send(t, audio(1, uint32(number), frame(number)))
	}

	eventually(t, func() bool { return read.Load() == taken }, "the handler waits for the engine")
	d.conns.cut()
	waitForNobody(t)
	assert.EqualValues(t, taken, read.Load(), "the device is held back")
	assert.True(t, srv.node.isTransmitting(), "the engine still waits too")

	resume()
	eventually(t, func() bool { return !srv.node.isTransmitting() }, "the engine ends the talk")
}

// TestRoapi_ReadyCannotBeSent has a node that fails to write its first message.
func TestRoapi_ReadyCannotBeSent(t *testing.T) {
	srv := startHandler(t, spyCodec{readyErr: errors.New("no more memory")}, handlers.WithResponseController)
	d := srv.open(t, nil)
	d.send(t, hello("gateway"))

	before, err := d.receiveEnd(t)
	assert.Empty(t, before)
	assertRefused(t, connect.CodeInternal, "no more memory", err)
	waitForNobody(t)
	assert.False(t, srv.comms.status().Connected, "the slot is free again")
	assert.Empty(t, srv.log.entries(t), "the device was never connected")
}

// TestRoapi_BufferIsFreeAfterAFailedSend has a node that fails to write each frame. The
// buffer of the frame has to come back all the same, for the next session to use.
func TestRoapi_BufferIsFreeAfterAFailedSend(t *testing.T) {
	const sessions = 20

	// With one processor, the pool gives out the buffer that came back last.
	processors := runtime.GOMAXPROCS(1)

	t.Cleanup(func() { runtime.GOMAXPROCS(processors) })

	pcm := make(map[*byte]bool)
	srv := startHandler(t, spyCodec{writing: func(m *roapiv1.StreamAudioResponse) error {
		pcm[&m.GetAudio().GetData()[0]] = true

		return errors.New("no more memory")
	}}, handlers.WithResponseController)

	for range sessions {
		d := srv.connect(t, "gateway")
		srv.node.mesh.say(1)

		_, err := d.receiveEnd(t)
		assertRefused(t, connect.CodeInternal, "no more memory", err)
		waitForNobody(t)
		eventually(t, func() bool { return !srv.node.hasDevice() }, "the engine has cleaned up")
	}

	assert.Less(t, len(pcm), sessions, "the buffers are given back") // see the next test
}

// TestRoapi_BufferIsFreeOnlyAfterSend writes each frame of a talk out only when the engine
// has filled the buffer of the next one. A buffer that was given back too early would hold
// that next frame by then.
func TestRoapi_BufferIsFreeOnlyAfterSend(t *testing.T) {
	const frames = 40

	// With one processor, the pool gives out the buffer that came back last.
	processors := runtime.GOMAXPROCS(1)

	t.Cleanup(func() { runtime.GOMAXPROCS(processors) })

	var (
		srv     *testServer
		pcm     = make(map[*byte]bool)
		written = make(map[*roapiv1.StreamAudioResponse]bool)
	)

	srv = startHandler(t, spyCodec{read: func() {}, writing: func(m *roapiv1.StreamAudioResponse) error {
		pcm[&m.GetAudio().GetData()[0]] = true
		written[m] = true

		ticker := time.NewTicker(frameTime / 10)
		defer ticker.Stop()

		next := min(int64(m.GetAudio().GetSequence())+2, frames)
		for srv.comms.counters().FramesToDevice < next {
			<-ticker.C
		}

		return nil
	}}, handlers.WithResponseController)
	d := srv.connect(t, "gateway")
	srv.node.mesh.say(frames)
	require.NotNil(t, d.receive(t).GetTalkStart())

	var got [][]byte
	for range frames {
		got = append(got, d.receive(t).GetAudio().GetData())
	}

	assertFrames(t, frames, got)
	require.NotNil(t, d.receive(t).GetTalkEnd())

	// The end of the talk was written after the last frame, so the maps are complete. If no
	// buffer came back, there would be one for each frame. There is no lower limit to rely
	// on: with the race detector, a sync.Pool drops every fourth buffer that it is given.
	assert.Less(t, len(pcm), frames, "the buffers are given back")
	assert.Len(t, written, 1, "one message serves for all frames")
}

// noNotifier is a ResponseWriter that has deadlines, but cannot tell when the stream ends.
type noNotifier struct {
	http.ResponseWriter
	http.Flusher
}

func (w noNotifier) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// TestRoapi_NeedsItsOwnRoute shows that the stream fails at once when the node could not end
// it later. It would otherwise end with the server's read timeout, or stay.
func TestRoapi_NeedsItsOwnRoute(t *testing.T) {
	type noDeadlines struct {
		http.ResponseWriter
		http.Flusher
		http.CloseNotifier //nolint:staticcheck // the handler asks for it
	}

	// with serves the handler with another ResponseWriter.
	with := func(change func(w http.ResponseWriter) http.ResponseWriter) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handlers.WithResponseController(next).ServeHTTP(change(w), r)
			})
		}
	}

	for name, wrap := range map[string]func(http.Handler) http.Handler{
		"no controller": func(next http.Handler) http.Handler { return next },
		"no connection": func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handlers.WithResponseController(next).ServeHTTP(w, r.WithContext(handlers.WithConn(r.Context(), nil)))
			})
		},
		"no word of the stream's end": with(func(w http.ResponseWriter) http.ResponseWriter {
			return noNotifier{w, w.(http.Flusher)}
		}),
		"no deadlines": with(func(w http.ResponseWriter) http.ResponseWriter {
			return noDeadlines{w, w.(http.Flusher), w.(http.CloseNotifier)} //nolint:staticcheck // as above
		}),
	} {
		t.Run(name, func(t *testing.T) {
			srv := startHandler(t, spyCodec{}, wrap)
			d := srv.open(t, nil)
			d.sendLast(t, hello("gateway"))

			before, err := d.receiveEnd(t)
			assert.Empty(t, before)
			assertCode(t, connect.CodeInternal, err)
			assert.Zero(t, srv.comms.counters().Sessions)
			require.Len(t, srv.log.entries(t), 1)
			assert.Equal(t, "error", srv.log.entries(t)[0]["level"])
		})
	}
}
