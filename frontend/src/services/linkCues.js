// =============================================================================
// linkCues.js — browser synthesis of the mesh link alert cues
// =============================================================================
// Float-domain mirror of Synth in internal/comms/announce/cues.go. Keep the
// segment tables and the algorithm identical to the Go side.

import { LINK_CUE } from '../constants.js';

const SAMPLE_RATE = 48000;
const FRAME_SIZE = 960;
const AMPLITUDE = 0.2;
const RAMP_MS = 5;

// [fromHz, toHz, durationMs]; a zero frequency pair is silence.
const CUES = {
  // "Denied"
  [LINK_CUE.NO_PEERS]: [
    [440, 440, 90], [0, 0, 50], [440, 440, 90], [0, 0, 50], [440, 440, 90],
  ],
  // "Rise"
  [LINK_CUE.RESTORED]: [
    [523, 523, 80], [0, 0, 20], [659, 659, 80], [0, 0, 20], [784, 784, 140],
  ],
};

const cache = new Map();

function synth(segs) {
  const r = Math.round((SAMPLE_RATE * RAMP_MS) / 1000);
  const lens = segs.map(([, , ms]) => Math.round((SAMPLE_RATE * ms) / 1000));
  const total = lens.reduce((a, b) => a + b, 0);
  const out = new Float32Array(Math.ceil(total / FRAME_SIZE) * FRAME_SIZE);

  let pos = 0;
  segs.forEach(([f0, f1], k) => {
    const n = lens[k];
    if (f0 === 0 && f1 === 0) {
      pos += n; // zeros already
      return;
    }
    const den = Math.max(n - 1, 1);
    let phase = 0; // restarts at every tone segment, as in Go
    for (let i = 0; i < n; i++) {
      const f = f0 + ((f1 - f0) * i) / den;
      let gain = 1;
      if (i < r) gain = 0.5 - 0.5 * Math.cos((Math.PI * i) / r);
      else if (i >= n - r) gain = 0.5 - 0.5 * Math.cos((Math.PI * (n - 1 - i)) / r);
      out[pos + i] = Math.sin(phase) * AMPLITUDE * gain;
      phase += (2 * Math.PI * f) / SAMPLE_RATE;
    }
    pos += n;
  });
  return out;
}

// synthCue(cue) -> Float32Array | null. Cached per cue; callers must not
// modify the result.
export function synthCue(cue) {
  const segs = CUES[cue];
  if (!segs) return null;
  let pcm = cache.get(cue);
  if (!pcm) {
    pcm = synth(segs);
    cache.set(cue, pcm);
  }
  return pcm;
}
