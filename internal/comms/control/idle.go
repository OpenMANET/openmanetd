package control

import "context"

// idleSource is the EventSource of a node with no PTT button: it never sends an
// event.
type idleSource struct{}

// NewIdleSource returns an EventSource that never sends an event. Its channel
// closes when the context passed to Events ends.
func NewIdleSource() EventSource { return idleSource{} }

// Events implements EventSource.
func (idleSource) Events(ctx context.Context) <-chan PTTEvent {
	ch := make(chan PTTEvent)

	context.AfterFunc(ctx, func() { close(ch) })

	return ch
}
