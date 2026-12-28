//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	roapiv1 "github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1"
	"github.com/openmanet/openmanetd/internal/api/openmanet/roapi/v1/roapiv1connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// The tests in this file wait for limits of many seconds, so they run on fake time. The
// server, the engine and the HTTP/2 client are the real ones, but the connection is in
// memory. A goroutine that stays behind fails the test.

// inBubble runs fn on fake time with a server that is reached through memory.
func inBubble(t *testing.T, o serverOptions, fn func(t *testing.T, srv *testServer)) {
	t.Helper()

	synctest.Test(t, func(t *testing.T) {
		pipes := &pipeListener{accepted: make(chan net.Conn), closed: make(chan struct{})}
		o.listener, o.dial = pipes, pipes.dial

		srv := startServer(t, o)
		srv.patient = true

		fn(t, srv)
	})
}

// pipeListener hands out connections in memory.
type pipeListener struct {
	accepted chan net.Conn
	closed   chan struct{}
	once     sync.Once
}

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, node := net.Pipe()

	select {
	case l.accepted <- node:
		return client, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("dial: %w", ctx.Err())
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.accepted:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })

	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "node"} }

func TestRoapi_HelloTimeout(t *testing.T) {
	inBubble(t, serverOptions{readTimeout: tooLong}, func(t *testing.T, srv *testServer) {
		d := srv.open(t, nil)
		began := time.Now()
		_, err := d.receiveEnd(t)
		assertCode(t, connect.CodeDeadlineExceeded, err)
		assert.Equal(t, 5*time.Second, time.Since(began))
	})

	inBubble(t, serverOptions{readTimeout: tooLong}, func(t *testing.T, srv *testServer) {
		d := srv.open(t, nil)

		time.Sleep(5*time.Second - time.Millisecond)
		d.send(t, hello("gateway"))
		assert.NotNil(t, d.receive(t).GetReady(), "just in time")
	})
}

// TestRoapi_Heartbeats keeps a session open for a minute in which nobody talks.
func TestRoapi_Heartbeats(t *testing.T) {
	inBubble(t, serverOptions{}, func(t *testing.T, srv *testServer) {
		d := srv.connect(t, "gateway")
		began := time.Now()

		for id := range uint32(12) {
			m, err := d.stream.Receive()
			require.NoError(t, err)
			require.NotNil(t, m.GetHeartbeat())
			assert.Equal(t, id+1, m.GetHeartbeat().GetId())
			d.send(t, heartbeat(m.GetHeartbeat().GetId()))
		}

		assert.InDelta(t, 60, time.Since(began).Seconds(), 1)
		assert.True(t, srv.comms.status().Connected)
	})
}

func TestRoapi_SilentDevice(t *testing.T) {
	inBubble(t, serverOptions{}, func(t *testing.T, srv *testServer) {
		d := srv.connect(t, "gateway")
		began := time.Now()

		_, err := d.receiveEnd(t)
		assertRefused(t, connect.CodeDeadlineExceeded, "sent nothing for 15 s", err)
		assert.InDelta(t, 15, time.Since(began).Seconds(), 0.1)
	})
}

// TestRoapi_DeviceSetsATimeLimit has a device whose RPC library puts a time limit on the
// call. The node then ends the stream itself, although the device still sends.
func TestRoapi_DeviceSetsATimeLimit(t *testing.T) {
	inBubble(t, serverOptions{}, func(t *testing.T, srv *testServer) {
		d := srv.open(t, http.Header{"Connect-Timeout-Ms": {"3000"}})
		began := time.Now()

		d.send(t, hello("gateway"))
		require.NotNil(t, d.receive(t).GetReady())

		_, err := d.receiveEnd(t)
		assertCode(t, connect.CodeDeadlineExceeded, err)
		assert.Equal(t, 3*time.Second, time.Since(began))
	})

	// The same while the node waits to send, so that nothing on the stream shows it.
	small := &http.HTTP2Config{MaxReceiveBufferPerStream: 64 << 10}

	inBubble(t, serverOptions{clientHTTP2: small}, func(t *testing.T, srv *testServer) {
		d := srv.open(t, http.Header{"Connect-Timeout-Ms": {"3000"}})
		d.send(t, hello("gateway"))
		require.NotNil(t, d.receive(t).GetReady())
		synctest.Wait()

		srv.node.mesh.say(10_000)
		time.Sleep(3*time.Second - time.Millisecond)
		require.True(t, srv.isStuck())
		require.True(t, srv.comms.status().Connected)

		time.Sleep(time.Second + 2*time.Millisecond)
		synctest.Wait()
		assert.False(t, srv.comms.status().Connected)
		assert.Empty(t, streamGoroutines())
	})
}

// TestRoapi_StalledDevice has a device that asks to talk over and over without reading
// the answers. It starts to read when the node gives it up, so that it learns why. The small
// window has the node stuck at once. The default takes 4 MiB first, and what the node does
// until then is in TestRoapi_DeviceThatStopsReading.
func TestRoapi_StalledDevice(t *testing.T) {
	small := &http.HTTP2Config{MaxReceiveBufferPerStream: 64 << 10}

	inBubble(t, serverOptions{clientHTTP2: small}, func(t *testing.T, srv *testServer) {
		d := srv.connect(t, "gateway")
		srv.node.mesh.say(100)
		time.Sleep(soon)
		require.True(t, srv.isStuck())

		for id := range uint32(100) {
			d.send(t, talkStart(id+1))
		}

		synctest.Wait()
		require.False(t, srv.comms.status().Connected)

		_, err := d.receiveEnd(t)
		assertRefused(t, connect.CodeDeadlineExceeded, "does not read", err)
	})
}

// TestRoapi_DeviceThatStopsReading has a device that goes on sending but reads nothing. The
// next device then gets in, whatever else goes on in the meantime.
//
// The window of the client decides what the node can see by itself. Go's default takes 4 MiB,
// more than 40 s of audio, so only the missing answers to the heartbeats tell in good time. A
// window of 64 KiB is full in less than a second. The older limit then acts first, for a
// message that has waited for 15 s, and hides whether the heartbeats work.
func TestRoapi_DeviceThatStopsReading(t *testing.T) {
	const (
		oneSecond = int(time.Second / frameTime)
		unheard   = 20*time.Second - 100*time.Millisecond // the first heartbeat leaves after 5 s
	)

	for name, tt := range map[string]struct {
		window   int  // 0 for the default
		talk     int  // seconds that the mesh talks, from the start
		pause    int  // seconds of silence after which it does that again, 0 for never
		asks     bool // the device asks to talk every 4 s, instead of sending a heartbeat
		talks    bool // the device talks all the time instead
		shortest time.Duration
		reason   string
	}{
		"nobody talks":             {shortest: unheard, reason: "had no answer"},
		"the mesh talks":           {talk: 60, shortest: unheard, reason: "had no answer"},
		"the mesh talks at times":  {talk: 1, pause: 4, shortest: unheard, reason: "had no answer"},
		"the device asks to talk":  {asks: true, shortest: unheard, reason: "had no answer"},
		"the device talks":         {talks: true, shortest: unheard, reason: "had no answer"},
		"the mesh, a small window": {window: 64 << 10, talk: 60, shortest: 15 * time.Second, reason: "does not read"},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, serverOptions{clientHTTP2: &http.HTTP2Config{MaxReceiveBufferPerStream: tt.window}}, func(t *testing.T, srv *testServer) {
				d := srv.connect(t, "gateway")
				began := time.Now()

				srv.node.mesh.say(tt.talk * oneSecond)

				if tt.talks {
					d.startTalk(t, 1)
				}

				for step := 1; srv.comms.status().Connected; step++ {
					require.LessOrEqual(t, time.Since(began), 20*time.Second, "the session is still there")

					if tt.pause > 0 && step%(10*(tt.talk+tt.pause)) == 0 {
						srv.node.mesh.say(tt.talk * oneSecond)
					}

					switch {
					case tt.talks:
						require.True(t, srv.node.isTransmitting())

						for range 100 * time.Millisecond / frameTime {
							d.send(t, audio(1, 0, frame(0)))
						}
					case step%40 != 0: // every 4 s
					case tt.asks:
						d.send(t, talkStart(uint32(step)))
						d.send(t, talkEnd(uint32(step)))
					default:
						d.send(t, heartbeat(0))
					}

					time.Sleep(100 * time.Millisecond)
					synctest.Wait()
				}

				assert.GreaterOrEqual(t, time.Since(began), tt.shortest)

				// At once, because the node waits only 1 s for the device to take the reason.
				_, err := d.receiveEnd(t)
				assertRefused(t, connect.CodeDeadlineExceeded, tt.reason, err)

				srv.connect(t, "next")
			})
		})
	}
}

// TestRoapi_Reasons checks why talks are refused or stopped, in both directions.
func TestRoapi_Reasons(t *testing.T) {
	inBubble(t, serverOptions{}, func(t *testing.T, srv *testServer) {
		d := srv.connect(t, "gateway")

		refused := func(id uint32, reason roapiv1.TalkReason) {
			t.Helper()
			d.send(t, talkStart(id))

			answer := d.receive(t)
			for answer.GetAudio() != nil { // of a talk that is on
				answer = d.receive(t)
			}

			result := answer.GetTalkResult()
			require.NotNil(t, result)
			assert.Equal(t, id, result.GetTalkId())
			assert.False(t, result.GetGranted())
			assert.Equal(t, reason, result.GetReason())
		}
		stopped := func(id uint32, reason roapiv1.TalkReason) {
			t.Helper()

			stop := d.receive(t).GetTalkStopped()
			require.NotNil(t, stop)
			assert.Equal(t, id, stop.GetTalkId())
			assert.Equal(t, reason, stop.GetReason())
		}

		srv.node.setMuted(true)
		refused(1, roapiv1.TalkReason_TALK_REASON_NOT_PERMITTED)
		srv.node.setMuted(false)

		d.startTalk(t, 2)
		stopped(2, roapiv1.TalkReason_TALK_REASON_AUDIO_STOPPED)

		d.startTalk(t, 3)

		var saying sync.WaitGroup

		saying.Go(func() { d.say(t, 3, int(maxTalk/frameTime)+1) })
		stopped(3, roapiv1.TalkReason_TALK_REASON_TIME_LIMIT) // until then this answers the heartbeats
		saying.Wait()
		refused(4, roapiv1.TalkReason_TALK_REASON_TIME_LIMIT)
		d.send(t, talkEnd(3))

		srv.node.mesh.say(int(maxTalk/frameTime) + 50)
		require.NotNil(t, d.receive(t).GetTalkStart())
		refused(5, roapiv1.TalkReason_TALK_REASON_CHANNEL_BUSY)

		for {
			m := d.receive(t)
			if end := m.GetTalkEnd(); end != nil {
				assert.EqualValues(t, 1, end.GetTalkId())
				assert.Equal(t, roapiv1.TalkReason_TALK_REASON_TIME_LIMIT, end.GetReason())

				break
			}

			require.NotNil(t, m.GetAudio())
			d.send(t, &roapiv1.StreamAudioRequest{})
		}
	})
}

// TestRoapi_NoRoomForTheAnswer has a device that says from the start that it has no room
// for any data. The node can then neither open its session nor tell it why it is refused.
func TestRoapi_NoRoomForTheAnswer(t *testing.T) {
	for name, first := range map[string]*roapiv1.StreamAudioRequest{
		"accepted": hello("gateway"),
		"refused":  audio(1, 0, nil),
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, serverOptions{}, func(t *testing.T, srv *testServer) {
				d := srv.dialRaw(t)
				reset := d.readAll()
				d.request(t, "application/connect+proto", http2.Setting{ID: http2.SettingInitialWindowSize, Val: 0})
				d.send(t, first)

				time.Sleep(time.Second - time.Millisecond)
				synctest.Wait()
				require.NotEmpty(t, streamGoroutines(), "the node waits for room")

				time.Sleep(2 * time.Millisecond)
				synctest.Wait()
				assert.Empty(t, streamGoroutines())
				assert.False(t, srv.comms.status().Connected, "the slot is free again")
				assert.Equal(t, http2.ErrCodeInternal, <-reset)

				time.Sleep(time.Minute)
				assert.False(t, d.isClosed(), "a stream that could be reset does not cost the connection")
			})
		})
	}
}

// TestRoapi_OneLimitForTheEnd has a device that is slow to make room for the last messages,
// and makes none for the reason that follows them. It gets one second for both together.
func TestRoapi_OneLimitForTheEnd(t *testing.T) {
	inBubble(t, serverOptions{}, func(t *testing.T, srv *testServer) {
		d := srv.dialRaw(t)
		reset := d.readAll()
		room := func(messages ...*roapiv1.StreamAudioResponse) {
			size := 0
			for _, m := range messages {
				size += 5 + proto.Size(m) // connect puts 5 bytes before each message
			}

			require.NoError(t, d.framer.WriteWindowUpdate(1, uint32(size)))
		}

		d.request(t, "application/connect+proto", http2.Setting{ID: http2.SettingInitialWindowSize, Val: 0})
		d.send(t, hello("gateway"))
		room(&roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_Ready{
			Ready: &roapiv1.Ready{ActiveTalkgroup: activeGroup, MaxTalk: durationpb.New(maxTalk)},
		}})
		synctest.Wait()
		require.True(t, srv.node.hasDevice())

		srv.node.headset.say(1)
		time.Sleep(soon)
		srv.comms.Disable()
		time.Sleep(900 * time.Millisecond)
		room(&roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_TalkStart{
			TalkStart: &roapiv1.NodeTalkStart{TalkId: 1, Talkgroup: activeGroup},
		}}, &roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_Audio{
			Audio: &roapiv1.Audio{TalkId: 1, Data: frame(0)},
		}}, &roapiv1.StreamAudioResponse{Message: &roapiv1.StreamAudioResponse_TalkEnd{
			TalkEnd: &roapiv1.NodeTalkEnd{TalkId: 1},
		}})
		synctest.Wait()

		handler := strings.Join(streamGoroutines(), "\n")
		require.NotContains(t, handler, "RoapiService).StreamAudio", "the last messages were sent")
		require.Contains(t, handler, "connect.(*Handler).ServeHTTP", "the reason was not")

		time.Sleep(101 * time.Millisecond)
		synctest.Wait()
		assert.Empty(t, streamGoroutines())
		assert.Len(t, reset, 1)
	})
}

// TestRoapi_DeafSocket has a device whose socket takes nothing at all, from the start or
// from some moment on. The node cannot end its stream then, however it wants to.
func TestRoapi_DeafSocket(t *testing.T) {
	const protocol = "application/connect+proto"

	tests := map[string]struct {
		contentType string
		first       *roapiv1.StreamAudioRequest
		after       time.Duration // when the node wants to end the stream or cannot open it
		token       string        // empty on a node that asks for none
	}{
		"not a stream":            {"text/plain", nil, 0, ""},
		"refused":                 {protocol, audio(1, 0, nil), 0, ""},
		"no hello":                {protocol, nil, 5 * time.Second, ""},
		"Ready that cannot leave": {protocol, hello("gateway"), 0, ""},
		"wrong token":             {protocol, nil, 0, "wrong"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			inBubble(t, serverOptions{auth: tt.token != "", settings: roapiLocked}, func(t *testing.T, srv *testServer) {
				d := srv.dialRaw(t)
				d.token = tt.token
				d.request(t, tt.contentType)

				if tt.first != nil {
					d.send(t, tt.first)
				}

				time.Sleep(tt.after + 1500*time.Millisecond - time.Millisecond)
				require.False(t, d.isClosed())

				time.Sleep(2 * time.Millisecond)
				assert.True(t, d.isClosed(), "the node gives the connection up")
				assert.Empty(t, streamGoroutines())
				assert.False(t, srv.comms.status().Connected, "the slot is free again")
			})
		})
	}

	// The device falls silent as well, so the session ends after 15 s.
	t.Run("in a session", func(t *testing.T) {
		inBubble(t, serverOptions{}, func(t *testing.T, srv *testServer) {
			d := srv.dialRaw(t)
			ready := make(chan struct{})

			go func() {
				defer close(ready)

				for {
					f, err := d.framer.ReadFrame()
					if _, ok := f.(*http2.DataFrame); ok || err != nil {
						return
					}
				}
			}()

			d.request(t, protocol)
			d.send(t, hello("gateway"))
			<-ready

			time.Sleep(16500*time.Millisecond - time.Millisecond)
			require.False(t, srv.comms.status().Connected)
			require.False(t, d.isClosed())

			time.Sleep(2 * time.Millisecond)
			assert.True(t, d.isClosed(), "the node gives the connection up")
			assert.Empty(t, streamGoroutines())
		})
	})
}

// TestRoapi_KeepsTheConnection ends streams in time, in every way that leaves the
// connection usable. Other calls may share it, so it has to stay open.
func TestRoapi_KeepsTheConnection(t *testing.T) {
	small := &http.HTTP2Config{MaxReceiveBufferPerStream: 64 << 10}

	for name, end := range map[string]func(t *testing.T, srv *testServer, d *device){
		"refused":  func(t *testing.T, _ *testServer, d *device) { d.send(t, audio(1, 0, nil)) },
		"no hello": func(*testing.T, *testServer, *device) { time.Sleep(6 * time.Second) },
		"ended by the device": func(t *testing.T, _ *testServer, d *device) {
			d.send(t, hello("gateway"))
			require.NotNil(t, d.receive(t).GetReady())
			time.Sleep(10 * time.Second) // longer than the limit for Ready
			require.NoError(t, d.stream.CloseRequest())
		},
		"comms stops": func(t *testing.T, srv *testServer, d *device) {
			d.send(t, hello("gateway"))
			require.NotNil(t, d.receive(t).GetReady())
			srv.comms.Disable()
		},
		"device does not read its stream": func(t *testing.T, srv *testServer, d *device) {
			d.send(t, hello("gateway"))
			require.NotNil(t, d.receive(t).GetReady())
			synctest.Wait()
			srv.node.mesh.say(10_000)
			time.Sleep(soon)
			require.True(t, srv.isStuck())
			srv.comms.Disable()
		},
	} {
		t.Run(name, func(t *testing.T) {
			inBubble(t, serverOptions{clientHTTP2: small}, func(t *testing.T, srv *testServer) {
				client, ctx, conns := srv.rpc(t, nil)

				stream, err := client.StreamAudio(ctx)
				require.NoError(t, err)

				end(t, srv, &device{stream: stream, conns: conns})
				time.Sleep(10 * time.Second)
				require.Empty(t, streamGoroutines(), "the stream has ended")

				_, err = client.GetRoapiStatus(ctx, &roapiv1.GetRoapiStatusRequest{})
				require.NoError(t, err)
				assert.Equal(t, 1, conns.count(), "the other call has the same connection")
			})
		})
	}
}

// rawDevice speaks HTTP/2 by hand, so that it can read as little as it likes.
type rawDevice struct {
	conn   net.Conn
	framer *http2.Framer
	token  string
}

func (s *testServer) dialRaw(t *testing.T) *rawDevice {
	t.Helper()

	conn, err := s.dial(t.Context(), "", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return &rawDevice{conn: conn, framer: http2.NewFramer(conn, conn)}
}

// readAll reads everything that the node sends and returns the reasons of the resets.
func (d *rawDevice) readAll() <-chan http2.ErrCode {
	resets := make(chan http2.ErrCode, 1) // the node resets the only stream once

	go func() {
		defer close(resets)

		for {
			f, err := d.framer.ReadFrame()
			if err != nil {
				return
			}

			if r, ok := f.(*http2.RSTStreamFrame); ok {
				resets <- r.ErrCode
			}
		}
	}()

	return resets
}

// request opens the stream.
func (d *rawDevice) request(t *testing.T, contentType string, settings ...http2.Setting) {
	t.Helper()

	var headers bytes.Buffer

	fields := hpack.NewEncoder(&headers)
	for _, field := range [][2]string{
		{":method", http.MethodPost}, {":scheme", "http"}, {":authority", "node"},
		{":path", roapiv1connect.RoapiServiceStreamAudioProcedure}, {"content-type", contentType},
		{"authorization", "Bearer " + d.token},
	} {
		require.NoError(t, fields.WriteField(hpack.HeaderField{Name: field[0], Value: field[1]}))
	}

	_, err := io.WriteString(d.conn, http2.ClientPreface)
	require.NoError(t, err)
	require.NoError(t, d.framer.WriteSettings(settings...))
	require.NoError(t, d.framer.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: headers.Bytes(), EndHeaders: true}))
}

func (d *rawDevice) send(t *testing.T, m *roapiv1.StreamAudioRequest) {
	t.Helper()

	message, err := proto.Marshal(m)
	require.NoError(t, err)
	require.NoError(t, d.framer.WriteData(1, false, append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(message))), message...)))
}

// isClosed reports whether the node has closed the connection. A node that has not reads
// the ping.
func (d *rawDevice) isClosed() bool { return d.framer.WritePing(false, [8]byte{}) != nil }
