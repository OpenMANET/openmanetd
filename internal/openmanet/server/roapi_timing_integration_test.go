//go:build integration

package server_test

import (
	"bytes"
	"context"
	"fmt"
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

		for range 12 {
			m, err := d.stream.Receive()
			require.NoError(t, err)
			require.NotNil(t, m.GetHeartbeat())
			d.send(t, &roapiv1.StreamAudioRequest{Message: &roapiv1.StreamAudioRequest_Heartbeat{Heartbeat: &roapiv1.Heartbeat{}}})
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
// the answers. It starts to read when the node gives it up, so that it learns why.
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
		d.say(t, 3, int(maxTalk/frameTime)+1)
		stopped(3, roapiv1.TalkReason_TALK_REASON_TIME_LIMIT)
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
				conn, err := srv.dial(t.Context(), "", "")
				require.NoError(t, err)
				t.Cleanup(func() { _ = conn.Close() })

				message, err := proto.Marshal(first)
				require.NoError(t, err)

				var headers bytes.Buffer

				fields := hpack.NewEncoder(&headers)
				for _, field := range [][2]string{
					{":method", http.MethodPost}, {":scheme", "http"}, {":authority", "node"},
					{":path", roapiv1connect.RoapiServiceStreamAudioProcedure}, {"content-type", "application/connect+proto"},
				} {
					require.NoError(t, fields.WriteField(hpack.HeaderField{Name: field[0], Value: field[1]}))
				}

				framer := http2.NewFramer(conn, conn)
				reset := make(chan http2.ErrCode, 1)

				go func() {
					defer close(reset)

					for {
						f, readErr := framer.ReadFrame()
						if readErr != nil {
							return
						}

						if r, ok := f.(*http2.RSTStreamFrame); ok {
							reset <- r.ErrCode

							return
						}
					}
				}()

				_, err = conn.Write([]byte(http2.ClientPreface))
				require.NoError(t, err)
				require.NoError(t, framer.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: 0}))
				require.NoError(t, framer.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: headers.Bytes(), EndHeaders: true}))
				require.NoError(t, framer.WriteData(1, false, append([]byte{0, 0, 0, 0, byte(len(message))}, message...)))

				synctest.Wait()
				require.NotEmpty(t, streamGoroutines(), "the node waits for room")

				time.Sleep(6*time.Second + time.Millisecond)
				synctest.Wait()
				assert.Empty(t, streamGoroutines(), strings.Join(streamGoroutines(), "\n"))
				assert.False(t, srv.comms.status().Connected, "the slot is free again")
				assert.Equal(t, http2.ErrCodeInternal, <-reset)
			})
		})
	}
}
