package control_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/openmanet/openmanetd/internal/comms/control"
)

func TestIdleSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		events := control.NewIdleSource().Events(ctx)

		// An hour of fake time: nothing is ever sent and the channel stays open.
		select {
		case ev, ok := <-events:
			t.Fatalf("idle source delivered %v (open=%t) while its context was live", ev, ok)
		case <-time.After(time.Hour):
		}

		cancel()
		synctest.Wait()

		select {
		case ev, ok := <-events:
			assert.False(t, ok, "idle source sent %v instead of closing", ev)
		default:
			t.Fatal("channel not closed after the context was canceled")
		}
	})
}
