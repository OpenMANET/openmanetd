package roapidevice_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/test/bufconn"

	roapiv1 "github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1"
	"github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1/roapiv1connect"
	"github.com/openmanet/openmanetd/internal/testutil/roapidevice"
)

// These tests hold the device to the rules of docs/roapi.md, against a node that says only
// what the test tells it to. They run on fake time.

const frameTime = 20 * time.Millisecond

// heard is one message from the device.
type heard struct {
	*roapiv1.StreamAudioRequest
	at time.Duration // since the session began
}

// fakeNode is the node's end of the sessions.
type fakeNode struct {
	roapiv1connect.UnimplementedRoapiServiceHandler

	network *bufconn.Listener
	say     chan *roapiv1.StreamAudioResponse // to the device
	hangUp  chan error                        // ends the session

	mu     sync.Mutex // protects the fields below
	deaf   bool       // refuses every device
	tokens []string   // of every attempt
	times  []time.Time
	heard  []heard
}

// onNode runs fn on fake time.
func onNode(t *testing.T, fn func(t *testing.T, n *fakeNode)) {
	t.Helper()

	synctest.Test(t, func(t *testing.T) {
		n := &fakeNode{
			network: bufconn.Listen(1 << 16),
			say:     make(chan *roapiv1.StreamAudioResponse),
			hangUp:  make(chan error),
		}

		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)

		_, handler := roapiv1connect.NewRoapiServiceHandler(n)
		srv := &http.Server{Handler: handler, Protocols: protocols, ReadHeaderTimeout: time.Minute}
		served := make(chan struct{})

		go func() {
			defer close(served)

			assert.ErrorIs(t, srv.Serve(n.network), http.ErrServerClosed)
		}()

		t.Cleanup(func() {
			assert.NoError(t, srv.Close())
			<-served
		})

		fn(t, n)
	})
}

func (n *fakeNode) StreamAudio(
	ctx context.Context, stream *connect.BidiStream[roapiv1.StreamAudioRequest, roapiv1.StreamAudioResponse],
) error {
	began := time.Now()

	n.mu.Lock()
	n.tokens = append(n.tokens, stream.RequestHeader().Get("Authorization"))
	n.times = append(n.times, began)
	deaf := n.deaf
	n.mu.Unlock()

	if deaf {
		return connect.NewError(connect.CodeUnavailable, errors.New("not now"))
	}

	go func() {
		for {
			m, err := stream.Receive()
			if err != nil {
				return
			}

			n.mu.Lock()
			n.heard = append(n.heard, heard{StreamAudioRequest: m, at: time.Since(began)})
			n.mu.Unlock()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("the device is gone: %w", ctx.Err())
		case err := <-n.hangUp:
			return err
		case m := <-n.say:
			if err := stream.Send(m); err != nil {
				return err
			}
		}
	}
}

// tell sends the device a message and lets it act on it. Before that it lets the device say
// what is due, so that no answer comes before its question.
func (n *fakeNode) tell(m *roapiv1.StreamAudioResponse) {
	synctest.Wait()

	n.say <- m

	synctest.Wait()
}

func (n *fakeNode) answer(id uint32, granted bool, reason roapiv1.TalkReason) {
	n.tell(&roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_TalkResult{
		TalkResult: &roapiv1.TalkResult{TalkId: id, Granted: granted, Reason: reason},
	}})
}

func (n *fakeNode) stopTalk(id uint32, reason roapiv1.TalkReason) {
	n.tell(&roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_TalkStopped{
		TalkStopped: &roapiv1.TalkStopped{TalkId: id, Reason: reason},
	}})
}

func (n *fakeNode) heartbeat(id uint32) {
	n.tell(&roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_Heartbeat{Heartbeat: &roapiv1.Heartbeat{Id: id}}})
}

func (n *fakeNode) startTalk(id uint32) {
	n.tell(&roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_TalkStart{
		TalkStart: &roapiv1.NodeTalkStart{TalkId: id, Talkgroup: 3},
	}})
}

// voice sends one frame in which every sample is the given one.
func (n *fakeNode) voice(id uint32, sample int16) {
	var data []byte
	for range 960 {
		data = binary.LittleEndian.AppendUint16(data, uint16(sample))
	}

	n.tell(&roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_Audio{Audio: &roapiv1.Audio{TalkId: id, Data: data}}})
}

func (n *fakeNode) endTalk(id uint32) {
	n.tell(&roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_TalkEnd{TalkEnd: &roapiv1.NodeTalkEnd{TalkId: id}}})
}

// take returns what the device has said since the last call.
func (n *fakeNode) take() []heard {
	synctest.Wait()

	n.mu.Lock()
	defer n.mu.Unlock()

	heard := n.heard
	n.heard = nil

	return heard
}

// attempts returns when the devices called, and with which tokens.
func (n *fakeNode) attempts() (times []time.Time, tokens []string) {
	n.mu.Lock()
	defer n.mu.Unlock()

	return append([]time.Time(nil), n.times...), append([]string(nil), n.tokens...)
}

func (n *fakeNode) setDeaf(deaf bool) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.deaf = deaf
}

func (n *fakeNode) throughMemory() roapidevice.Option {
	return roapidevice.WithDialer(func(ctx context.Context, _, _ string) (net.Conn, error) { return n.network.DialContext(ctx) })
}

// connect opens a session. Its hello stays among what the device has said.
func (n *fakeNode) connect(t *testing.T, options ...roapidevice.Option) *roapidevice.Device {
	t.Helper()

	return n.connectFor(context.Background(), t, options...)
}

func (n *fakeNode) connectFor(ctx context.Context, t *testing.T, options ...roapidevice.Option) *roapidevice.Device {
	t.Helper()

	go func() {
		n.say <- &roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_Ready{Ready: &roapiv1.Ready{ActiveTalkgroup: 4}}}
	}()

	d, err := roapidevice.Dial(ctx, "http://node", "secret", append(options, n.throughMemory())...)
	require.NoError(t, err)
	t.Cleanup(func() {
		select {
		case <-d.Done():
		case n.hangUp <- nil:
		}

		d.Close()
	})

	return d
}

// pass lets time go by.
func pass(d time.Duration) {
	<-time.After(d)
	synctest.Wait()
}

func TestDevice_Hello(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		d := n.connect(t, roapidevice.WithTalkgroup(4))
		assert.EqualValues(t, 4, d.Ready().GetActiveTalkgroup())

		first := n.take()
		require.Len(t, first, 1)
		assert.EqualValues(t, 4, first[0].GetHello().GetTalkgroup())
		assert.Equal(t, roapiv1.AudioFormat_AUDIO_FORMAT_PCM_S16LE_48K_MONO_20MS, first[0].GetHello().GetFormat())
		assert.NotEmpty(t, first[0].GetHello().GetName())

		_, tokens := n.attempts()
		assert.Equal(t, []string{"Bearer secret"}, tokens)
	})
}

// Most nodes ask for no token.
func TestDevice_NoToken(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		n.setDeaf(true) // which is enough to see the request

		_, err := roapidevice.Dial(t.Context(), "http://node", "", n.throughMemory())
		require.Equal(t, connect.CodeUnavailable, connect.CodeOf(err))

		_, tokens := n.attempts()
		assert.Equal(t, []string{""}, tokens, "no header")
	})
}

func TestDevice_Heartbeat(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		n.connect(t)
		n.take()
		pass(11 * time.Second)

		beats := n.take()
		require.Len(t, beats, 2)

		for i, beat := range beats {
			require.NotNil(t, beat.GetHeartbeat())
			assert.Zero(t, beat.GetHeartbeat().GetId(), "it answers nothing")
			assert.Equal(t, time.Duration(i+1)*5*time.Second, beat.at)
		}
	})
}

func TestDevice_AnswersHeartbeats(t *testing.T) {
	type beat struct {
		id uint32
		at time.Duration
	}

	for name, tt := range map[string]struct {
		options []roapidevice.Option
		want    []beat
	}{
		"at once":    {nil, []beat{{1, 3 * time.Second}, {2, 7 * time.Second}, {0, 12 * time.Second}}},
		"not at all": {[]roapidevice.Option{roapidevice.WithoutAnswers()}, []beat{{0, 5 * time.Second}, {0, 10 * time.Second}}},
	} {
		t.Run(name, func(t *testing.T) {
			onNode(t, func(t *testing.T, n *fakeNode) {
				n.connect(t, tt.options...)
				n.take()
				pass(3 * time.Second)
				n.heartbeat(1)
				pass(4 * time.Second)
				n.heartbeat(2)
				pass(6 * time.Second)

				var got []beat

				for _, m := range n.take() {
					require.NotNil(t, m.GetHeartbeat())
					got = append(got, beat{m.GetHeartbeat().GetId(), m.at})
				}

				assert.Equal(t, tt.want, got)
			})
		})
	}
}

func TestDevice_DropsASilentNode(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		d := n.connect(t)
		began := time.Now()

		<-d.Done()
		assert.Equal(t, 15*time.Second, time.Since(began))
		assert.ErrorContains(t, d.Err(), "the node sent nothing for 15 s")
	})
}

func TestDevice_EndsWithItsContext(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		ctx, cancel := context.WithCancel(t.Context())
		d := n.connectFor(ctx, t)

		cancel()
		synctest.Wait()

		select {
		case <-d.Done():
			assert.Error(t, d.Err())
		default:
			t.Error("the session goes on")
		}
	})
}

func TestDevice_Talk(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		d := n.connect(t)
		n.take()

		for talk := range uint32(2) {
			said := make(chan error, 1)

			go func() { said <- d.SendTone(3) }()

			n.answer(talk+1, true, 0)
			require.NoError(t, <-said)

			log := n.take()
			require.Len(t, log, 5)
			assert.Equal(t, talk+1, log[0].GetTalkStart().GetTalkId())

			for i, m := range log[1:4] {
				assert.Equal(t, talk+1, m.GetAudio().GetTalkId())
				assert.EqualValues(t, i, m.GetAudio().GetSequence())
				assert.Len(t, m.GetAudio().GetData(), 1920)
				assert.Equal(t, time.Duration(i)*frameTime, m.at-log[0].at)
			}

			assert.Equal(t, talk+1, log[4].GetTalkEnd().GetTalkId())
		}
	})
}

func TestDevice_AsksAgainWhileBusy(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		d := n.connect(t)
		n.take()

		said := make(chan error, 1)

		go func() { said <- d.SendTone(30) }()

		n.answer(1, false, roapiv1.TalkReason_TALK_REASON_CHANNEL_BUSY)
		pass(200 * time.Millisecond)
		n.answer(2, false, roapiv1.TalkReason_TALK_REASON_CHANNEL_BUSY)
		pass(200 * time.Millisecond)
		n.answer(3, true, 0)
		require.NoError(t, <-said)

		var (
			asked    []time.Duration
			sequence uint32
		)

		for _, m := range n.take() {
			switch {
			case m.GetTalkStart() != nil:
				asked = append(asked, m.at)
				assert.EqualValues(t, len(asked), m.GetTalkStart().GetTalkId())
			case m.GetAudio().GetTalkId() == 3:
				assert.Equal(t, sequence, m.GetAudio().GetSequence())

				sequence++
			}
		}

		require.Len(t, asked, 3)
		assert.Equal(t, 200*time.Millisecond, asked[1]-asked[0])
		assert.Equal(t, 200*time.Millisecond, asked[2]-asked[1])
		assert.EqualValues(t, 10, sequence, "the rest of the tone")
	})
}

// After a time limit the device waits until its radio is quiet, and after any other stop it
// starts again.
func TestDevice_AfterAStop(t *testing.T) {
	for reason, starts := range map[roapiv1.TalkReason]int{
		roapiv1.TalkReason_TALK_REASON_TIME_LIMIT:    1,
		roapiv1.TalkReason_TALK_REASON_AUDIO_STOPPED: 2,
	} {
		t.Run(reason.String(), func(t *testing.T) {
			onNode(t, func(t *testing.T, n *fakeNode) {
				d := n.connect(t)
				n.take()

				said := make(chan error, 1)

				go func() { said <- d.SendTone(20) }()

				n.answer(1, true, 0)
				pass(5*frameTime + time.Millisecond)
				n.stopTalk(1, reason)
				n.take()
				pass(frameTime)

				if starts == 2 {
					n.answer(2, true, 0)
				}

				assert.ErrorContains(t, <-said, reason.String())

				log := n.take()
				last := log[len(log)-1]
				assert.EqualValues(t, starts, last.GetTalkEnd().GetTalkId())
				assert.Equal(t, 20*frameTime, last.at)

				for _, m := range log[:len(log)-1] {
					assert.False(t, m.GetAudio().GetTalkId() == 1 || m.GetTalkEnd() != nil, "%v", m)
				}
			})
		})
	}
}

func TestDevice_Unkeys(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		d := n.connect(t)

		n.startTalk(1)
		n.voice(1, 1)
		n.endTalk(1)
		n.voice(1, 2) // too late

		n.startTalk(2)
		n.voice(2, 3)
		pass(500*time.Millisecond - 1)
		n.voice(2, 4) // just in time
		pass(500 * time.Millisecond)
		n.voice(2, 5) // the radio is not keyed any more

		n.hangUp <- nil

		<-d.Done()

		talks := d.Talks()
		require.Len(t, talks, 2)
		assert.True(t, talks[0].Ended)
		assert.False(t, talks[1].Ended)
		assert.EqualValues(t, 3, talks[1].Talkgroup)

		var frames []int16
		for i := 0; i < len(d.Received()); i += 960 {
			frames = append(frames, d.Received()[i])
		}

		assert.Equal(t, []int16{1, 3, 4}, frames)
	})
}

func TestDevice_RefusesATalkWhileItsRadioReceives(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		d := n.connect(t)
		said := make(chan error, 1)

		go func() { said <- d.SendTone(5) }()

		n.answer(1, false, roapiv1.TalkReason_TALK_REASON_NOT_PERMITTED)
		n.startTalk(1)
		n.voice(1, 1)
		assert.ErrorContains(t, <-said, "TALK_REASON_NOT_PERMITTED")
		n.voice(1, 2) // the radio is free by now, but the talk stays refused
		n.endTalk(1)

		assert.Empty(t, d.Received())
		require.Len(t, d.Talks(), 1)
		assert.True(t, d.Talks()[0].Refused)
	})
}

func TestDevice_IgnoresAudioOfAnotherTalk(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		d := n.connect(t)

		n.startTalk(1)
		n.voice(2, 7)
		n.voice(1, 3)

		received := d.Received()
		require.Len(t, received, 960)
		assert.EqualValues(t, 3, received[0])
	})
}

func TestDevice_TalkWhenTheSessionIsOver(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		d := n.connect(t)
		n.hangUp <- nil

		<-d.Done()
		synctest.Wait()

		for _, frames := range []int{0, 1} {
			assert.Equal(t, d.Err(), d.SendTone(frames), "%d frames", frames)
		}
	})
}

func TestDevice_SessionEndsDuringATalk(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		d := n.connect(t)
		said := make(chan error, 1)
		began := time.Now()

		go func() { said <- d.SendTone(30) }()

		n.answer(1, true, 0)
		pass(5 * frameTime)

		n.hangUp <- nil

		err := <-said
		assert.Equal(t, d.Err(), err)
		assert.Less(t, time.Since(began), 30*frameTime, "the rest of the tone was waited for")
	})
}

func TestDial_Fails(t *testing.T) {
	noRoute := roapidevice.WithDialer(func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no route")
	})

	_, err := roapidevice.Dial(t.Context(), "http://node", "secret", noRoute)
	assert.ErrorContains(t, err, "connect to the node: no route")

	_, err = roapidevice.Dial(t.Context(), "http://no such\x7f", "secret", noRoute)
	assert.ErrorContains(t, err, "open the stream")
}

// A connection that is made after the session has been given up is closed.
func TestDial_GivenUpWhileItConnects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		ours, theirs := net.Pipe()

		t.Cleanup(func() { _ = theirs.Close() })

		late := roapidevice.WithDialer(func(context.Context, string, string) (net.Conn, error) {
			cancel()
			<-time.After(time.Second) // fake time: the device closes its line first

			return ours, nil
		})

		_, err := roapidevice.Dial(ctx, "http://node", "secret", late)
		require.Error(t, err)
		synctest.Wait()

		// Dial returns before the dialer does, so the wait has to outlast the dialer's.
		require.NoError(t, theirs.SetReadDeadline(time.Now().Add(time.Minute)))
		_, err = theirs.Read(make([]byte, 1))
		assert.ErrorIs(t, err, io.EOF, "the connection is still open")
	})
}

func TestRedial(t *testing.T) {
	onNode(t, func(t *testing.T, n *fakeNode) {
		n.setDeaf(true)

		reads := 0
		readToken := func() (string, error) {
			if reads++; reads == 2 {
				return "", errors.New("no file yet")
			}

			return string(rune('a' + reads - 1)), nil
		}

		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Second)
		defer cancel()

		began := time.Now()
		_, err := roapidevice.Redial(ctx, "http://node", readToken, n.throughMemory())
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, connect.CodeUnavailable, connect.CodeOf(errors.Unwrap(err)), "it says why the last attempt failed: %v", err)

		times, tokens := n.attempts()

		var waits []time.Duration
		for _, at := range times {
			waits = append(waits, at.Sub(began)/time.Second)
		}

		assert.Equal(t, []time.Duration{1, 7, 15, 31, 61, 91}, waits, "1, 2, 4, 8, 16, 30, 30 s apart; the second had no token")
		assert.Equal(t, []string{"Bearer a", "Bearer c", "Bearer d", "Bearer e", "Bearer f", "Bearer g"}, tokens)
	})
}
