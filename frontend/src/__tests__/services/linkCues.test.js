import { describe, it, expect } from 'vitest';
import { LINK_CUE } from '../../constants.js';
import { synthCue } from '../../services/linkCues.js';

describe('LinkCues', () => {
  it('NO_PEERS is 19 frames of 960 samples', () => {
    expect(synthCue(LINK_CUE.NO_PEERS).length).toBe(19 * 960);
  });
  it('RESTORED is 17 frames of 960 samples', () => {
    expect(synthCue(LINK_CUE.RESTORED).length).toBe(17 * 960);
  });
  it('peaks at 0.2 and starts and ends silent', () => {
    for (const c of [LINK_CUE.NO_PEERS, LINK_CUE.RESTORED]) {
      const pcm = synthCue(c);
      const peak = pcm.reduce((m, s) => Math.max(m, Math.abs(s)), 0);
      expect(peak).toBeGreaterThan(0.19);
      expect(peak).toBeLessThanOrEqual(Math.fround(0.2));
      expect(pcm[0]).toBeCloseTo(0, 12);
      expect(pcm[pcm.length - 1]).toBeCloseTo(0, 12);
    }
  });
  it('restarts phase at each tone segment', () => {
    // Second NO_PEERS tone starts at 90+50 ms = 6720 samples; sample 0 is 0
    // and sample 1 is ramp-gated sin(2*pi*440/48000).
    const pcm = synthCue(LINK_CUE.NO_PEERS);
    expect(pcm[6720]).toBeCloseTo(0, 12);
    expect(pcm[6720 + 1]).toBeCloseTo(pcm[1], 9);
  });
  it('returns the cached array on repeat calls', () => {
    expect(synthCue(LINK_CUE.RESTORED)).toBe(synthCue(LINK_CUE.RESTORED));
  });
  it('returns null for an unknown cue', () => {
    expect(synthCue(9)).toBeNull();
  });

  // Pinned from Go's announce.CueFrames (TestCueFrames_GoldenSamples):
  // [frame, index, int16 value]. Offset = frame * 960 + index.
  it('matches the Go golden samples within 2 LSB', () => {
    const golden = {
      [LINK_CUE.NO_PEERS]: [
        [0, 0, 0], [0, 120, 1925], [0, 239, 6105], [0, 240, 6232],
        [0, 480, 3851], [2, 500, 5986], [18, 0, 6232], [18, 959, 0],
      ],
      [LINK_CUE.RESTORED]: [
        [0, 0, 0], [0, 120, 3065], [0, 239, -3987], [0, 240, -4333],
        [0, 480, 6501], [2, 500, 4835], [16, 0, 3157], [16, 959, 0],
      ],
    };
    for (const [cue, samples] of Object.entries(golden)) {
      const pcm = synthCue(Number(cue));
      for (const [frame, index, goValue] of samples) {
        const got = pcm[frame * 960 + index] * 32767;
        expect(Math.abs(got - goValue), `cue ${cue} frame ${frame} index ${index}`).toBeLessThanOrEqual(2);
      }
    }
  });
});
