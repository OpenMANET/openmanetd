package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	gorillaws "github.com/gorilla/websocket"
	commsv1 "github.com/openmanet/openmanetd/internal/api/openmanet/comms/v1"
	"github.com/openmanet/openmanetd/internal/api/openmanet/comms/v1/commsv1connect"
	"github.com/openmanet/openmanetd/internal/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/emptypb"
)

// mockCommsClient records calls to the comms RPC service.
type mockCommsClient struct {
	setSendCalls         []setSendCall
	setReceiveCalls      []setReceiveCall
	selectTalkGroupCalls []int32
	pttCalls             []int32
	statusResp           *commsv1.GetCommsStatusResponse
	pttResp              *commsv1.SendPTTEventResponse
	pttErr               error
	// pttHook runs inside SendPTTEvent, while the RPC is in flight.
	pttHook   func()
	linkResp  *commsv1.GetLinkAlertsConfigResponse
	linkErr   error
	linkCalls int
	txOpens   int
	// linkBlock makes GetLinkAlertsConfig block until its ctx is done, as a
	// wedged daemon would, and return ctx.Err().
	linkBlock bool
}

// fakeWSClient is a wsClient that records sent frames and the TX block flag.
type fakeWSClient struct {
	mu      sync.Mutex // protects the fields below
	sent    [][]byte
	blocked bool
	held    bool
}

func (f *fakeWSClient) Send(data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.sent = append(f.sent, data)
}

func (f *fakeWSClient) SetTXBlocked(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.blocked = on
}

func (f *fakeWSClient) TXBlocked() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.blocked
}

func (f *fakeWSClient) SetPTTHeld(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.held = on
}

func (f *fakeWSClient) PTTHeld() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.held
}

func (f *fakeWSClient) RemoteAddr() string { return "fake" }

func (f *fakeWSClient) sentFrames() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()

	return append([][]byte(nil), f.sent...)
}

type setSendCall struct {
	talkgroup int32
	enabled   bool
}

type setReceiveCall struct {
	talkgroup int32
	enabled   bool
}

func (m *mockCommsClient) GetCommsConfig(_ context.Context, _ *emptypb.Empty) (*commsv1.GetCommsConfigResponse, error) {
	return &commsv1.GetCommsConfigResponse{}, nil
}

func (m *mockCommsClient) UpdateCommsConfig(_ context.Context, _ *commsv1.UpdateCommsConfigRequest) (*commsv1.UpdateCommsConfigResponse, error) {
	return &commsv1.UpdateCommsConfigResponse{}, nil
}

func (m *mockCommsClient) GetCommsStatus(_ context.Context, _ *emptypb.Empty) (*commsv1.GetCommsStatusResponse, error) {
	return m.statusResp, nil
}

func (m *mockCommsClient) SetSendTalkGroup(_ context.Context, req *commsv1.SetSendTalkGroupRequest) (*commsv1.SetSendTalkGroupResponse, error) {
	m.setSendCalls = append(m.setSendCalls, setSendCall{req.Talkgroup, req.Enabled})

	return &commsv1.SetSendTalkGroupResponse{Success: true}, nil
}

func (m *mockCommsClient) SetReceiveTalkGroup(_ context.Context, req *commsv1.SetReceiveTalkGroupRequest) (*commsv1.SetReceiveTalkGroupResponse, error) {
	m.setReceiveCalls = append(m.setReceiveCalls, setReceiveCall{req.Talkgroup, req.Enabled})

	return &commsv1.SetReceiveTalkGroupResponse{Success: true}, nil
}

func (m *mockCommsClient) SelectTalkGroup(_ context.Context, req *commsv1.SelectTalkGroupRequest) (*commsv1.SelectTalkGroupResponse, error) {
	m.selectTalkGroupCalls = append(m.selectTalkGroupCalls, req.Talkgroup)

	return &commsv1.SelectTalkGroupResponse{Success: true}, nil
}

func (m *mockCommsClient) StreamTalkGroupEvents(_ context.Context, _ *emptypb.Empty) (*connect.ServerStreamForClient[commsv1.StreamTalkGroupEventsResponse], error) {
	return nil, nil
}

func (m *mockCommsClient) SendPTTEvent(_ context.Context, req *commsv1.SendPTTEventRequest) (*commsv1.SendPTTEventResponse, error) {
	m.pttCalls = append(m.pttCalls, req.Event)

	if m.pttHook != nil {
		m.pttHook()
	}

	if m.pttErr != nil {
		return nil, m.pttErr
	}

	if m.pttResp != nil {
		return m.pttResp, nil
	}

	return &commsv1.SendPTTEventResponse{Success: true}, nil
}

func (m *mockCommsClient) StreamAudioTx(_ context.Context) (*connect.ClientStreamForClientSimple[commsv1.StreamAudioTxRequest, commsv1.StreamAudioTxResponse], error) {
	m.txOpens++

	return nil, errors.New("no stream in tests")
}

func (m *mockCommsClient) StreamAudioRx(_ context.Context, _ *commsv1.StreamAudioRxRequest) (*connect.ServerStreamForClient[commsv1.StreamAudioRxResponse], error) {
	return nil, nil
}

func (m *mockCommsClient) GetAudioMixer(_ context.Context, _ *emptypb.Empty) (*commsv1.GetAudioMixerResponse, error) {
	return &commsv1.GetAudioMixerResponse{}, nil
}

func (m *mockCommsClient) GetLinkAlertsConfig(ctx context.Context, _ *commsv1.GetLinkAlertsConfigRequest) (*commsv1.GetLinkAlertsConfigResponse, error) {
	m.linkCalls++

	if m.linkBlock {
		<-ctx.Done()

		return nil, fmt.Errorf("get link alerts config: %w", ctx.Err())
	}

	return m.linkResp, m.linkErr
}

func (m *mockCommsClient) UpdateLinkAlertsConfig(_ context.Context, _ *commsv1.UpdateLinkAlertsConfigRequest) (*commsv1.UpdateLinkAlertsConfigResponse, error) {
	return nil, nil
}

func (m *mockCommsClient) UpdateAudioMixer(_ context.Context, _ *commsv1.UpdateAudioMixerRequest) (*commsv1.UpdateAudioMixerResponse, error) {
	return &commsv1.UpdateAudioMixerResponse{}, nil
}

func newTestBridge() (*Bridge, *mockCommsClient) {
	comms := &mockCommsClient{}
	hub := websocket.NewHub(nil)
	b := NewBridge(hub, comms)

	return b, comms
}

// TestWSChannelForTalkgroup pins the talkgroup→WS-channel-byte mapping used
// by the audio RX loop. Zero (a daemon that predates the talkgroup field)
// and out-of-range values fall back to channel 1 so audio keeps flowing.
func TestWSChannelForTalkgroup(t *testing.T) {
	tests := []struct {
		name      string
		talkgroup int32
		want      byte
	}{
		{name: "zero falls back to 1", talkgroup: 0, want: 1},
		{name: "channel 1", talkgroup: 1, want: 1},
		{name: "channel 2", talkgroup: 2, want: 2},
		{name: "channel 5", talkgroup: 5, want: 5},
		{name: "max byte", talkgroup: 255, want: 255},
		{name: "above byte range falls back", talkgroup: 256, want: 1},
		{name: "negative falls back", talkgroup: -3, want: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := wsChannel(tc.talkgroup); got != tc.want {
				t.Errorf("wsChannel(%d): got %d, want %d", tc.talkgroup, got, tc.want)
			}
		})
	}
}

func TestBridge_HandleTXToggle(t *testing.T) {
	b, comms := newTestBridge()

	client := &websocket.Client{}

	// TX toggle on for channel 2.
	data := []byte{websocket.OpcodeTXToggle, 2, 1}
	b.HandleMessage(client, data)

	if len(comms.setSendCalls) != 1 {
		t.Fatalf("expected 1 SetSendTalkGroup call, got %d", len(comms.setSendCalls))
	}

	if comms.setSendCalls[0].talkgroup != 2 {
		t.Errorf("talkgroup = %d, want 2", comms.setSendCalls[0].talkgroup)
	}

	if !comms.setSendCalls[0].enabled {
		t.Error("enabled = false, want true")
	}
}

func TestBridge_HandleRXToggle(t *testing.T) {
	b, comms := newTestBridge()

	client := &websocket.Client{}

	// RX toggle off for channel 5.
	data := []byte{websocket.OpcodeRXToggle, 5, 0}
	b.HandleMessage(client, data)

	if len(comms.setReceiveCalls) != 1 {
		t.Fatalf("expected 1 SetReceiveTalkGroup call, got %d", len(comms.setReceiveCalls))
	}

	if comms.setReceiveCalls[0].talkgroup != 5 {
		t.Errorf("talkgroup = %d, want 5", comms.setReceiveCalls[0].talkgroup)
	}

	if comms.setReceiveCalls[0].enabled {
		t.Error("enabled = true, want false")
	}
}

func TestBridge_HandleRXAllOn(t *testing.T) {
	b, _ := newTestBridge()
	client := &websocket.Client{}

	data := []byte{websocket.OpcodeRXAllOn}
	b.HandleMessage(client, data)

	// Verify client state.
	for i := byte(0); i < websocket.MaxChannels; i++ {
		if !client.IsRXEnabled(i) {
			t.Errorf("channel %d RX should be enabled", i)
		}
	}
}

func TestBridge_HandleRXAllOff(t *testing.T) {
	b, _ := newTestBridge()
	client := &websocket.Client{}
	client.SetAllRX(true)

	data := []byte{websocket.OpcodeRXAllOff}
	b.HandleMessage(client, data)

	for i := byte(0); i < websocket.MaxChannels; i++ {
		if client.IsRXEnabled(i) {
			t.Errorf("channel %d RX should be disabled", i)
		}
	}
}

func TestBridge_HandleTXAllOn(t *testing.T) {
	b, _ := newTestBridge()
	client := &websocket.Client{}

	data := []byte{websocket.OpcodeTXAllOn}
	b.HandleMessage(client, data)
	// TX all on should not panic; TX state is internal to client.
}

func TestBridge_HandleTXAllOff(t *testing.T) {
	b, _ := newTestBridge()
	client := &websocket.Client{}

	data := []byte{websocket.OpcodeTXAllOff}
	b.HandleMessage(client, data)
	// TX all off should not panic.
}

func TestBridge_HandleEmptyMessage(t *testing.T) {
	b, _ := newTestBridge()
	client := &websocket.Client{}

	// Should not panic.
	b.HandleMessage(client, nil)
	b.HandleMessage(client, []byte{})
}

func TestBridge_HandleUnknownOpcode(t *testing.T) {
	b, _ := newTestBridge()
	client := &websocket.Client{}

	// Should not panic.
	b.HandleMessage(client, []byte{0xFF})
}

// TestBridge_HandleSendPTTEvent pins that the event reaches the RPC unchanged.
// The constants' wire values are pinned by
// TestBridge_HandleMessage_PTTEventValues.
func TestBridge_HandleSendPTTEvent(t *testing.T) {
	tests := []struct {
		name  string
		event int32
	}{
		{"press", pttEventDown},
		{"release", pttEventUp},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, comms := newTestBridge()

			resp, err := b.HandleSendPTTEvent(context.Background(), tt.event)
			require.NoError(t, err)

			assert.True(t, resp.GetSuccess())
			assert.Equal(t, []int32{tt.event}, comms.pttCalls)
		})
	}
}

func TestBridge_HandleMessage_PTTEventValues(t *testing.T) {
	tests := []struct {
		name   string
		opcode byte
		want   int32
	}{
		{"press sends PTTDown (0)", websocket.OpcodePTTDown, 0},
		{"release sends PTTUp (1)", websocket.OpcodePTTUp, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, mock := newTestBridge()
			b.HandleMessage(&websocket.Client{}, []byte{tt.opcode})
			require.Len(t, mock.pttCalls, 1)
			assert.Equal(t, tt.want, mock.pttCalls[0])
		})
	}
}

func TestBridge_PTTDownBlocked_SendsCueAndBlocksTX(t *testing.T) {
	b, mock := newTestBridge()
	mock.pttResp = &commsv1.SendPTTEventResponse{
		Success:       false,
		BlockedReason: commsv1.PTTBlockReason_PTT_BLOCK_REASON_NO_PEERS,
	}
	fake := &fakeWSClient{}

	b.handlePTTDown(context.Background(), fake)

	assert.True(t, fake.TXBlocked())
	assert.Equal(t, [][]byte{{0x0B, 0x01}}, fake.sentFrames())
	assert.Equal(t, []int32{0}, mock.pttCalls)
}

func TestBridge_PTTDownAllowed_NoCue(t *testing.T) {
	b, mock := newTestBridge()
	mock.pttResp = &commsv1.SendPTTEventResponse{Success: true}
	fake := &fakeWSClient{}

	b.handlePTTDown(context.Background(), fake)

	assert.False(t, fake.TXBlocked())
	assert.Empty(t, fake.sentFrames())
}

// TestBridge_PTTUpClearsTXBlock pins that a blocked client's release clears
// the block. Its press never reached the server, so no PTT RPC goes out.
func TestBridge_PTTUpClearsTXBlock(t *testing.T) {
	b, mock := newTestBridge()
	fake := &fakeWSClient{blocked: true}

	b.handlePTTUp(context.Background(), fake)

	assert.False(t, fake.TXBlocked())
	assert.Empty(t, mock.pttCalls, "a blocked client's PTTDown never reached the server")
}

func TestBridge_PTTUpUnblockedClientSendsRelease(t *testing.T) {
	b, mock := newTestBridge()
	fake := &fakeWSClient{}

	b.handlePTTUp(context.Background(), fake)

	require.Len(t, mock.pttCalls, 1)
	assert.Equal(t, int32(1), mock.pttCalls[0])
}

// TestBridge_PTTDownClearsStaleTXBlock pins that a block left by an earlier
// refusal does not outlive the next press: an allowed press forwards its
// audio, and its release reaches the server.
func TestBridge_PTTDownClearsStaleTXBlock(t *testing.T) {
	b, mock := newTestBridge()
	c := &websocket.Client{}
	c.SetTXBlocked(true)

	b.HandleMessage(c, []byte{websocket.OpcodePTTDown})
	b.HandleMessage(c, []byte{websocket.OpcodeAudioTX, 1, 2, 3})
	b.HandleMessage(c, []byte{websocket.OpcodePTTUp})

	assert.False(t, c.TXBlocked())
	assert.Equal(t, 1, mock.txOpens, "audio of an allowed press must be forwarded")
	assert.Equal(t, []int32{pttEventDown, pttEventUp}, mock.pttCalls)
}

// txStreamHandler records StreamAudioTx lifecycle and SendPTTEvent calls.
type txStreamHandler struct {
	commsv1connect.UnimplementedCommsServiceHandler

	opened chan struct{} // closed on the first stream open
	ended  chan struct{} // closed when the client ends a stream

	mu       sync.Mutex // protects the fields below
	pttCalls []int32
	once     sync.Once
}

func (h *txStreamHandler) StreamAudioTx(_ context.Context, stream *connect.ClientStream[commsv1.StreamAudioTxRequest]) (*commsv1.StreamAudioTxResponse, error) {
	h.once.Do(func() { close(h.opened) })

	for stream.Receive() {
	}

	close(h.ended)

	return &commsv1.StreamAudioTxResponse{}, nil
}

func (h *txStreamHandler) SendPTTEvent(_ context.Context, req *commsv1.SendPTTEventRequest) (*commsv1.SendPTTEventResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.pttCalls = append(h.pttCalls, req.GetEvent())

	return &commsv1.SendPTTEventResponse{Success: true}, nil
}

func (h *txStreamHandler) ptt() []int32 {
	h.mu.Lock()
	defer h.mu.Unlock()

	return append([]int32(nil), h.pttCalls...)
}

// TestBridge_BlockedClientReleaseLeavesSharedStream pins that releasing a
// TX-blocked client neither ends the shared TX stream another client is
// transmitting on nor sends a PTT release.
func TestBridge_BlockedClientReleaseLeavesSharedStream(t *testing.T) {
	h := &txStreamHandler{opened: make(chan struct{}), ended: make(chan struct{})}

	mux := http.NewServeMux()
	path, handler := commsv1connect.NewCommsServiceHandler(h)
	mux.Handle(path, handler)

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	b := NewBridge(websocket.NewHub(nil), commsv1connect.NewCommsServiceClient(srv.Client(), srv.URL))

	t.Cleanup(func() {
		b.txMu.Lock()
		defer b.txMu.Unlock()

		b.closeTXStream()
	})

	transmitting := &websocket.Client{}
	b.HandleMessage(transmitting, []byte{websocket.OpcodeAudioTX, 1, 2, 3})

	select {
	case <-h.opened:
	case <-time.After(5 * time.Second):
		t.Fatal("shared TX stream never opened")
	}

	blocked := &fakeWSClient{blocked: true}
	b.handlePTTUp(context.Background(), blocked)

	assert.False(t, blocked.TXBlocked())
	assert.Empty(t, h.ptt(), "no PTT RPC for a blocked client's release")

	select {
	case <-h.ended:
		t.Fatal("blocked client's release closed the shared TX stream")
	default:
	}

	b.txMu.Lock()
	open := b.txStream != nil
	b.txMu.Unlock()
	assert.True(t, open, "shared TX stream must stay open")
}

func TestBridge_AudioTXDroppedWhileBlocked(t *testing.T) {
	b, mock := newTestBridge()
	c := &websocket.Client{}
	c.SetTXBlocked(true)

	b.HandleMessage(c, []byte{websocket.OpcodeAudioTX, 1, 2, 3})

	assert.Equal(t, 0, mock.txOpens)
}

func TestBridge_BlockedClientDoesNotBlockOthers(t *testing.T) {
	b, mock := newTestBridge()
	blocked := &websocket.Client{}
	blocked.SetTXBlocked(true)

	other := &websocket.Client{}

	b.HandleMessage(blocked, []byte{websocket.OpcodeAudioTX, 1})
	b.HandleMessage(other, []byte{websocket.OpcodeAudioTX, 1})

	assert.Equal(t, 1, mock.txOpens)
}

func TestCueTracker(t *testing.T) {
	tests := []struct {
		name string
		seq  []uint32
		want []bool
	}{
		{"first call baselines", []uint32{3}, []bool{false}},
		{"equal does not fire", []uint32{3, 3}, []bool{false, false}},
		{"increase fires", []uint32{3, 4}, []bool{false, true}},
		{"decrease rebaselines then fires", []uint32{5, 0, 1}, []bool{false, false, true}},
		{"zero baseline then increase", []uint32{0, 2}, []bool{false, true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var tr cueTracker

			got := make([]bool, 0, len(tt.seq))
			for _, n := range tt.seq {
				got = append(got, tr.observe(n))
			}

			assert.Equal(t, tt.want, got)
		})
	}
}

func TestBridge_PollLinkCues(t *testing.T) {
	b, mock := newTestBridge()

	var tr cueTracker

	mock.linkResp = &commsv1.GetLinkAlertsConfigResponse{Link: &commsv1.LinkState{RestoredCues: 1}}

	assert.False(t, b.pollLinkCues(context.Background(), &tr))

	mock.linkResp = &commsv1.GetLinkAlertsConfigResponse{Link: &commsv1.LinkState{RestoredCues: 2}}

	assert.True(t, b.pollLinkCues(context.Background(), &tr))
}

func TestBridge_PollLinkCues_RPCErrorNoFire(t *testing.T) {
	b, mock := newTestBridge()
	mock.linkErr = errors.New("boom")

	var tr cueTracker

	assert.False(t, b.pollLinkCues(context.Background(), &tr))
	assert.False(t, tr.seen)
}

// TestBridge_PollLinkCues_TimesOut pins the per-call timeout: a daemon that
// never answers GetLinkAlertsConfig must not wedge the cue loop, whose own
// ctx is only canceled at shutdown.
func TestBridge_PollLinkCues_TimesOut(t *testing.T) {
	b, mock := newTestBridge()
	mock.linkBlock = true
	b.linkCueTimeout = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan bool, 1) // buffered so the goroutine never blocks on send
	done := make(chan struct{})

	go func() {
		defer close(done)

		var tr cueTracker

		result <- b.pollLinkCues(ctx, &tr)
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	select {
	case fired := <-result:
		assert.False(t, fired, "a timed-out poll never fires a cue")
	case <-time.After(5 * time.Second):
		t.Fatal("pollLinkCues did not return within its per-call timeout")
	}
}

func TestBridge_LinkCueTick(t *testing.T) {
	type step struct {
		clients  int
		n        uint32
		want     bool
		wantCall bool
	}

	tests := []struct {
		name  string
		steps []step
	}{
		{"baseline then increase fires", []step{
			{1, 3, false, true},
			{1, 4, true, true},
		}},
		{"idle gap rebaselines without stale cue", []step{
			{1, 3, false, true},
			{0, 4, false, false},
			{1, 4, false, true},
			{1, 5, true, true},
		}},
		{"no clients never calls RPC", []step{
			{0, 1, false, false},
			{0, 2, false, false},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, mock := newTestBridge()

			var tr cueTracker

			for i, s := range tt.steps {
				mock.linkResp = &commsv1.GetLinkAlertsConfigResponse{Link: &commsv1.LinkState{RestoredCues: s.n}}
				before := mock.linkCalls

				got := b.linkCueTick(context.Background(), &tr, s.clients)

				assert.Equal(t, s.want, got, "step %d", i)
				assert.Equal(t, s.wantCall, mock.linkCalls > before, "step %d rpc call", i)
			}
		})
	}
}

// The refusal cue is sent from the client's read goroutine once the press RPC
// returns; the hub may have closed the client's send channel meanwhile.
func TestBridge_PTTRefusalAfterEvictionDoesNotPanic(t *testing.T) {
	hub := websocket.NewHub(nil)
	ctx, shutdown := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		hub.Run(ctx)
	}()

	t.Cleanup(func() {
		shutdown()
		<-done
	})

	conns := make(chan *gorillaws.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := gorillaws.Upgrader{}

		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}

		conns <- conn
	}))
	t.Cleanup(srv.Close)

	peer, _, err := gorillaws.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close() })

	conn := <-conns

	t.Cleanup(func() { _ = conn.Close() })

	client := websocket.NewClient(hub, conn)
	hub.Register(client)
	require.Eventually(t, func() bool { return hub.ClientCount() == 1 }, time.Second, time.Millisecond)

	mock := &mockCommsClient{
		pttResp: &commsv1.SendPTTEventResponse{BlockedReason: commsv1.PTTBlockReason_PTT_BLOCK_REASON_NO_PEERS},
		pttHook: func() {
			shutdown() // closes every client's send channel mid-RPC
			<-done
		},
	}
	b := NewBridge(hub, mock)

	assert.NotPanics(t, func() { b.handlePTTDown(context.Background(), client) })
}

func refusedPTT() *commsv1.SendPTTEventResponse {
	return &commsv1.SendPTTEventResponse{BlockedReason: commsv1.PTTBlockReason_PTT_BLOCK_REASON_NO_PEERS}
}

// TestBridge_DuplicatePTTDownKeepsAcceptedPress pins that a second press while
// an accepted one is held (the file player starting over a keyed microphone)
// is not decided again: a refusal would swallow the release and leave the
// transmission keyed.
func TestBridge_DuplicatePTTDownKeepsAcceptedPress(t *testing.T) {
	b, mock := newTestBridge()
	fake := &fakeWSClient{}
	ctx := context.Background()

	b.handlePTTDown(ctx, fake)

	mock.pttResp = refusedPTT() // the peers are lost while the press is held

	b.handlePTTDown(ctx, fake)

	assert.False(t, fake.TXBlocked())
	assert.Empty(t, fake.sentFrames())

	b.handlePTTUp(ctx, fake)
	assert.Equal(t, []int32{pttEventDown, pttEventUp}, mock.pttCalls)

	// The release ends the hold, so the next press is decided again.
	b.handlePTTDown(ctx, fake)
	assert.True(t, fake.TXBlocked())
}

func TestBridge_HeldPressDoesNotCoverOtherClients(t *testing.T) {
	b, mock := newTestBridge()
	holder, other := &fakeWSClient{}, &fakeWSClient{}
	ctx := context.Background()

	b.handlePTTDown(ctx, holder)

	mock.pttResp = refusedPTT()

	b.handlePTTDown(ctx, other)

	assert.True(t, other.TXBlocked())
	assert.False(t, holder.TXBlocked())
}

// TestBridge_FailedPTTDownCountsAsHeld pins that a press whose RPC failed is
// treated as possibly keyed: a duplicate press must not get it refused, and
// its release must reach the daemon.
func TestBridge_FailedPTTDownCountsAsHeld(t *testing.T) {
	b, mock := newTestBridge()
	fake := &fakeWSClient{}
	ctx := context.Background()

	mock.pttErr = errors.New("deadline exceeded")

	b.handlePTTDown(ctx, fake)

	mock.pttErr = nil
	mock.pttResp = refusedPTT()

	b.handlePTTDown(ctx, fake)
	b.handlePTTUp(ctx, fake)

	assert.Equal(t, []int32{pttEventDown, pttEventUp}, mock.pttCalls)
}
