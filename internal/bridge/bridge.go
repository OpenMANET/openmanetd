package bridge

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	commsv1 "github.com/openmanet/openmanetd/internal/api/openmanet/comms/v1"
	"github.com/openmanet/openmanetd/internal/api/openmanet/comms/v1/commsv1connect"
	"github.com/openmanet/openmanetd/internal/util/logger"
	"github.com/openmanet/openmanetd/internal/websocket"
	"github.com/rs/zerolog"
)

const (
	// retryBaseDelay is the initial backoff delay for the audio RX loop.
	retryBaseDelay = 2 * time.Second
	// retryMaxDelay is the maximum backoff delay.
	retryMaxDelay = 30 * time.Second
	// linkCuePollInterval is how often the bridge polls comms for restored cues.
	linkCuePollInterval = 2 * time.Second
)

// wsClient is the subset of *websocket.Client used by the PTT handlers.
type wsClient interface {
	Send(data []byte)
	SetTXBlocked(on bool)
	TXBlocked() bool
	SetPTTHeld(on bool)
	PTTHeld() bool
	RemoteAddr() string
}

// cueTracker detects increases of the daemon's restored-cue counter. The
// counter resets to 0 when comms restarts, which re-baselines silently.
type cueTracker struct {
	seen bool
	last uint32
}

// observe records n and reports whether the counter increased since the
// previous observation. The first observation only baselines.
func (t *cueTracker) observe(n uint32) bool {
	if !t.seen {
		t.seen = true
		t.last = n

		return false
	}

	fired := n > t.last
	t.last = n

	return fired
}

// PTT event values for SendPTTEventRequest.event. See
// SendPTTEventRequest.event in proto/openmanet/comms/v1/comms.proto
// (0 = PTTDown, 1 = PTTUp).
const (
	pttEventDown int32 = 0
	pttEventUp   int32 = 1
)

// AudioBroadcaster is the subset of Hub used by the bridge for sending audio to clients.
type AudioBroadcaster interface {
	BroadcastAudioRX(channel byte, data []byte)
}

// Bridge connects WebSocket clients to the openmanetd RPC services.
type Bridge struct {
	log      zerolog.Logger
	comms    commsv1connect.CommsServiceClient
	txCtx    context.Context //nolint:containedctx // stored to cancel the persistent TX stream
	hub      *websocket.Hub
	txStream *connect.ClientStreamForClientSimple[commsv1.StreamAudioTxRequest, commsv1.StreamAudioTxResponse]
	txCancel context.CancelFunc
	txMu     sync.Mutex
	// linkCueTimeout bounds each link cue poll RPC. NewBridge sets it to
	// linkCuePollInterval; tests shorten it.
	linkCueTimeout time.Duration
}

// NewBridge creates a new Bridge.
func NewBridge(hub *websocket.Hub, comms commsv1connect.CommsServiceClient) *Bridge {
	return &Bridge{
		hub:            hub,
		comms:          comms,
		log:            logger.GetLogger("bridge"),
		linkCueTimeout: linkCuePollInterval,
	}
}

// HandleMessage is the MessageHandler for the WebSocket Hub. It dispatches
// incoming binary messages from clients to the appropriate RPC call.
func (b *Bridge) HandleMessage(client *websocket.Client, data []byte) {
	if len(data) == 0 {
		return
	}

	ctx := context.Background()
	opcode := data[0]

	switch opcode {
	case websocket.OpcodeAudioTX:
		if client.TXBlocked() {
			b.log.Debug().Str("remote", client.RemoteAddr()).Msg("dropping audio TX: PTT refused")

			return
		}

		b.handleAudioTX(ctx, client, data)

	case websocket.OpcodeTXToggle:
		b.handleTXToggle(ctx, client, data)

	case websocket.OpcodeRXToggle:
		b.handleRXToggle(ctx, client, data)

	case websocket.OpcodeRXAllOn:
		client.SetAllRX(true)
		b.log.Debug().Str("remote", client.RemoteAddr()).Msg("RX all on")

	case websocket.OpcodeRXAllOff:
		client.SetAllRX(false)
		b.log.Debug().Str("remote", client.RemoteAddr()).Msg("RX all off")

	case websocket.OpcodeTXAllOn:
		client.SetAllTX(true)
		b.log.Debug().Str("remote", client.RemoteAddr()).Msg("TX all on")

	case websocket.OpcodeTXAllOff:
		client.SetAllTX(false)
		b.log.Debug().Str("remote", client.RemoteAddr()).Msg("TX all off")

	case websocket.OpcodePTTDown:
		b.handlePTTDown(ctx, client, data[1:min(len(data), 2)]...)

	case websocket.OpcodePTTUp:
		b.handlePTTUp(ctx, client)

	default:
		b.log.Warn().Uint8("opcode", opcode).Msg("unknown opcode")
	}
}

// handlePTTDown forwards a PTT press. When comms refuses it for lack of
// peers, the client's TX audio is blocked until release and it gets a cue
// naming the press, if the client numbered it.
//
// A second press while an accepted one is held (the file player starting over
// a keyed microphone) is the same transmission and is not sent again: a
// refusal would block the client, and the block would swallow the release.
func (b *Bridge) handlePTTDown(ctx context.Context, c wsClient, press ...byte) {
	if c.PTTHeld() {
		b.log.Debug().Str("remote", c.RemoteAddr()).Msg("PTT down ignored: already held")

		return
	}

	b.log.Debug().Str("remote", c.RemoteAddr()).Msg("PTT down")

	// A block left by an earlier refusal, whose release never arrived, must not
	// drop this press's audio or swallow its release.
	c.SetTXBlocked(false)

	resp, err := b.HandleSendPTTEvent(ctx, pttEventDown)
	if err != nil {
		b.log.Error().Err(err).Msg("PTT down event failed")
		// The daemon may have keyed before the call failed.
		c.SetPTTHeld(true)

		return
	}

	if resp.GetBlockedReason() == commsv1.PTTBlockReason_PTT_BLOCK_REASON_NO_PEERS {
		c.SetTXBlocked(true)
		c.Send(websocket.EncodeLinkCue(websocket.CueNoPeers, press...))

		return
	}

	c.SetPTTHeld(true)
}

// handlePTTUp forwards a PTT release. A TX-blocked client's press was refused
// before it reached the server, so its release only clears the block: it must
// not close the TX stream another client may be using, nor send PTT up.
func (b *Bridge) handlePTTUp(ctx context.Context, c wsClient) {
	c.SetPTTHeld(false)

	if c.TXBlocked() {
		c.SetTXBlocked(false)
		b.log.Debug().Str("remote", c.RemoteAddr()).Msg("blocked PTT release")

		return
	}

	b.log.Debug().Str("remote", c.RemoteAddr()).Msg("PTT up")

	// Close the TX stream before sending PTT up so openmanetd
	// receives all buffered frames before the PTT release.
	b.txMu.Lock()
	b.closeTXStream()
	b.txMu.Unlock()

	if _, err := b.HandleSendPTTEvent(ctx, pttEventUp); err != nil {
		b.log.Error().Err(err).Msg("PTT up event failed")
	}
}

// getOrOpenTXStream returns the persistent TX stream, opening a new one if
// necessary. Must be called with b.txMu held.
func (b *Bridge) getOrOpenTXStream() (*connect.ClientStreamForClientSimple[commsv1.StreamAudioTxRequest, commsv1.StreamAudioTxResponse], error) {
	if b.txStream != nil {
		return b.txStream, nil
	}

	ctx, cancel := context.WithCancel(context.Background())

	stream, err := b.comms.StreamAudioTx(ctx)
	if err != nil {
		cancel()

		return nil, fmt.Errorf("open TX stream: %w", err)
	}

	b.txCtx = ctx
	b.txCancel = cancel
	b.txStream = stream
	b.log.Info().Msg("audio TX stream opened")

	return stream, nil
}

// closeTXStream closes and discards the current TX stream.
// Must be called with b.txMu held.
func (b *Bridge) closeTXStream() {
	if b.txStream == nil {
		return
	}

	// CloseAndReceive sends the end-of-stream signal and reads the response.
	if _, err := b.txStream.CloseAndReceive(); err != nil {
		b.log.Debug().Err(err).Msg("TX stream close")
	}

	b.txCancel()
	b.txStream = nil
	b.txCtx = nil
	b.txCancel = nil
}

// handleAudioTX processes an audio transmit message from a WebSocket client.
// It extracts the Opus-encoded payload and forwards it to the openmanetd
// WebCommsService via a persistent streaming audio TX RPC call.
func (b *Bridge) handleAudioTX(_ context.Context, client *websocket.Client, data []byte) {
	opusData, err := websocket.ExtractAudioTXPayload(data)
	if err != nil {
		b.log.Error().Err(err).Msg("invalid audio TX message")

		return
	}

	b.txMu.Lock()

	stream, err := b.getOrOpenTXStream()
	if err != nil {
		b.txMu.Unlock()
		b.log.Error().Err(err).Msg("failed to open audio TX stream")

		return
	}

	if err := stream.Send(&commsv1.StreamAudioTxRequest{
		OpusData: opusData,
	}); err != nil {
		b.log.Error().Err(err).Msg("failed to send audio TX frame, resetting stream")
		b.closeTXStream()
		b.txMu.Unlock()

		return
	}

	b.txMu.Unlock()

	// Relay directly to other local WebSocket clients so browsers
	// connected to the same bridge can hear each other without
	// depending on openmanetd's multicast loopback.
	rxBuf := make([]byte, websocket.AudioRXHeaderSize+len(opusData))
	websocket.EncodeAudioRX(rxBuf, websocket.AudioRXMessage{
		Channel:  0,
		OpusData: opusData,
	})
	b.hub.RelayToOthers(client, rxBuf)
}

// handleTXToggle processes a transmit (TX) toggle message from a WebSocket client.
// It decodes the toggle payload and updates both the client's local TX state
// and the remote talk group send state via the communications service RPC.
//
// If the toggle payload cannot be decoded, an error is logged and the function
// returns early without making any changes. If the RPC call to SetSendTalkGroup
// fails, the error is logged along with the affected channel and toggle state.
func (b *Bridge) handleTXToggle(ctx context.Context, client *websocket.Client, data []byte) {
	toggle, err := websocket.DecodeToggle(data)
	if err != nil {
		b.log.Error().Err(err).Msg("invalid TX toggle")

		return
	}

	client.SetTX(toggle.Channel, toggle.On)

	_, err = b.comms.SetSendTalkGroup(ctx, &commsv1.SetSendTalkGroupRequest{
		Talkgroup: int32(toggle.Channel),
		Enabled:   toggle.On,
	})
	if err != nil {
		b.log.Error().Err(err).Int("channel", int(toggle.Channel)).Bool("on", toggle.On).Msg("SetSendTalkGroup RPC failed")
	}
}

// handleRXToggle processes a receive (RX) toggle message from a WebSocket client.
// It decodes the toggle payload and updates both the client's local RX state
// and the remote talk group receive state via the communications service RPC.
//
// Parameters:
//   - ctx: The context for managing the lifecycle of the RPC call.
//   - client: The WebSocket client that sent the toggle message.
//   - data: The raw bytes containing the encoded toggle payload.
//
// If the toggle payload cannot be decoded, an error is logged and the function
// returns early without making any changes. If the RPC call to SetReceiveTalkGroup
// fails, the error is logged along with the affected channel and toggle state.
func (b *Bridge) handleRXToggle(ctx context.Context, client *websocket.Client, data []byte) {
	toggle, err := websocket.DecodeToggle(data)
	if err != nil {
		b.log.Error().Err(err).Msg("invalid RX toggle")

		return
	}

	client.SetRX(toggle.Channel, toggle.On)

	_, err = b.comms.SetReceiveTalkGroup(ctx, &commsv1.SetReceiveTalkGroupRequest{
		Talkgroup: int32(toggle.Channel),
		Enabled:   toggle.On,
	})
	if err != nil {
		b.log.Error().Err(err).Int("channel", int(toggle.Channel)).Bool("on", toggle.On).Msg("SetReceiveTalkGroup RPC failed")
	}
}

// StartAudioRXLoop starts a long-running goroutine that receives audio frames
// from the openmanetd WebCommsService and broadcasts them to subscribed WebSocket clients.
func (b *Bridge) StartAudioRXLoop(ctx context.Context) {
	go func() {
		delay := retryBaseDelay

		for {
			err := b.receiveAudioRX(ctx)
			if err != nil {
				if isExpectedPrecondition(err) {
					b.log.Trace().Err(err).Msgf("audio RX not ready, retrying in %s", delay)
				} else {
					b.log.Error().Err(err).Msgf("audio RX stream ended, retrying in %s", delay)
				}
			}

			// Always reset delay — the stream connected successfully
			// if we got past the StreamAudioRx call.
			if err == nil || !isExpectedPrecondition(err) {
				delay = retryBaseDelay
			}

			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}

			// Exponential backoff capped at retryMaxDelay.
			delay = min(delay*2, retryMaxDelay)
		}
	}()
}

// isExpectedPrecondition returns true if the error indicates the openmanetd
// web audio bridge is not yet active — a normal state at startup.
func isExpectedPrecondition(err error) bool {
	return err != nil && strings.Contains(err.Error(), "failed_precondition")
}

// wsChannel maps the talkgroup carried on a StreamAudioRx frame to the
// WebSocket channel byte. Zero (a daemon that predates the talkgroup
// field) and out-of-range values fall back to channel 1 so audio keeps
// flowing to clients with the default channel enabled.
func wsChannel(talkgroup int32) byte {
	if talkgroup < 1 || talkgroup > 255 {
		return 1
	}

	return byte(talkgroup)
}

// receiveAudioRX opens a streaming RPC to receive audio frames from the
// openmanetd WebCommsService, encodes each frame into the WebSocket binary
// protocol, and broadcasts them to subscribed clients via the Hub.
// It returns an error when the stream ends or encounters a fatal failure.
func (b *Bridge) receiveAudioRX(ctx context.Context) error {
	b.log.Debug().Msg("opening audio RX stream...")

	stream, err := b.comms.StreamAudioRx(ctx, &commsv1.StreamAudioRxRequest{})
	if err != nil {
		return fmt.Errorf("StreamAudioRx: %w", err)
	}
	defer stream.Close()

	b.log.Debug().Msg("audio RX stream connected")

	var frameCount uint64

	for stream.Receive() {
		frame := stream.Msg()
		if frame == nil || len(frame.OpusData) == 0 {
			continue
		}

		frameCount++
		if frameCount == 1 {
			b.log.Info().
				Uint32("seq", frame.Sequence).
				Int("opus_bytes", len(frame.OpusData)).
				Msg("first audio RX frame received")
		} else if frameCount%500 == 0 {
			b.log.Debug().
				Uint64("total_frames", frameCount).
				Uint32("seq", frame.Sequence).
				Int("clients", b.hub.ClientCount()).
				Msg("audio RX progress")
		}

		// The WS binary protocol adds channel/SSRC/srcIP. The channel is
		// the talkgroup the daemon received the frame on — the hub uses
		// it to honor per-channel RX toggles and the UI uses it to
		// attribute RX activity. SSRC/srcIP are not in the protobuf and
		// remain zero.
		msg := websocket.AudioRXMessage{
			Channel:  wsChannel(frame.Talkgroup),
			Seq:      uint16(frame.Sequence),
			OpusData: frame.OpusData,
		}

		buf := make([]byte, websocket.AudioRXHeaderSize+len(frame.OpusData))
		websocket.EncodeAudioRX(buf, msg)

		b.hub.BroadcastAudioRX(msg.Channel, buf)
	}

	b.log.Debug().Uint64("total_frames", frameCount).Msg("audio RX stream ended")

	if err := stream.Err(); err != nil {
		return fmt.Errorf("audio RX stream: %w", err)
	}

	return nil
}

// HandleSendPTTEvent forwards a PTT event to the openmanetd service.
func (b *Bridge) HandleSendPTTEvent(ctx context.Context, event int32) (*commsv1.SendPTTEventResponse, error) {
	resp, err := b.comms.SendPTTEvent(ctx, &commsv1.SendPTTEventRequest{
		Event: event,
	})
	if err != nil {
		return nil, fmt.Errorf("SendPTTEvent: %w", err)
	}

	return resp, nil
}

// pollLinkCues makes one GetLinkAlertsConfig call and reports whether the
// restored-cue counter increased. The call is bounded by linkCueTimeout (one
// poll interval), so a daemon that never answers cannot wedge the cue loop.
func (b *Bridge) pollLinkCues(ctx context.Context, t *cueTracker) bool {
	timeout := b.linkCueTimeout
	if timeout <= 0 {
		timeout = linkCuePollInterval
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp, err := b.comms.GetLinkAlertsConfig(ctx, &commsv1.GetLinkAlertsConfigRequest{})
	if err != nil {
		b.log.Debug().Err(err).Msg("link cue poll failed")

		return false
	}

	return t.observe(resp.GetLink().GetRestoredCues())
}

// StartLinkCueLoop starts one goroutine that polls comms for restored-link
// cues and broadcasts them to all WebSocket clients. It exits on ctx.Done.
func (b *Bridge) StartLinkCueLoop(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(linkCuePollInterval)
		defer ticker.Stop()

		var tracker cueTracker

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}

			if b.linkCueTick(ctx, &tracker, b.hub.ClientCount()) {
				b.hub.BroadcastRaw(websocket.EncodeLinkCue(websocket.CueLinkRestored))
			}
		}
	}()
}

// linkCueTick runs one poll tick and reports whether to broadcast a restored
// cue. With no clients it resets the tracker (so the next connection
// baselines silently instead of firing a stale cue) and makes no RPC.
func (b *Bridge) linkCueTick(ctx context.Context, t *cueTracker, clients int) bool {
	if clients == 0 {
		*t = cueTracker{}

		return false
	}

	return b.pollLinkCues(ctx, t)
}
