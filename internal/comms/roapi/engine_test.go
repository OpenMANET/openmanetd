package roapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openmanet/openmanetd/internal/comms/roapi"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ended reports whether Done is closed, once every goroutine is idle.
func ended(s *roapi.Session) bool {
	synctest.Wait()

	select {
	case <-s.Done():
		return true
	default:
		return false
	}
}

func snapshot(e *roapi.Engine) roapi.Snapshot {
	var s roapi.Snapshot

	e.Snapshot(&s)

	return s
}

func TestConnect_OneDeviceAtATime(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, _ *fakeNode) {
		first := open(t, e)

		_, err := e.Connect(roapi.Device{Name: "other"})

		var inUse *roapi.InUseError

		require.ErrorAs(t, err, &inUse)
		assert.Equal(t, "dev", inUse.Name)
		assert.EqualError(t, err, "in use by dev")

		// Nothing waits for the engine here: Close alone frees the slot.
		first.Close()

		third, err := e.Connect(devDevice())
		require.NoError(t, err)
		assert.NotSame(t, first, third)

		got := snapshot(e)
		assert.EqualValues(t, 2, got.Sessions)
		assert.EqualValues(t, 1, got.SessionsRefused)
	})
}

func TestConnect_Concurrent(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, _ *fakeNode) {
		const devices = 20

		var (
			wg       sync.WaitGroup
			accepted atomic.Int32
		)

		for range devices {
			wg.Go(func() {
				if _, err := e.Connect(devDevice()); err == nil {
					accepted.Add(1)
				}
			})
		}

		wg.Wait()

		assert.EqualValues(t, 1, accepted.Load())
		assert.EqualValues(t, devices-1, snapshot(e).SessionsRefused)
	})
}

func TestConnect_AfterStop(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		n.stop()

		s, err := e.Connect(devDevice())
		require.ErrorIs(t, err, roapi.ErrStopped)
		assert.Nil(t, s)
		assert.Equal(t, roapi.Status{}, e.Status())
		assert.Equal(t, roapi.Snapshot{Enabled: true}, snapshot(e))
	})
}

func TestConnect_BeforeRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode()
		e := roapi.New(n.deps())

		s := open(t, e)
		require.NoError(t, s.Deliver(t.Context(), roapi.DeviceMessage{Kind: roapi.KindHeartbeat}))
		assert.True(t, e.Status().Connected)
		assert.Empty(t, n.connectedCalls())

		n.start(t, e)
		assert.False(t, ended(s))
		assert.Equal(t, []bool{true}, n.connectedCalls())
	})
}

func TestRun_ContextAlreadyCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode()
		e := roapi.New(n.deps())
		s := open(t, e)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		e.Run(ctx)

		assert.True(t, ended(s))
		require.ErrorIs(t, s.Err(), roapi.ErrStopped)
		assert.Empty(t, n.connectedCalls(), "the session was never served")

		_, err := e.Connect(devDevice())
		assert.ErrorIs(t, err, roapi.ErrStopped)
	})
}

// Stop is for an engine that never ran, but it does no harm to one that does.
func TestStop(t *testing.T) {
	refuses := func(t *testing.T, e *roapi.Engine) {
		t.Helper()

		_, err := e.Connect(devDevice())
		require.ErrorIs(t, err, roapi.ErrStopped)
		assert.False(t, e.Status().Connected)
	}

	t.Run("without Run", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			n := newFakeNode()
			e := roapi.New(n.deps())
			s := open(t, e)

			e.Stop()
			assert.True(t, ended(s))
			require.ErrorIs(t, s.Err(), roapi.ErrStopped)
			assert.Empty(t, n.connectedCalls(), "the session was never served")
			refuses(t, e)

			e.Stop()
			refuses(t, e)
		})
	})

	t.Run("during Run", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			d := dial(t, e)
			d.talkStart(1)
			d.audio(1, 5)
			require.True(t, n.deviceTransmits())

			e.Stop()
			assert.True(t, ended(d.session))
			require.ErrorIs(t, d.session.Err(), roapi.ErrStopped)
			assert.False(t, n.deviceTransmits())
			assert.Equal(t, []bool{true, false}, n.connectedCalls())
			refuses(t, e)
		})
	})

	t.Run("after Run", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			s := open(t, e)
			s.Close()

			reason := s.Err()

			n.stop()
			e.Stop()
			assert.Equal(t, reason, s.Err(), "the first reason stays")
			refuses(t, e)
		})
	})
}

func TestConnected_Hook(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		waiting, err := e.Connect(devDevice())
		require.NoError(t, err)
		time.Sleep(time.Second)
		waiting.Close()
		synctest.Wait()
		assert.Empty(t, n.connectedCalls(), "a session that never activates calls neither")

		n.slowConnected(time.Second)

		d := dial(t, e)

		time.Sleep(900 * time.Millisecond)
		assert.Equal(t, []bool{true}, n.connectedCalls())
		assert.Zero(t, n.framesAsked(), "no source is read before Connected(true) has returned")

		time.Sleep(200 * time.Millisecond)
		assert.Positive(t, n.framesAsked())

		n.slowConnected(0)
		d.idle(time.Second)
		d.session.Activate() // again: no second call
		synctest.Wait()
		assert.Equal(t, []bool{true}, n.connectedCalls())

		d.session.Close()
		d.session.Close()
		synctest.Wait()
		assert.Equal(t, []bool{true, false}, n.connectedCalls())

		n.stop()
		assert.Equal(t, []bool{true, false}, n.connectedCalls())
	})
}

// TestConnected_QuickReconnect: the slot is free before the engine cleaned up,
// and the engine still finishes the old session before it starts on the new one.
func TestConnected_QuickReconnect(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		n.slowConnected(time.Second)

		first := open(t, e)

		synctest.Wait() // the engine is now busy inside Connected(true)
		first.Close()

		second := open(t, e)

		assert.Equal(t, []bool{true}, n.connectedCalls())

		time.Sleep(5 * time.Second)
		assert.Equal(t, []bool{true, false, true}, n.connectedCalls())
		assert.False(t, ended(second))
	})
}

// TestActivate_DiscardsSources: sound from before the device was there must not
// reach it. The rig also fails any test in which a source is read without this.
func TestActivate_DiscardsSources(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		sources := append([]*fakeSource{n.headset}, n.mesh...)
		for _, s := range sources {
			s.say(roapi.FrameVoice, 3)
		}

		time.Sleep(10 * time.Second)

		for _, s := range sources {
			assert.Zero(t, s.discards(), "an idle engine leaves the sources alone")
		}

		open(t, e)
		synctest.Wait()

		for _, s := range sources {
			assert.Equal(t, 1, s.discards())
			assert.Zero(t, s.waiting())
		}
	})
}

func TestActivate_WithoutHeadset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newFakeNode()
		deps := n.deps()
		deps.Headset = nil
		deps.Speaker = nil
		e := roapi.New(deps)
		n.start(t, e)

		d := dial(t, e)
		d.idle(time.Second)
		assert.Equal(t, []bool{true}, n.connectedCalls())
	})
}

func TestActivate_NoTalkBeforeIt(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		s, err := e.Connect(devDevice())
		require.NoError(t, err)

		d := &fakeDevice{t: t, session: s}
		d.talkStart(1)
		d.burst(1, 3, roapi.FrameBytes)
		synctest.Wait()

		assert.False(t, n.deviceTransmits())
		assert.Zero(t, n.sentFrames())
		assert.Zero(t, n.speakerFrames())
		assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)
	})
}

func TestSession_StopEndsIt(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		s := open(t, e)

		time.Sleep(6 * time.Second) // long enough for one heartbeat, which nobody reads
		assert.False(t, ended(s))
		require.NoError(t, s.Err())

		n.stop()
		assert.True(t, ended(s))
		assert.Equal(t, []bool{true, false}, n.connectedCalls())

		m, err := s.Next(t.Context())
		require.NoError(t, err, "what was queued comes first")
		assert.Equal(t, roapi.KindHeartbeat, m.Kind)
		m.Release()

		_, err = s.Next(t.Context())
		require.ErrorIs(t, err, roapi.ErrStopped)
		assert.ErrorIs(t, s.Err(), roapi.ErrStopped)
		assert.ErrorIs(t, s.Deliver(t.Context(), roapi.DeviceMessage{Kind: roapi.KindHeartbeat}), roapi.ErrStopped)
	})
}

func TestSession_StopEndsOneThatWasNotActivated(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		s, err := e.Connect(devDevice())
		require.NoError(t, err)

		n.stop()
		assert.True(t, ended(s))
		require.ErrorIs(t, s.Err(), roapi.ErrStopped)
		assert.Empty(t, n.connectedCalls())
	})
}

func TestSession_Close(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		s := open(t, e)
		s.Close()
		assert.True(t, ended(s))

		reason := s.Err()
		require.Error(t, reason)

		_, err := s.Next(t.Context())
		require.ErrorIs(t, err, reason)
		require.ErrorIs(t, s.Deliver(t.Context(), roapi.DeviceMessage{}), reason)

		s.Close()
		s.Activate()
		n.stop()
		assert.Equal(t, reason, s.Err(), "the first reason stays")
	})
}

func TestSession_CloseWith(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, _ *fakeNode) {
		reason := errors.New("the stream broke")

		s := open(t, e)
		s.CloseWith(reason)
		assert.True(t, ended(s))
		assert.Equal(t, reason, s.Err())

		s.CloseWith(errors.New("too late"))
		s.Close()
		assert.Equal(t, reason, s.Err(), "the first reason stays")

		open(t, e) // the slot is free
	})
}

// TestSession_Log checks that a session makes one line when it opens and one when it ends,
// and that each says who the device is.
func TestSession_Log(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer

		n := newFakeNode()
		deps := n.deps()
		deps.Log = zerolog.New(&log)
		e := roapi.New(deps)
		n.start(t, e)

		// One that is never activated, for example because it asked for a talk group that
		// does not exist, was not connected as far as the log is concerned.
		s, err := e.Connect(roapi.Device{Name: "refused"})
		require.NoError(t, err)
		s.Close()
		synctest.Wait()
		assert.Empty(t, log.String())

		s, err = e.Connect(roapi.Device{Name: "gateway", Version: "1.2.3", Address: "10.0.0.7:4000"})
		require.NoError(t, err)
		s.Activate()
		synctest.Wait()
		s.CloseWith(errors.New("the stream broke"))
		synctest.Wait()

		const who = `"device":"gateway","version":"1.2.3","address":"10.0.0.7:4000",`

		assert.Equal(t, `{"level":"info",`+who+`"message":"roapi: device connected"}`+"\n"+
			`{"level":"info",`+who+`"reason":"the stream broke","message":"roapi: device left"}`+"\n", log.String())
	})
}

func TestSession_SilentDevice(t *testing.T) {
	const almost, past = 14900 * time.Millisecond, 200 * time.Millisecond

	t.Run("nothing at all", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			d := dial(t, e)

			time.Sleep(almost)
			assert.False(t, ended(d.session))

			time.Sleep(past)
			assert.True(t, ended(d.session))
			require.ErrorIs(t, d.session.Err(), roapi.ErrDeviceSilent)
			assert.Equal(t, []bool{true, false}, n.connectedCalls())
			assert.False(t, e.Status().Connected)

			dial(t, e) // the slot is free again
		})
	})

	t.Run("a heartbeat restarts the wait", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, _ *fakeNode) {
			d := dial(t, e)

			time.Sleep(11 * time.Second)
			d.heartbeat() // answers the node's, so that the silence is what ends the session

			time.Sleep(almost)
			assert.False(t, ended(d.session))

			time.Sleep(past)
			assert.True(t, ended(d.session))
			assert.ErrorIs(t, d.session.Err(), roapi.ErrDeviceSilent)
		})
	})

	t.Run("a session that was never activated", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			s, err := e.Connect(devDevice())
			require.NoError(t, err)

			time.Sleep(almost)
			assert.False(t, ended(s))

			time.Sleep(past)
			assert.True(t, ended(s))
			require.ErrorIs(t, s.Err(), roapi.ErrDeviceSilent)
			assert.Empty(t, n.connectedCalls())
		})
	})

	t.Run("the next session has its own 15 s", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, _ *fakeNode) {
			first := open(t, e)

			time.Sleep(10 * time.Second)
			first.Close()

			second := open(t, e)

			time.Sleep(almost)
			assert.False(t, ended(second))

			time.Sleep(past)
			assert.True(t, ended(second))
		})
	})
}

// TestSession_SilenceOfTheOldSession: the 15 s of a session that was closed run
// out while the engine is busy. The device that took its place must not pay for it.
// The engine then finds the timer and the change of session at the same time and
// may look at either first, hence the rounds.
func TestSession_SilenceOfTheOldSession(t *testing.T) {
	for range 20 {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			n.slowConnected(16 * time.Second)

			first := open(t, e)

			synctest.Wait() // the engine is now busy inside Connected(true)
			n.slowConnected(0)
			first.Close()

			second := open(t, e)

			time.Sleep(17 * time.Second)
			assert.False(t, ended(second))
			assert.Equal(t, []bool{true, false, true}, n.connectedCalls())
		})
	}
}

// TestSession_StallIsNotSilence: the engine is busy for more than 15 s while the
// device keeps sending. Afterwards the timer and the messages are ready at the same
// time and the engine may look at either first, hence the rounds.
func TestSession_StallIsNotSilence(t *testing.T) {
	for range 20 {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			n.slowConnected(16 * time.Second)

			d := dial(t, e)
			d.idle(17 * time.Second)

			assert.False(t, ended(d.session))
			assert.Equal(t, []bool{true}, n.connectedCalls())
		})
	}
}

// TestSession_AnyMessageKeepsItAlive: each kind of message restarts the 15 s. The device
// answers no heartbeat, because the answer would keep the session alive by itself, so the
// session ends after 20 s in any case.
func TestSession_AnyMessageKeepsItAlive(t *testing.T) {
	sends := map[string]func(d *fakeDevice){
		"heartbeat":    func(d *fakeDevice) { d.answer(0) },
		"talk start":   func(d *fakeDevice) { d.talkStart(1) },
		"audio":        func(d *fakeDevice) { d.audio(1, 1) },
		"bad audio":    func(d *fakeDevice) { d.burst(1, 1, 3) },
		"talk end":     func(d *fakeDevice) { d.talkEnd(1) },
		"no kind":      func(d *fakeDevice) { d.deliver(roapi.DeviceMessage{TalkID: 1}) },
		"unknown kind": func(d *fakeDevice) { d.deliver(roapi.DeviceMessage{Kind: 200, TalkID: 1}) },
	}

	for name, send := range sends {
		t.Run(name, func(t *testing.T) {
			runEngine(t, func(t *testing.T, e *roapi.Engine, _ *fakeNode) {
				d := dial(t, e)

				time.Sleep(14 * time.Second)

				d.answered = d.newestBeat() // or audio would answer it
				send(d)

				time.Sleep(5900 * time.Millisecond)
				assert.False(t, ended(d.session))
			})
		})
	}
}

func TestSession_NodeHeartbeat(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, _ *fakeNode) {
		d := dial(t, e)

		time.Sleep(4900 * time.Millisecond)
		assert.Empty(t, d.take())

		time.Sleep(200 * time.Millisecond) // 5.1 s
		assert.Equal(t, []roapi.NodeMessage{{Kind: roapi.KindHeartbeat, HeartbeatID: 1}}, d.take())

		time.Sleep(4800 * time.Millisecond) // 9.9 s
		assert.Empty(t, d.take())

		time.Sleep(200 * time.Millisecond) // 10.1 s
		assert.Equal(t, []roapi.NodeMessage{{Kind: roapi.KindHeartbeat, HeartbeatID: 2}}, d.take())
	})
}

// TestSession_UnansweredHeartbeat: the node's heartbeats leave 5, 10, 15 s after the start
// and so on. The device sends its own all the time, so it is not silent, and it reads
// everything, so nothing waits for it. Only its answers count.
func TestSession_UnansweredHeartbeat(t *testing.T) {
	const beat, limit, moment = 5 * time.Second, 15 * time.Second, time.Nanosecond

	// endsAfter lets the device owe its answers from now on, and says that the session ends
	// after exactly that time.
	endsAfter := func(t *testing.T, d *fakeDevice, left time.Duration) {
		t.Helper()

		d.owe(left - moment)
		require.False(t, ended(d.session), "too early")

		time.Sleep(moment)
		require.True(t, ended(d.session), "too late")
		require.ErrorIs(t, d.session.Err(), roapi.ErrHeartbeatUnanswered)
	}

	run := func(name string, fn func(t *testing.T, e *roapi.Engine, n *fakeNode, d *fakeDevice)) {
		t.Run(name, func(t *testing.T) {
			runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) { fn(t, e, n, dial(t, e)) })
		})
	}

	run("no answer", func(t *testing.T, e *roapi.Engine, n *fakeNode, d *fakeDevice) {
		endsAfter(t, d, beat+limit)
		assert.Equal(t, []bool{true, false}, n.connectedCalls())

		dial(t, e) // the slot is free again
	})

	run("an answer just in time", func(t *testing.T, _ *roapi.Engine, _ *fakeNode, d *fakeDevice) {
		d.owe(beat + limit - moment)
		d.answer(1)
		endsAfter(t, d, beat+moment) // 15 s after the second heartbeat
	})

	run("an answer covers the earlier ones", func(t *testing.T, _ *roapi.Engine, _ *fakeNode, d *fakeDevice) {
		d.owe(3*beat + time.Second)
		d.answer(3)
		endsAfter(t, d, beat+limit-time.Second) // 15 s after the fourth, at 20 s
	})

	run("an answer does not cover the later ones", func(t *testing.T, _ *roapi.Engine, _ *fakeNode, d *fakeDevice) {
		d.owe(3*beat + time.Second)
		d.answer(2)
		d.answer(1) // again, and out of order
		endsAfter(t, d, limit-time.Second)
	})

	run("an id that the node has not sent", func(t *testing.T, _ *roapi.Engine, _ *fakeNode, d *fakeDevice) {
		d.owe(3*beat + time.Second)
		d.answer(4)
		d.answer(1 << 31)
		endsAfter(t, d, beat-time.Second)
	})

	// The device keeps its session with these alone, as with any other message.
	run("an unknown id is a message", func(t *testing.T, _ *roapi.Engine, _ *fakeNode, d *fakeDevice) {
		time.Sleep(limit - moment)
		d.answer(9)
		time.Sleep(beat)
		assert.False(t, ended(d.session))
	})

	run("the next session", func(t *testing.T, e *roapi.Engine, _ *fakeNode, d *fakeDevice) {
		d.owe(3 * beat)
		d.session.Close()

		next := dial(t, e)

		time.Sleep(beat)
		assert.Equal(t, []roapi.NodeMessage{{Kind: roapi.KindHeartbeat, HeartbeatID: 1}}, next.take())
		endsAfter(t, next, limit)
	})

	// A device that has stopped reading in a talk must still get the end of it.
	// Ending the talk takes a moment here. If the session ended first, the device would be
	// gone by the time the end of the talk is queued.
	run("while the node talks", func(t *testing.T, _ *roapi.Engine, n *fakeNode, d *fakeDevice) {
		began := time.Now()

		d.owe(beat + time.Second)
		n.mesh[0].say(roapi.FrameVoice, 20*50)
		d.owe(limit - time.Second - moment)
		require.False(t, ended(d.session), "too early")

		n.mesh[0].stall(time.Millisecond)
		<-d.finished
		assert.Equal(t, beat+limit+time.Millisecond, time.Since(began), "at once, and not after the talk")
		require.ErrorIs(t, d.session.Err(), roapi.ErrHeartbeatUnanswered)

		got := d.heard()
		assert.Equal(t, "end 1", got[len(got)-1], "the talk ends before the session")
	})

	run("while the device talks", func(t *testing.T, e *roapi.Engine, n *fakeNode, d *fakeDevice) {
		talk := func(total time.Duration) {
			for range total / tick {
				d.frame(1, roapi.FrameBytes)
				time.Sleep(tick)
			}
		}

		d.owe(beat + limit - 2*time.Second)
		d.talkStart(1)
		talk(2*time.Second - tick)
		d.frame(1, roapi.FrameBytes)
		time.Sleep(tick - moment)
		require.False(t, ended(d.session), "too early")
		require.True(t, n.deviceTransmits())

		time.Sleep(moment)
		require.True(t, ended(d.session), "too late")
		require.ErrorIs(t, d.session.Err(), roapi.ErrHeartbeatUnanswered)
		assert.False(t, n.deviceTransmits())
		assert.Equal(t, each(1), n.talkTotals())
		assert.Equal(t, roapi.TalkerNobody, e.Status().Talker)
	})
}

// TestSession_StallIsNoMissingAnswer: the engine is busy for more than 15 s. Afterwards the
// ticker and the messages are ready at the same time and the engine may look at either
// first, hence the rounds.
func TestSession_StallIsNoMissingAnswer(t *testing.T) {
	// The answer came in good time. The engine must hear it before it judges.
	for name, stall := range map[string]func(d *fakeDevice, n *fakeNode){
		"the answer waits while the node's voice is read": func(_ *fakeDevice, n *fakeNode) {
			n.mesh[0].stall(16 * time.Second)
		},
		"the answer waits while the device's voice is sent": func(d *fakeDevice, n *fakeNode) {
			n.stallSend(16 * time.Second)
			d.talkStart(1)
			d.frame(1, roapi.FrameBytes)
		},
		// The engine hears 16 at once.
		"the answer waits behind many messages": func(d *fakeDevice, n *fakeNode) {
			n.stallSend(16 * time.Second)
			d.talkStart(1)
			d.frame(1, roapi.FrameBytes)

			for range 40 {
				go func() { _ = d.session.Deliver(context.Background(), roapi.DeviceMessage{Kind: roapi.KindHeartbeat}) }()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			for range 20 {
				runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
					d := dial(t, e)
					d.owe(5 * time.Second)
					synctest.Wait()
					time.Sleep(20 * time.Millisecond) // at the moment of a tick
					stall(d, n)

					time.Sleep(time.Second)
					d.idle(16 * time.Second)

					assert.False(t, ended(d.session))
				})
			}
		})
	}

	// The answer comes 10 ms before the 15 s are over, and a shorter stall hides it until
	// after that. The engine must hear what waits before it judges, and not judge by a time
	// up to which it has not heard.
	for name, stall := range map[string]func(d *fakeDevice, n *fakeNode){
		"just in time, while the node's voice is read": func(_ *fakeDevice, n *fakeNode) {
			n.mesh[0].stall(100 * time.Millisecond)
			time.Sleep(40 * time.Millisecond)
		},
		"just in time, while the device's voice is sent": func(d *fakeDevice, n *fakeNode) {
			n.mesh[0].stall(25 * time.Millisecond) // so that the audio waits when a tick is due
			n.stallSend(100 * time.Millisecond)
			time.Sleep(20 * time.Millisecond)
			d.talkStart(1)
			d.frame(1, roapi.FrameBytes)
			time.Sleep(20 * time.Millisecond)
		},
	} {
		t.Run(name, func(t *testing.T) {
			for range 20 {
				runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
					d := dial(t, e)
					d.owe(19950 * time.Millisecond)
					stall(d, n)
					d.answer(3)

					d.idle(time.Second)
					assert.False(t, ended(d.session))
				})
			}
		})
	}

	// The tick that is stalled queues a heartbeat at its end. Its 15 s begin only then.
	t.Run("the heartbeat comes late", func(t *testing.T) {
		for range 20 {
			runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
				d := dial(t, e).between()

				n.mesh[0].stall(16 * time.Second)
				d.owe(17 * time.Second)
				assert.False(t, ended(d.session))

				beats := d.take()
				require.NotEmpty(t, beats)
				assert.EqualValues(t, 1, beats[0].HeartbeatID)
			})
		}
	})
}

// TestSession_UnansweredOnASlowBoard: every tick is late, because its five frames take
// 200 ms. It counts as 100 ms of waiting, so the 15 s become 30 s. A device that does not
// answer still goes, and one that answers late has more time and not less.
func TestSession_UnansweredOnASlowBoard(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
		n.mesh[0].slowDown(40 * time.Millisecond)

		d := dial(t, e)
		d.owe(34900 * time.Millisecond) // the first heartbeat leaves after 5 s, up to one tick late
		assert.False(t, ended(d.session), "too early")

		time.Sleep(600 * time.Millisecond)
		assert.True(t, ended(d.session), "too late")
		assert.ErrorIs(t, d.session.Err(), roapi.ErrHeartbeatUnanswered)
	})
}

// TestSession_HeartbeatWaitsForActivate: Ready must be the first message, and the
// 5 s count from it.
func TestSession_HeartbeatWaitsForActivate(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, _ *fakeNode) {
		s, err := e.Connect(devDevice())
		require.NoError(t, err)

		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()

		_, err = s.Next(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, s.Err(), "a reader that gives up does not end the session")

		s.Activate()

		activated := time.Now()

		m, err := s.Next(t.Context())
		require.NoError(t, err)
		assert.Equal(t, roapi.KindHeartbeat, m.Kind)
		assert.InDelta(t, 5, time.Since(activated).Seconds(), 0.1)
	})
}

// TestKind_ZeroIsNoMessage: a message whose kind was never set must not be taken
// for a request to transmit.
func TestKind_ZeroIsNoMessage(t *testing.T) {
	assert.NotContains(t, []roapi.Kind{
		roapi.KindTalkStart, roapi.KindAudio, roapi.KindTalkEnd,
		roapi.KindHeartbeat, roapi.KindTalkResult, roapi.KindTalkStopped,
	}, roapi.DeviceMessage{}.Kind)
}

// TestSession_EndedFromAllSides is for the race detector: Close, the end of the
// engine, two Deliver callers and Next all meet at the end of a session, often in
// the middle of a talk, while someone asks for the status. In one session nobody
// calls Next, and the engine ends it as stalled at the moment of Close. A caller that
// does not return fails the test, because nothing else would wake it.
func TestSession_EndedFromAllSides(t *testing.T) {
	const rounds, sessions, unread = 200, 5, 2

	stalledFirst := 0

	for round := range rounds {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			var wg sync.WaitGroup

			for i := range sessions {
				s := open(t, e)

				if i%2 == 0 {
					synctest.Wait() // half of the sessions are being served when they end
				}

				if i == unread {
					fillQueue(t, s, n)
				}

				wg.Go(func() { askUntilTheEnd(s, e) })

				if i == unread {
					stallAgainstClose(t, s, n, &wg, round%2 == 0)
				} else {
					for id := range uint32(2) {
						wg.Go(func() { talkUntilTheEnd(s, id+1) })
					}

					wg.Go(func() { readUntilTheEnd(s) })
					wg.Go(s.Close)
				}

				if i == sessions-1 {
					wg.Go(n.stop)
				}

				<-s.Done()

				if i == unread && errors.Is(s.Err(), roapi.ErrDeviceStalled) {
					stalledFirst++
				}
			}

			wg.Wait()

			calls := n.connectedCalls()
			require.NotEmpty(t, calls)

			for i, on := range calls {
				assert.Equal(t, i%2 == 0, on, "Connected alternates, beginning with true")
			}

			assert.False(t, calls[len(calls)-1])
			assert.Equal(t, each(n.talkTotals().claimed), n.talkTotals())
		})
	}

	// Otherwise the two ends did not race, and the rounds above showed less than they should.
	assert.Greater(t, stalledFirst, rounds/10, "the stall came first")
	assert.Less(t, stalledFirst, rounds-rounds/10, "Close came first")
}

// talkUntilTheEnd sends short talks without a pause until the session has ended.
func talkUntilTheEnd(s *roapi.Session, id uint32) {
	for {
		for _, m := range []roapi.DeviceMessage{
			{Kind: roapi.KindTalkStart, TalkID: id},
			{Kind: roapi.KindAudio, TalkID: id, PCM: make([]byte, roapi.FrameBytes)},
			{Kind: roapi.KindTalkEnd, TalkID: id},
		} {
			if s.Deliver(context.Background(), m) != nil {
				return
			}
		}
	}
}

// mostControls is how many messages other than audio may wait for a device that does
// not read them.
const mostControls = 64

// fillQueue makes the engine queue as many answers as may wait. It leaves the mesh
// busy, so that every TalkStart is refused.
func fillQueue(t *testing.T, s *roapi.Session, n *fakeNode) {
	t.Helper()

	n.setBusy(true)

	d := &fakeDevice{t: t, session: s}
	for id := range uint32(mostControls) {
		d.talkStart(id + 1)
	}

	synctest.Wait()
	require.NoError(t, s.Err(), "%d may wait", mostControls)
}

// stallAgainstClose makes the engine end s, whose queue is full, as stalled while
// another goroutine closes it. For one TalkStart more, the engine asks whether the
// mesh is busy and then queues the answer that no longer fits. The question is what
// lets Close go, so the two meet in every round.
//
// Close gets a head start in some of them. On a single CPU it would otherwise always
// come second.
func stallAgainstClose(t *testing.T, s *roapi.Session, n *fakeNode, wg *sync.WaitGroup, headStart bool) {
	t.Helper()

	closing := make(chan struct{})

	n.whenAskedBusy(func() {
		n.setBusy(false) // for the sessions after this one
		close(closing)

		if headStart {
			runtime.Gosched()
		}
	})

	wg.Go(func() {
		<-closing
		s.Close()
	})

	(&fakeDevice{t: t, session: s}).talkStart(mostControls + 1)
}

func readUntilTheEnd(s *roapi.Session) {
	for {
		m, err := s.Next(context.Background())
		if err != nil {
			return
		}

		m.Release()
	}
}

func askUntilTheEnd(s *roapi.Session, e *roapi.Engine) {
	for s.Err() == nil {
		_ = e.Status()
		_ = snapshot(e)

		runtime.Gosched() // nothing here ever waits, which would starve the others on a single CPU
	}
}

// TestSession_StalledReader: the device is alive, but it does not take its messages. The
// 15 s count from the last one that it took, or from the first that had to wait if
// nothing waited then.
func TestSession_StalledReader(t *testing.T) {
	const almost, past = 14900 * time.Millisecond, 200 * time.Millisecond

	// takeOne takes a single message, and returns the id if it is a heartbeat.
	takeOne := func(t *testing.T, d *fakeDevice) (heartbeat uint32) {
		t.Helper()

		m, err := d.session.Next(t.Context())
		require.NoError(t, err)
		m.Release()

		return m.HeartbeatID
	}

	t.Run("it takes nothing", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			d := &fakeDevice{t: t, session: open(t, e)}

			d.idle(5*time.Second + almost) // the first heartbeat waits from 5 s on
			assert.False(t, ended(d.session))

			time.Sleep(past)
			assert.True(t, ended(d.session))
			require.ErrorIs(t, d.session.Err(), roapi.ErrDeviceStalled)
			assert.Equal(t, []bool{true, false}, n.connectedCalls())

			for range 3 {
				takeOne(t, d) // what waited is still there
			}

			_, err := d.session.Next(t.Context())
			require.ErrorIs(t, err, roapi.ErrDeviceStalled)

			dial(t, e) // the slot is free again
		})
	})

	// The longest it can take: nothing goes out until the next heartbeat.
	t.Run("it took everything before", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, _ *fakeNode) {
			d := &fakeDevice{t: t, session: open(t, e)}
			d.idle(5100 * time.Millisecond)
			d.answer(takeOne(t, d))

			d.idle(4900*time.Millisecond + almost)
			assert.False(t, ended(d.session))

			time.Sleep(past)
			assert.ErrorIs(t, d.session.Err(), roapi.ErrDeviceStalled)
		})
	})

	// The shortest: the next message waits already. Most are answers to requests to talk. An
	// honest device could not answer the heartbeats yet, which wait as well. This one does, or
	// the session would end for that reason.
	t.Run("it takes a message now and then", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			n.setBusy(true)

			began := time.Now()
			d := &fakeDevice{t: t, session: open(t, e)}
			ask := func(total time.Duration) {
				for i := range total / (100 * time.Millisecond) {
					if i%20 == 0 {
						d.talkStart(1)
						d.answer(uint32(time.Since(began) / (5 * time.Second)))
					}

					time.Sleep(100 * time.Millisecond)
				}
			}

			for range 5 {
				ask(14 * time.Second)
				require.False(t, ended(d.session), "slow, but not gone")
				takeOne(t, d)
			}

			ask(almost)
			assert.False(t, ended(d.session))

			time.Sleep(past)
			assert.ErrorIs(t, d.session.Err(), roapi.ErrDeviceStalled)
		})
	})

	// New audio pushes the oldest out, which does not mean that the device took it.
	t.Run("in a talk", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			d := unread(t, e).between()

			d.live(almost, n.mesh[0])
			assert.False(t, ended(d.session))

			d.live(past, n.mesh[0])
			require.ErrorIs(t, d.session.Err(), roapi.ErrDeviceStalled)

			d.read()
			<-d.finished

			got := d.heard()
			assert.Equal(t, "end 1", got[len(got)-1], "the talk ends before the session")
		})
	})

	t.Run("too many wait at once", func(t *testing.T) {
		runEngine(t, func(t *testing.T, e *roapi.Engine, n *fakeNode) {
			d := &fakeDevice{t: t, session: open(t, e)}
			fillQueue(t, d.session, n)

			d.talkStart(mostControls + 1)
			synctest.Wait()
			assert.ErrorIs(t, d.session.Err(), roapi.ErrDeviceStalled)
		})
	})
}

// TestSession_DeliverPushesBack: without an engine to read them, 16 messages fit
// and the next one waits.
func TestSession_DeliverPushesBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := roapi.New(newFakeNode().deps())
		d := &fakeDevice{t: t, session: open(t, e)}

		d.burst(1, 16, roapi.FrameBytes)

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		err := d.session.Deliver(ctx, roapi.DeviceMessage{Kind: roapi.KindHeartbeat})
		require.ErrorIs(t, err, context.DeadlineExceeded)

		waiting := make(chan error, 1)

		go func() {
			waiting <- d.session.Deliver(context.Background(), roapi.DeviceMessage{Kind: roapi.KindHeartbeat})
		}()

		synctest.Wait()
		assert.Empty(t, waiting)

		d.session.Close()
		assert.ErrorIs(t, <-waiting, d.session.Err(), "the end of the session frees a waiting Deliver")
	})
}

func TestStatus(t *testing.T) {
	runEngine(t, func(t *testing.T, e *roapi.Engine, _ *fakeNode) {
		assert.Equal(t, roapi.Status{}, e.Status())
		assert.Equal(t, maxTalk, e.MaxTalk())

		d := dial(t, e)
		d.idle(90 * time.Second)

		assert.Equal(t, roapi.Status{
			Device:       roapi.Device{Name: "dev", Version: "1.2.3", Address: "192.0.2.7:40001"},
			ConnectedFor: 90 * time.Second,
			Talker:       roapi.TalkerNobody,
			Connected:    true,
		}, e.Status())
		assert.True(t, snapshot(e).Connected)

		d.session.Close()
		assert.Equal(t, roapi.Status{}, e.Status())
		assert.False(t, snapshot(e).Connected)
	})
}

func TestSnapshot_ZeroAlloc(t *testing.T) {
	e := roapi.New(newFakeNode().deps())
	open(t, e)

	var dst roapi.Snapshot

	assert.Zero(t, testing.AllocsPerRun(100, func() { e.Snapshot(&dst) }))
	assert.True(t, dst.Connected)
}

func TestSnapshot_NilSafe(t *testing.T) {
	roapi.New(newFakeNode().deps()).Snapshot(nil)

	var e *roapi.Engine

	e.Snapshot(nil)

	// A reused destination must not keep the values of an engine that is gone.
	dst := roapi.Snapshot{Enabled: true, Sessions: 3}
	e.Snapshot(&dst)
	assert.Equal(t, roapi.Snapshot{}, dst)
}

func TestSnapshot_JSONFields(t *testing.T) {
	raw, err := json.Marshal(roapi.Snapshot{})
	require.NoError(t, err)

	var fields map[string]any

	require.NoError(t, json.Unmarshal(raw, &fields))

	got := make([]string, 0, len(fields))
	for name := range fields {
		got = append(got, name)
	}

	assert.ElementsMatch(t, []string{
		"enabled", "connected", "headset_on", "sessions", "sessions_refused", "device_talks", "mesh_talks", "headset_talks",
		"refused_busy", "refused_time_limit", "refused_not_permitted", "frames_from_device", "frames_to_device",
		"dropped_not_granted", "dropped_rate", "dropped_size", "dropped_queue_full", "dropped_headset",
		"encode_errors", "time_limits",
	}, got)
}
