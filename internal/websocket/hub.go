package websocket

import (
	"context"
	"sync"

	"github.com/openmanet/openmanetd/internal/util/logger"
	"github.com/rs/zerolog"
)

// MessageHandler is called by the hub when a client sends a binary message.
// Implementations must not retain the data slice after returning.
type MessageHandler func(client *Client, data []byte)

// Hub maintains the set of active clients and broadcasts messages.
type Hub struct {
	log        zerolog.Logger
	clients    map[*Client]struct{}
	register   chan *Client
	unregister chan *Client
	broadcast  chan []byte
	done       chan struct{} // closed when Run returns
	handler    MessageHandler
	mu         sync.RWMutex
}

// NewHub creates a new Hub with the given message handler.
func NewHub(handler MessageHandler) *Hub {
	return &Hub{
		clients:    make(map[*Client]struct{}),
		register:   make(chan *Client, 16),
		unregister: make(chan *Client, 16),
		broadcast:  make(chan []byte, 256),
		done:       make(chan struct{}),
		handler:    handler,
		log:        logger.GetLogger("websocket.hub"),
	}
}

// Run starts the hub's event loop. It should be called in a goroutine.
// It returns when ctx is canceled, closing all client send channels.
func (h *Hub) Run(ctx context.Context) {
	defer close(h.done)

	for {
		select {
		case <-ctx.Done():
			h.mu.Lock()
			for client := range h.clients {
				close(client.send)
				delete(h.clients, client)
			}
			h.mu.Unlock()

			return

		case client := <-h.register:
			h.mu.Lock()
			h.clients[client] = struct{}{}
			h.mu.Unlock()
			h.log.Info().Str("remote", client.remoteAddr).Msg("client registered")

		case client := <-h.unregister:
			h.mu.Lock()
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				close(client.send)
			}
			h.mu.Unlock()
			h.log.Info().Str("remote", client.remoteAddr).Msg("client unregistered")

		case message := <-h.broadcast:
			h.mu.RLock()

			for client := range h.clients {
				select {
				case client.send <- message:
				default:
					// Client send buffer full; schedule disconnect.
					select {
					case h.unregister <- client:
					default:
						go h.unregisterAsync(client)
					}
				}
			}

			h.mu.RUnlock()
		}
	}
}

// SendTo queues data for one client, dropping it if the client has been
// removed or its buffer is full. Every close of a client's send channel happens
// under h.mu.Lock together with its removal, so holding the read lock and
// checking membership means the channel cannot be closed underneath the send.
// The send is non-blocking, so the lock is never held across a wait.
func (h *Hub) SendTo(client *Client, data []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	if _, ok := h.clients[client]; !ok {
		return
	}

	client.trySend(data)
}

// BroadcastAudioRX sends an audio RX frame to all clients subscribed to the given channel.
func (h *Hub) BroadcastAudioRX(channel byte, data []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	for client := range h.clients {
		if client.IsRXEnabled(channel) {
			select {
			case client.send <- data:
			default:
				select {
				case h.unregister <- client:
				default:
					go h.unregisterAsync(client)
				}
			}
		}
	}
}

// RelayToOthers sends data to all clients except the sender.
func (h *Hub) RelayToOthers(sender *Client, data []byte) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	for client := range h.clients {
		if client == sender {
			continue
		}

		if client.IsRXEnabled(data[1]) {
			select {
			case client.send <- data:
			default:
				select {
				case h.unregister <- client:
				default:
					go h.unregisterAsync(client)
				}
			}
		}
	}
}

// BroadcastRaw sends raw bytes to all connected clients. After Run has
// returned nothing drains the queue, so the message is dropped instead of
// blocking the caller.
func (h *Hub) BroadcastRaw(data []byte) {
	select {
	case <-h.done:
		return
	default:
	}

	select {
	case h.broadcast <- data:
	case <-h.done:
	}
}

// ClientCount returns the number of connected clients.
func (h *Hub) ClientCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()

	return len(h.clients)
}

// Register queues a client for registration.
func (h *Hub) Register(client *Client) {
	select {
	case h.register <- client:
	case <-h.done:
	}
}

// Unregister queues a client for removal.
func (h *Hub) Unregister(client *Client) {
	select {
	case h.unregister <- client:
	case <-h.done:
	}
}

// unregisterAsync queues a removal from a goroutine when the queue is full. It
// gives up once Run has returned, so it cannot leak.
func (h *Hub) unregisterAsync(c *Client) {
	select {
	case h.unregister <- c:
	case <-h.done:
	}
}

// HandleMessage dispatches a message from a client to the configured handler.
func (h *Hub) HandleMessage(client *Client, data []byte) {
	if h.handler != nil {
		h.handler(client, data)
	}
}
