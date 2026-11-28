package websocket

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runTestHub starts a hub and joins it on cleanup.
func runTestHub(t *testing.T) (*Hub, context.CancelFunc) {
	t.Helper()

	hub := NewHub(nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		hub.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	return hub, cancel
}

// registerTestClient adds a client without a connection and waits for the hub
// to take it.
func registerTestClient(t *testing.T, hub *Hub) *Client {
	t.Helper()

	client := &Client{hub: hub, send: make(chan []byte, sendBufferSize), remoteAddr: "test:1"}
	hub.Register(client)
	require.Eventually(t, func() bool { return hub.ClientCount() == 1 }, time.Second, time.Millisecond)

	return client
}

func TestClient_SendQueuesForRegisteredClient(t *testing.T) {
	hub, _ := runTestHub(t)
	client := registerTestClient(t, hub)

	client.Send([]byte{0x0B, 0x01})

	select {
	case got := <-client.send:
		assert.Equal(t, []byte{0x0B, 0x01}, got)
	case <-time.After(time.Second):
		t.Fatal("message not queued")
	}
}

// The bridge sends PTT cues from the client's read goroutine, which can still
// be waiting on an RPC when the hub evicts the client or shuts down and closes
// its send channel. A send then must be dropped, not panic.
func TestClient_SendAfterRemovalDoesNotPanic(t *testing.T) {
	tests := []struct {
		name   string
		remove func(hub *Hub, client *Client, shutdown context.CancelFunc)
	}{
		{name: "evicted", remove: func(hub *Hub, client *Client, _ context.CancelFunc) { hub.Unregister(client) }},
		{name: "hub shut down", remove: func(_ *Hub, _ *Client, shutdown context.CancelFunc) { shutdown() }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hub, shutdown := runTestHub(t)
			client := registerTestClient(t, hub)

			tt.remove(hub, client, shutdown)
			require.Eventually(t, func() bool { return hub.ClientCount() == 0 }, time.Second, time.Millisecond)

			assert.NotPanics(t, func() { client.Send([]byte{0x0B, 0x01}) })
		})
	}
}

// Run with -race: sends racing the eviction must neither panic nor race.
func TestClient_SendRacingEviction(t *testing.T) {
	hub, _ := runTestHub(t)
	client := registerTestClient(t, hub)

	stop := make(chan struct{})
	sent := make(chan struct{})

	go func() {
		defer close(sent)

		for {
			select {
			case <-stop:
				return
			default:
				client.Send([]byte{0x0B, 0x02})
			}
		}
	}()

	hub.Unregister(client)
	require.Eventually(t, func() bool { return hub.ClientCount() == 0 }, time.Second, time.Millisecond)
	close(stop)
	<-sent
}
