package handlers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"connectrpc.com/connect"
	roapiv1 "github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1"
	"github.com/openmanet/openmanetd/internal/comms"
	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/openmanet/openmanetd/internal/comms/talkgroup"
	"github.com/rs/zerolog"
	"google.golang.org/protobuf/types/known/durationpb"
)

const (
	// helloTimeout is how long the node waits for the device's first message.
	helloTimeout = 5 * time.Second
	// closeTimeout is how long a device has to take Ready, and what the node still sends
	// when the session is over: the end of a talk and the reason.
	closeTimeout = time.Second
	// resetTimeout is how long the node then waits for the stream to be reset.
	resetTimeout = 500 * time.Millisecond
)

// Reasons for the end of a session that lie with the device's stream.
var (
	errDeviceEnded = errors.New("the device ended the session")
	errDeviceLost  = errors.New("the connection to the device was lost")
)

// RoapiService lets one radio device exchange voice with the mesh (Radio over API).
//
// The engine in internal/comms/roapi decides about sessions and talks. This service
// translates between its messages and those of the RPC, and ends the stream.
type RoapiService struct {
	Log          zerolog.Logger
	Service      func() *comms.Service // the running comms service, nil while there is none
	CommsManager comms.CommsLifecycle
	// Allowed reports whether the header of a request lets a device in now. The route of
	// StreamAudio has asked it before, but the answer may have changed.
	Allowed func(header http.Header) bool
}

// audioStream is the node's end of a StreamAudio call.
type audioStream = connect.BidiStream[roapiv1.StreamAudioRequest, roapiv1.StreamAudioResponse]

type (
	connKey          struct{} // context key of the connection of a request, a net.Conn
	streamControlKey struct{} // context key of StreamAudio's *streamControl
)

// WithConn is the ConnContext of a server that serves StreamAudio, which must be able to
// close the connection that a stream comes in on.
func WithConn(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, connKey{}, conn)
}

// WithResponseController gives StreamAudio control of its stream, which connect does not
// offer. The route of StreamAudio needs it, and its server needs WithConn.
func WithResponseController(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, hasConn := r.Context().Value(connKey{}).(net.Conn)
		// The request's context is no replacement. It ends when the handler returns, and the
		// last frames of the stream are written after that.
		notifier, canNotify := w.(http.CloseNotifier) //nolint:staticcheck // see above

		if !hasConn || !canNotify {
			next.ServeHTTP(w, r) // StreamAudio notices that it has no control

			return
		}

		control := &streamControl{ResponseController: http.NewResponseController(w), conn: conn, ended: notifier.CloseNotify()}
		r = r.WithContext(context.WithValue(r.Context(), streamControlKey{}, control))
		r.Body = streamBody{r.Body}

		next.ServeHTTP(w, r)
		control.limitWrites() // for what is refused before StreamAudio is called
	})
}

// streamControl ends a stream that waits for the device. Only the goroutine of the
// request uses it.
type streamControl struct {
	*http.ResponseController

	conn  net.Conn
	ended <-chan bool // receives a value once everything was sent or the connection is lost
	limit *time.Timer // nil while writes may take any time
}

// limitWrites gives the device closeTimeout to take what the node still sends. After that
// the node resets the stream. Even the reset cannot leave if the connection takes no data
// at all, as when the device is out of range. So the node closes the connection if the
// stream has not ended a little later, although other calls may share it.
//
// Only the first call counts until allowWrites.
func (c *streamControl) limitWrites() {
	if c.limit != nil {
		return
	}

	_ = c.SetWriteDeadline(time.Now().Add(closeTimeout)) // openStream could set a deadline too

	c.limit = time.AfterFunc(closeTimeout+resetTimeout, func() {
		select {
		case <-c.ended:
		default:
			_ = c.conn.Close() // nothing else can be done
		}
	})
}

// allowWrites takes the limit away again.
func (c *streamControl) allowWrites() {
	c.limit.Stop()
	c.limit = nil

	_ = c.SetWriteDeadline(time.Time{}) // limitWrites could set it
}

// streamBody is a request body that reports a lost connection as a canceled context. The
// server cancels the context only a moment after it breaks the body. For an error in
// between, connect would blame a message of the device.
//
// The server also breaks the body when a device sends more or less than its Content-Length
// says. That counts as a lost connection too, since the errors cannot be told apart.
type streamBody struct{ io.ReadCloser }

func (b streamBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, os.ErrDeadlineExceeded) {
		return n, err //nolint:wrapcheck // io.Reader has to return io.EOF itself
	}

	return n, fmt.Errorf("%w: %w", context.Canceled, err)
}

// StreamAudio carries one device's session.
//
// A read or a write that waits for the device can only be stopped from outside. Hence both
// have a limit while the session opens, and again as soon as it is over.
func (s *RoapiService) StreamAudio(ctx context.Context, stream *audioStream) error {
	control, err := openStream(ctx)
	if err != nil {
		s.Log.Error().Err(err).Msg("roapi: stream cannot be served")

		return connect.NewError(connect.CodeInternal, err)
	}
	defer control.limitWrites() // connect sends the reason after this function

	hello, err := receiveHello(stream)
	if err != nil {
		return s.refuse(stream, err)
	}

	// This also cancels the server's ReadTimeout. The engine notices a silent device.
	// A deadline could be set before, so it can be set now.
	_ = control.SetReadDeadline(time.Time{})

	// Asked once, because comms may restart at any time and make a new engine.
	service := s.Service()

	// The device was let in up to helloTimeout ago. Only after Service: whoever turns the
	// setting on saves it and then restarts comms, which ends a session with the old engine.
	if !s.Allowed(stream.RequestHeader()) {
		return s.refuse(stream, connect.NewError(connect.CodeUnauthenticated, errors.New("the node now requires its access token")))
	}

	engine := service.Roapi()
	if engine == nil {
		return s.refuse(stream, s.notRunning(service))
	}

	session, err := engine.Connect(roapi.Device{Name: hello.GetName(), Version: hello.GetVersion(), Address: stream.Peer().Addr})
	if err != nil {
		return streamError(err)
	}
	defer session.Close()

	// Only now, so that a device that is refused does not change the talk group.
	if group := int(hello.GetTalkgroup()); group != 0 {
		if err := service.SelectTalkGroup(group, talkgroup.SourceRPC); err != nil {
			return s.refuse(stream, selectError(err))
		}
	}

	control.limitWrites()

	if err := stream.Send(ready(service, engine)); err != nil {
		return s.refuse(stream, fmt.Errorf("send ready: %w", err))
	}

	control.allowWrites()
	session.Activate()

	return streamError(relay(ctx, stream, session, control))
}

// GetRoapiStatus reports which device is connected.
func (s *RoapiService) GetRoapiStatus(_ context.Context, _ *roapiv1.GetRoapiStatusRequest) (*roapiv1.GetRoapiStatusResponse, error) {
	var status roapi.Status

	if engine := s.Service().Roapi(); engine != nil {
		status = engine.Status()
	}

	response := &roapiv1.GetRoapiStatusResponse{
		Connected: status.Connected,
		Name:      status.Device.Name,
		Version:   status.Device.Version,
		Address:   status.Device.Address,
		Talker:    talkerToProto(status.Talker),
	}

	if status.Connected {
		response.ConnectedFor = durationpb.New(status.ConnectedFor)
	}

	return response, nil
}

// refuse logs why a device gets no session. At debug level, because the device tries
// again and again. It leaves out what Connect refuses, which the engine logs.
func (s *RoapiService) refuse(stream *audioStream, err error) error {
	s.Log.Debug().Err(err).Str("address", stream.Peer().Addr).Msg("roapi: stream refused")

	return err
}

// notRunning says why there is no engine. That depends on the settings that comms runs
// with. The saved ones may differ, for example while a Bluetooth headset is being set up.
func (s *RoapiService) notRunning(service *comms.Service) error {
	reason, state := "Radio over API is off", comms.StateOff
	if s.CommsManager != nil {
		state = s.CommsManager.State()
	}

	switch {
	case service == nil && state == comms.StateOn:
		return connect.NewError(connect.CodeUnavailable, errors.New("comms is starting"))
	case service == nil && state == comms.StateFailed:
		reason = "comms has failed: the node's log has the reason"
	case service == nil:
		reason = "comms is off"
	case service.Cfg.RoapiEnable && !comms.RoapiAvailable(service.Cfg.ControlSource, service.Cfg.EnableBluetoothPtt):
		reason = "Radio over API is not available with this control source"
	}

	return connect.NewError(connect.CodeFailedPrecondition, errors.New(reason))
}

// openStream returns the control of the stream, and limits the time for the first message.
func openStream(ctx context.Context) (*streamControl, error) {
	control, ok := ctx.Value(streamControlKey{}).(*streamControl)
	if !ok {
		return nil, errors.New("the stream is not on its own route, or the server does not hand over its connections")
	}

	if err := control.SetReadDeadline(time.Now().Add(helloTimeout)); err != nil {
		return nil, fmt.Errorf("limit the time for the first message: %w", err)
	}

	return control, nil
}

// receiveHello returns the device's first message, which has to be a Hello.
func receiveHello(stream *audioStream) (*roapiv1.Hello, error) {
	request, err := stream.Receive()

	switch {
	case connect.CodeOf(err) == connect.CodeDeadlineExceeded:
		return nil, connect.NewError(connect.CodeDeadlineExceeded, fmt.Errorf("no hello within %v", helloTimeout))
	case err != nil:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("the first message must be a hello: %w", err))
	case request.GetHello() == nil:
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the first message must be a hello"))
	}

	return request.GetHello(), nil
}

func ready(service *comms.Service, engine *roapi.Engine) *roapiv1.StreamAudioResponse {
	return &roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_Ready{Ready: &roapiv1.Ready{
		ActiveTalkgroup: uint32(service.ActiveTalkGroup()),
		MaxTalk:         durationpb.New(engine.MaxTalk()),
	}}}
}

// relay moves messages both ways until the session ends, and returns why it did. No
// goroutine is left then. Whichever side fails ends the session, and the engine keeps
// the first reason.
func relay(ctx context.Context, stream *audioStream, session *roapi.Session, control *streamControl) error {
	var movers sync.WaitGroup

	movers.Go(func() { session.CloseWith(endReason(fromDevice(ctx, stream, session))) })
	movers.Go(func() { session.CloseWith(endReason(toDevice(ctx, stream, session))) })

	select {
	case <-session.Done():
	case <-ctx.Done():
		session.CloseWith(endReason(ctx.Err()))
	}

	// The reader stops at once. The writer still sends what the engine has queued, such as
	// the end of a talk, and the caller's error follows it.
	_ = control.SetReadDeadline(time.Now().Add(-time.Second)) // as in StreamAudio
	control.limitWrites()

	movers.Wait()

	return session.Err()
}

// fromDevice hands the engine what the device sends, until one of them ends the session.
func fromDevice(ctx context.Context, stream *audioStream, session *roapi.Session) error {
	for {
		request, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return errDeviceEnded
		}

		if err != nil {
			return fmt.Errorf("receive from the device: %w", err)
		}

		if err := session.Deliver(ctx, deviceMessage(request)); err != nil {
			return err
		}
	}
}

// toDevice sends the device what the engine queues. When the session is over, it sends
// the rest of the queue first.
func toDevice(ctx context.Context, stream *audioStream, session *roapi.Session) error {
	// One message serves for all audio, 50 of them a second. Send is done with it when it
	// returns, and so it is with the engine's buffer.
	frame := &roapiv1.Audio{}
	audio := &roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_Audio{Audio: frame}}

	for {
		message, err := session.Next(ctx)
		if err != nil {
			return err
		}

		response := audio

		if message.Kind == roapi.KindAudio {
			frame.TalkId, frame.Sequence, frame.Data = message.TalkID, message.Sequence, message.PCM
		} else {
			response = nodeMessage(message)
		}

		err = stream.Send(response)

		message.Release()

		if err != nil {
			return fmt.Errorf("send to the device: %w", err)
		}
	}
}

// endReason gives a lost connection one name. It shows up as a canceled context or as an
// error of the stream, whichever is noticed first.
func endReason(err error) error {
	if errors.Is(err, context.Canceled) || connect.CodeOf(err) == connect.CodeCanceled {
		return errDeviceLost
	}

	return err
}

// deviceMessage translates a message from the device. The engine keeps the audio, which
// is allowed: connect makes a new request for every message, and protobuf copies the
// bytes into it.
func deviceMessage(request *roapiv1.StreamAudioRequest) roapi.DeviceMessage {
	switch m := request.GetMessage().(type) {
	case *roapiv1.StreamAudioRequest_TalkStart:
		return roapi.DeviceMessage{Kind: roapi.KindTalkStart, TalkID: m.TalkStart.GetTalkId()}
	case *roapiv1.StreamAudioRequest_Audio:
		return roapi.DeviceMessage{
			Kind:     roapi.KindAudio,
			TalkID:   m.Audio.GetTalkId(),
			Sequence: m.Audio.GetSequence(),
			PCM:      m.Audio.GetData(),
		}
	case *roapiv1.StreamAudioRequest_TalkEnd:
		return roapi.DeviceMessage{Kind: roapi.KindTalkEnd, TalkID: m.TalkEnd.GetTalkId()}
	case *roapiv1.StreamAudioRequest_Heartbeat:
		return roapi.DeviceMessage{Kind: roapi.KindHeartbeat, HeartbeatID: m.Heartbeat.GetId()}
	default:
		// A second hello, or a message that this node does not know. Each only shows that the
		// device is alive.
		return roapi.DeviceMessage{Kind: roapi.KindHeartbeat}
	}
}

// nodeMessage translates any message to the device but audio.
func nodeMessage(m roapi.NodeMessage) *roapiv1.StreamAudioResponse {
	switch m.Kind {
	case roapi.KindTalkStart:
		return &roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_TalkStart{
			TalkStart: &roapiv1.NodeTalkStart{TalkId: m.TalkID, Talkgroup: uint32(m.Talkgroup)},
		}}
	case roapi.KindTalkEnd:
		return &roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_TalkEnd{
			TalkEnd: &roapiv1.NodeTalkEnd{TalkId: m.TalkID, Reason: reasonToProto(m.Reason)},
		}}
	case roapi.KindTalkResult:
		return &roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_TalkResult{
			TalkResult: &roapiv1.TalkResult{TalkId: m.TalkID, Granted: m.Granted, Reason: reasonToProto(m.Reason)},
		}}
	case roapi.KindTalkStopped:
		return &roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_TalkStopped{
			TalkStopped: &roapiv1.TalkStopped{TalkId: m.TalkID, Reason: reasonToProto(m.Reason)},
		}}
	default: // KindHeartbeat, the only one left
		return &roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_Heartbeat{
			Heartbeat: &roapiv1.Heartbeat{Id: m.HeartbeatID},
		}}
	}
}

// streamError turns the reason why a session ended or could not begin into the error for
// the device. What it does not know comes from connect or the context, and connect gives
// that its code.
func streamError(reason error) error {
	var inUse *roapi.InUseError

	switch {
	case errors.Is(reason, errDeviceEnded), errors.Is(reason, errDeviceLost):
		return nil // nobody waits for an error
	case errors.As(reason, &inUse):
		return connect.NewError(connect.CodeResourceExhausted, reason)
	case errors.Is(reason, roapi.ErrStopped):
		return connect.NewError(connect.CodeUnavailable, reason)
	case errors.Is(reason, roapi.ErrDeviceSilent), errors.Is(reason, roapi.ErrDeviceStalled),
		errors.Is(reason, roapi.ErrHeartbeatUnanswered):
		return connect.NewError(connect.CodeDeadlineExceeded, reason)
	default:
		return reason
	}
}

// selectError turns the reason why the talk group of a Hello was not selected into the error
// for the device.
func selectError(err error) error {
	if errors.Is(err, comms.ErrNotRunning) { // comms stopped just after the session began
		return streamError(roapi.ErrStopped)
	}

	return connect.NewError(connect.CodeInvalidArgument, err)
}

func reasonToProto(r roapi.Reason) roapiv1.TalkReason {
	switch r {
	case roapi.ReasonBusy:
		return roapiv1.TalkReason_TALK_REASON_CHANNEL_BUSY
	case roapi.ReasonTimeLimit:
		return roapiv1.TalkReason_TALK_REASON_TIME_LIMIT
	case roapi.ReasonAudioStopped:
		return roapiv1.TalkReason_TALK_REASON_AUDIO_STOPPED
	case roapi.ReasonNotPermitted:
		return roapiv1.TalkReason_TALK_REASON_NOT_PERMITTED
	default:
		return roapiv1.TalkReason_TALK_REASON_UNSPECIFIED
	}
}

func talkerToProto(t roapi.Talker) roapiv1.Talker {
	switch t {
	case roapi.TalkerDevice:
		return roapiv1.Talker_TALKER_DEVICE
	case roapi.TalkerHeadset:
		return roapiv1.Talker_TALKER_HEADSET
	case roapi.TalkerMesh:
		return roapiv1.Talker_TALKER_MESH
	default:
		return roapiv1.Talker_TALKER_NOBODY
	}
}
