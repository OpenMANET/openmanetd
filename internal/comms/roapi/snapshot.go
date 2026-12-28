package roapi

import "sync/atomic"

// Snapshot is a point-in-time copy of the engine's state and counters for the
// instrumentation snapshot. The counters only grow while the engine lives. Field
// semantics are documented in docs/instrumentation-snapshot.md; keep that file in
// sync when adding or renaming fields here.
type Snapshot struct {
	// Sessions counts accepted devices, SessionsRefused those turned away because
	// another one was connected.
	Sessions        int64 `json:"sessions"`
	SessionsRefused int64 `json:"sessions_refused"`
	// Talks that were carried, by who talked.
	DeviceTalks  int64 `json:"device_talks"`
	MeshTalks    int64 `json:"mesh_talks"`
	HeadsetTalks int64 `json:"headset_talks"`
	// The device's talks that were refused, by reason.
	RefusedBusy         int64 `json:"refused_busy"`
	RefusedTimeLimit    int64 `json:"refused_time_limit"`
	RefusedNotPermitted int64 `json:"refused_not_permitted"`
	// Audio frames in each direction. FramesFromDevice includes those that were
	// dropped afterwards; FramesToDevice counts the ones queued for the device.
	FramesFromDevice int64 `json:"frames_from_device"`
	FramesToDevice   int64 `json:"frames_to_device"`
	// Frames from the device that were dropped: outside a granted talk, faster
	// than real time, or of the wrong length.
	DroppedNotGranted int64 `json:"dropped_not_granted"`
	DroppedRate       int64 `json:"dropped_rate"`
	DroppedSize       int64 `json:"dropped_size"`
	// DroppedQueueFull counts frames to the device that it read too slowly.
	DroppedQueueFull int64 `json:"dropped_queue_full"`
	// DroppedHeadset counts the device's frames that the headset did not play.
	DroppedHeadset int64 `json:"dropped_headset"`
	// EncodeErrors counts the device's frames that could not be encoded for the mesh. A
	// failure to send the encoded packet is not counted.
	EncodeErrors int64 `json:"encode_errors"`
	// TimeLimits counts talks ended at the time limit, in either direction.
	TimeLimits int64 `json:"time_limits"`
	// Enabled is true whenever there is an engine.
	Enabled bool `json:"enabled"`
	// Connected is true while a device holds the session.
	Connected bool `json:"connected"`
	// HeadsetOn is true while the headset at the node takes part. The engine does not know
	// that, so its Snapshot leaves it false, and comms fills it in.
	HeadsetOn bool `json:"headset_on"`
}

// counters are the totals behind Snapshot. Any goroutine may use them.
type counters struct {
	sessions            atomic.Int64
	sessionsRefused     atomic.Int64
	deviceTalks         atomic.Int64
	meshTalks           atomic.Int64
	headsetTalks        atomic.Int64
	refusedBusy         atomic.Int64
	refusedTimeLimit    atomic.Int64
	refusedNotPermitted atomic.Int64
	framesFromDevice    atomic.Int64
	framesToDevice      atomic.Int64
	droppedNotGranted   atomic.Int64
	droppedRate         atomic.Int64
	droppedSize         atomic.Int64
	droppedQueueFull    atomic.Int64
	droppedHeadset      atomic.Int64
	encodeErrors        atomic.Int64
	timeLimits          atomic.Int64
}

// Snapshot fills dst. A nil engine gives the zero Snapshot, so a reused dst does
// not keep the values of an engine that is gone. It is safe from any goroutine at
// any time, does nothing for a nil dst, and does not allocate.
func (e *Engine) Snapshot(dst *Snapshot) {
	if dst == nil {
		return
	}

	if e == nil {
		*dst = Snapshot{}

		return
	}

	current, _ := e.serving()

	*dst = Snapshot{
		Sessions:            e.counters.sessions.Load(),
		SessionsRefused:     e.counters.sessionsRefused.Load(),
		DeviceTalks:         e.counters.deviceTalks.Load(),
		MeshTalks:           e.counters.meshTalks.Load(),
		HeadsetTalks:        e.counters.headsetTalks.Load(),
		RefusedBusy:         e.counters.refusedBusy.Load(),
		RefusedTimeLimit:    e.counters.refusedTimeLimit.Load(),
		RefusedNotPermitted: e.counters.refusedNotPermitted.Load(),
		FramesFromDevice:    e.counters.framesFromDevice.Load(),
		FramesToDevice:      e.counters.framesToDevice.Load(),
		DroppedNotGranted:   e.counters.droppedNotGranted.Load(),
		DroppedRate:         e.counters.droppedRate.Load(),
		DroppedSize:         e.counters.droppedSize.Load(),
		DroppedQueueFull:    e.counters.droppedQueueFull.Load(),
		DroppedHeadset:      e.counters.droppedHeadset.Load(),
		EncodeErrors:        e.counters.encodeErrors.Load(),
		TimeLimits:          e.counters.timeLimits.Load(),
		Enabled:             true,
		Connected:           current != nil,
	}
}
