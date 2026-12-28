// Package roapi is the engine behind Radio over API: one external radio device
// at a time exchanges voice with the mesh and with the headset at the node.
//
// The sessions, the talk rules, the limits and the counters belong here. RPCs, Opus,
// multicast and sound cards do not: the parent comms package supplies what the
// engine needs of them through Deps, and this package never imports it, which keeps
// the dependency one-way.
//
// One goroutine, Engine.Run, owns all talk state and is the only caller of every
// function in Deps, of every Source and of the Speaker. None of them therefore
// needs to expect a second caller, and no talk rule needs a lock.
package roapi

import (
	"errors"
	"time"

	"github.com/openmanet/openmanetd/internal/comms/audiopool"
	"github.com/rs/zerolog"
)

const (
	// FrameSamples is the number of samples in one 20 ms frame.
	FrameSamples = audiopool.FrameSize
	// FrameBytes is the size of one frame as 16-bit PCM.
	FrameBytes = 2 * FrameSamples
	// QueueFrames is the most audio that waits anywhere on its way to a listener:
	// 200 ms. Older sound is dropped, because late voice is worse than a gap.
	QueueFrames = 10
)

// Reason says why a talk was refused or ended early.
type Reason uint8

// The reasons of the protocol. ReasonNone is a grant or a normal end.
const (
	ReasonNone         Reason = iota
	ReasonBusy                // someone else holds the channel
	ReasonTimeLimit           // the talk reached the time limit
	ReasonAudioStopped        // no audio came from the device for 500 ms
	ReasonNotPermitted        // no talk group on the node has sending turned on
)

// Talker is who is being carried right now.
type Talker uint8

// The possible talkers.
const (
	TalkerNobody Talker = iota
	TalkerDevice
	TalkerHeadset
	TalkerMesh
)

// FrameKind says what a Source delivered.
type FrameKind uint8

// The kinds of frame.
const (
	FrameNone      FrameKind = iota // no voice; pcm is not filled
	FrameVoice                      // real voice
	FrameConcealed                  // made up to cover a lost packet
)

// Kind is the kind of a message, in either direction.
type Kind uint8

// The message kinds. TalkStart, Audio, TalkEnd and Heartbeat go both ways;
// TalkResult and TalkStopped only go to the device. Zero is none of them, so that a
// message whose kind was not set cannot pass for a request to transmit.
const (
	KindTalkStart Kind = iota + 1
	KindAudio
	KindTalkEnd
	KindHeartbeat
	KindTalkResult
	KindTalkStopped
)

// Source is one voice the device can hear. Called only from the engine goroutine. No
// method may block, and Next may not keep pcm.
//
// Discard may come at any time, also again and again in the middle of a talk, except
// while the engine waits for the end of a talk that it has cut off. It then only calls
// Next, and takes 200 ms in a row without FrameVoice for the end.
type Source interface {
	Talkgroup() int             // read once, when a talk opens
	Next(pcm []int16) FrameKind // the next 20 ms
	Discard()                   // drop everything queued
}

// Speaker plays the device's voice at the node. Neither method may block, and Put may
// not keep pcm, which the engine uses again for the next frame.
type Speaker interface {
	Put(pcm []int16) (dropped bool)
	Finish() // the talk ended; what is queued still plays
}

// Deps is what the engine needs from the comms runtime. Its functions are called
// from the goroutine in Run and nowhere else, so one that blocks stops the audio in
// both directions.
type Deps struct {
	Log       zerolog.Logger
	Headset   Source                  // nil without one
	Speaker   Speaker                 // nil without one
	MeshBusy  func() bool             // someone on the mesh is talking
	CanSend   func() bool             // at least one talk group has sending turned on; also asked during a talk
	Claim     func() bool             // take the transmission for the device
	Release   func()                  // give it back; no-op when not held
	Send      func(pcm []int16) error // encode and multicast one frame; must not keep pcm
	Connected func(bool)              // a device became active, or left
	Mesh      []Source                // one per receive-capable talk group
	MaxTalk   time.Duration           // the longest one talk may last, in either direction
}

// Device is what a device says about itself, and where it connected from.
type Device struct{ Name, Version, Address string }

// Status is the state of the bridge at one moment.
type Status struct {
	Device       Device
	ConnectedFor time.Duration // a duration, because a node's clock may be wrong
	Talker       Talker
	Connected    bool // a device holds the session
}

// DeviceMessage is one message from the device.
type DeviceMessage struct {
	PCM              []byte // ownership passes to the engine
	TalkID, Sequence uint32
	HeartbeatID      uint32 // of the node's heartbeat that this one answers, 0 for none
	Kind             Kind
}

// NodeMessage is one message to the device. Call Release once it has been sent.
type NodeMessage struct {
	buf              *[FrameBytes]byte // pooled memory behind PCM, nil without audio
	PCM              []byte            // valid until Release
	Talkgroup        int
	TalkID, Sequence uint32
	HeartbeatID      uint32 // counts the session's heartbeats up from 1
	Kind             Kind
	Reason           Reason
	Granted          bool
}

// Reasons a session ends or cannot start.
var (
	// ErrStopped means that the engine stopped, because comms stops or restarts.
	ErrStopped = errors.New("radio over API stopped")
	// ErrDeviceSilent means that the device sent nothing for 15 s.
	ErrDeviceSilent = errors.New("the device sent nothing for 15 s")
	// ErrDeviceStalled means that the device does not read what the node sends.
	ErrDeviceStalled = errors.New("the device does not read its messages")
	// ErrHeartbeatUnanswered means that the device has not answered a heartbeat for 15 s. It
	// reads nothing any more, or its author does not know the rule, so the text says it.
	ErrHeartbeatUnanswered = errors.New("a heartbeat had no answer for 15 s: send each one back at once with its id")
)

// InUseError refuses a device because another one is connected.
type InUseError struct{ Name string }

func (e *InUseError) Error() string { return "in use by " + e.Name }
