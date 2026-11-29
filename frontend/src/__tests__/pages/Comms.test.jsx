// =============================================================================
// Comms.test.jsx — smoke tests for the Push-to-talk page
// =============================================================================
//
// Comms wires together the WebSocket transport, the audio engine, whisper,
// the mesh status hook, and several sub-components. This suite mocks each
// dependency at the module boundary and verifies that:
//   - the page renders without crashing,
//   - the converted visibility-gated intervals do not fire while the tab is
//     reported hidden,
//   - the basic UI elements (PTT button, channel grid container) are present.

import React from 'react';
import { MemoryRouter } from 'react-router-dom';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen, cleanup, act, fireEvent } from '@testing-library/react';
import { MSG_TYPE, LINK_CUE, VOX_HANGTIME_MS } from '../../constants.js';
import * as ws from '../../services/websocketService.js';
import * as audio from '../../services/audioEngine.js';
import * as fileTx from '../../services/audioFileTx.js';
import { fetchLinkAlerts } from '../../services/commsApi.js';

function renderCommsPage() {
  return render(<CommsPage />, { wrapper: MemoryRouter });
}

// ---------- transport / engine / whisper / mesh stubs -----------------------

vi.mock('../../services/websocketService.js', () => ({
  connect: vi.fn(),
  disconnect: vi.fn(),
  setCallbacks: vi.fn(),
  sendToggle: vi.fn(),
  sendByte: vi.fn(),
  send: vi.fn(),
  isOpen: vi.fn(() => false),
}));

vi.mock('../../services/audioEngine.js', () => ({
  initAudio: vi.fn(async () => true),
  decodeAndPlay: vi.fn(),
  resetTxTimestamp: vi.fn(),
  startMic: vi.fn(),
  stopMic: vi.fn(),
  isMicActive: vi.fn(() => true),
  setVolume: vi.fn(),
  setMicGain: vi.fn(),
  playBuffer: vi.fn(),
  startMicMonitor: vi.fn(),
  enumerateDevices: vi.fn(async () => ({ inputs: [], outputs: [] })),
  setOutputDevice: vi.fn(),
  setMicDevice: vi.fn(),
  setEncoderCallback: vi.fn(),
  clearEncoderCallback: vi.fn(),
  getAudioContext: vi.fn(() => ({})),
  getEncoder: vi.fn(() => ({ state: 'configured' })),
}));

vi.mock('../../services/audioFileTx.js', () => ({
  loadFile: vi.fn(async (file) => ({
    audioBuffer: { duration: 2 },
    duration: 2,
    sampleRate: 48000,
    name: file.name,
  })),
  startPlayback: vi.fn(() => () => {}),
  stopPlayback: vi.fn(),
  isPlaying: vi.fn(() => true),
}));

vi.mock('../../services/whisperService.js', () => ({
  isReady: vi.fn(() => false),
  initWhisper: vi.fn(),
  feedAudio: vi.fn(),
  checkSilenceAndTranscribe: vi.fn(),
  checkWhisperAvailable: vi.fn(async () => false),
}));

vi.mock('../../services/commsApi.js', () => ({
  fetchCommsStatus: vi.fn(async () => ({ enabled: true, talkgroup: 1 })),
  fetchLinkAlerts: vi.fn(async () => null),
  updateLinkAlerts: vi.fn(async () => null),
  fetchAudioMixer: vi.fn(async () => null),
  updateAudioMixer: vi.fn(async () => null),
}));

vi.mock('../../services/replayBuffer.js', () => ({
  getReplayPcm: vi.fn(() => null),
}));

vi.mock('../../hooks/useMeshStatus.js', () => ({
  useMeshStatus: () => ({ status: { connected: true }, nodes: [] }),
}));

import CommsPage from '../../pages/Comms.jsx';

beforeEach(() => {
  vi.clearAllMocks();
  // matchMedia isn't implemented in jsdom; provide a permissive stub.
  if (!window.matchMedia) {
    window.matchMedia = vi.fn(() => ({
      matches: false,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    }));
  }
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

describe('TestCommsRender', () => {
  it('renders the page without crashing and shows the PTT button', () => {
    const { container } = renderCommsPage();
    expect(container.querySelector('.ptt-ring')).toBeInTheDocument();
    expect(container.querySelector('.ptt-ring').textContent).toMatch(/TX/);
  });

  it('shows WS DOWN in the topbar when not connected', () => {
    renderCommsPage();
    expect(screen.getByText(/WS DOWN/i)).toBeInTheDocument();
  });

  it('shows the AUDIO and WHISPER toolbar actions', () => {
    renderCommsPage();
    expect(screen.getByRole('button', { name: /^AUDIO$/i })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /^WHISPER$/i })).toBeInTheDocument();
  });

  it('starts listening without opening the microphone or sending voice', async () => {
    renderCommsPage();
    expect(audio.initAudio).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole('button', { name: 'Start listening' }));
    await screen.findByText(/AUDIO ON/i);
    expect(audio.initAudio).toHaveBeenCalledTimes(1);
    expect(audio.startMic).not.toHaveBeenCalled();
    expect(ws.send).not.toHaveBeenCalled();
    expect(ws.sendByte).not.toHaveBeenCalled();
  });
});

describe('TestCommsIntervalsVisibilityGated', () => {
  it('does not fire any setInterval callback while the document is hidden', async () => {
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => 'hidden',
    });
    vi.useFakeTimers();
    try {
      const { fetchCommsStatus } = await import('../../services/commsApi.js');
      const { checkSilenceAndTranscribe } = await import('../../services/whisperService.js');

      renderCommsPage();

      // Allow any synchronous mount-time effects to run, then advance the
      // clock far enough to cover the longest converted interval (10s).
      vi.advanceTimersByTime(15000);

      // The visibility-gated wrapper must not have invoked the polling
      // callbacks while hidden. (Initial-mount calls also won't fire because
      // useVisibleInterval only ticks when visibilityState === 'visible'.)
      expect(fetchCommsStatus).not.toHaveBeenCalled();
      expect(checkSilenceAndTranscribe).not.toHaveBeenCalled();
    } finally {
      Object.defineProperty(document, 'visibilityState', {
        configurable: true,
        get: () => 'visible',
      });
    }
  });
});

// ---------- shared helpers ----------------------------------------------------

const cb = () => ws.setCallbacks.mock.calls.at(-1)[0];
const pressPtt = async (container) => {
  await act(async () => {
    fireEvent.mouseDown(container.querySelector('.ptt-ring'));
  });
};
const releasePtt = (container) => {
  act(() => { fireEvent.mouseUp(container.querySelector('.ptt-ring')); });
};
const sentTxAudio = () =>
  ws.send.mock.calls.filter(([buf]) => new Uint8Array(buf)[0] === MSG_TYPE.TX_AUDIO);
// Opens the AUDIO section, loads a file, and presses PLAY (looping when
// loop is true), which keys PTT for a file transmission.
const startFileTx = async (container, { loop = false } = {}) => {
  fireEvent.click(screen.getByRole('button', { name: /^AUDIO$/i }));
  if (loop) fireEvent.click(container.querySelector('.audio-file-tx-loop .track'));
  await act(async () => {
    fireEvent.change(container.querySelector('.audio-file-tx-input'), {
      target: { files: [new File(['a'], 'a.wav', { type: 'audio/wav' })] },
    });
  });
  act(() => { fireEvent.click(screen.getByRole('button', { name: 'PLAY' })); });
  expect(ws.sendByte).toHaveBeenCalledWith(MSG_TYPE.PTT_DOWN);
};

describe('TestCommsLinkCues', () => {
  it('stops the mic, logs, and plays the cue on NO_PEERS while PTT is held', async () => {
    audio.startMic.mockResolvedValue(true);
    const { container } = renderCommsPage();
    await pressPtt(container);
    audio.stopMic.mockClear();

    act(() => cb().linkCue(LINK_CUE.NO_PEERS));

    expect(audio.stopMic).toHaveBeenCalled();
    expect(audio.startMicMonitor).not.toHaveBeenCalled(); // VOX is off
    expect(audio.playBuffer).toHaveBeenCalledTimes(1);
    expect(audio.playBuffer.mock.calls[0][0]).toHaveLength(19 * 960);
    expect(screen.getByText(/TX blocked: no mesh peers heard/)).toBeInTheDocument();
    const ring = container.querySelector('.ptt-ring');
    expect(ring).toHaveClass('blocked');
    expect(ring.textContent).toBe('NO PEERS');
  });

  it('plays the cue and logs on NO_PEERS after a quick tap, without the blocked state', async () => {
    audio.startMic.mockResolvedValue(true);
    const { container } = renderCommsPage();
    await pressPtt(container);
    act(() => { fireEvent.mouseUp(container.querySelector('.ptt-ring')); });
    audio.stopMic.mockClear();

    act(() => cb().linkCue(LINK_CUE.NO_PEERS));

    expect(audio.playBuffer).toHaveBeenCalledTimes(1);
    expect(audio.playBuffer.mock.calls[0][0]).toHaveLength(19 * 960);
    expect(screen.getByText(/TX blocked: no mesh peers heard/)).toBeInTheDocument();
    expect(audio.stopMic).not.toHaveBeenCalled();
    const ring = container.querySelector('.ptt-ring');
    expect(ring).not.toHaveClass('blocked');
    expect(ring.textContent).toBe('TX · HOLD');
  });

  it('replays the cue for every refused press', async () => {
    audio.startMic.mockResolvedValue(true);
    const { container } = renderCommsPage();
    const ring = () => container.querySelector('.ptt-ring');

    await pressPtt(container);
    act(() => cb().linkCue(LINK_CUE.NO_PEERS));
    act(() => { fireEvent.mouseUp(ring()); });

    await pressPtt(container);
    act(() => { fireEvent.mouseUp(ring()); });
    act(() => cb().linkCue(LINK_CUE.NO_PEERS));

    expect(audio.playBuffer).toHaveBeenCalledTimes(2);
  });

  it('TestComms_EarlyRefusalDoesNotStopAnAlreadyStoppedMic', async () => {
    let resolveMic;
    audio.startMic.mockReturnValue(new Promise((r) => { resolveMic = r; }));
    const { container } = renderCommsPage();
    await pressPtt(container);

    // The refusal handler stops the mic once; startMic then settles with the
    // mic already closed.
    act(() => cb().linkCue(LINK_CUE.NO_PEERS));
    audio.stopMic.mockClear();
    audio.isMicActive.mockReturnValueOnce(false);

    await act(async () => { resolveMic(true); });

    expect(audio.stopMic).not.toHaveBeenCalled();
  });

  it('TestComms_LinkCueBeforeMicStartLeavesMicStopped', async () => {
    let resolveMic;
    audio.startMic.mockReturnValue(new Promise((r) => { resolveMic = r; }));
    const { container } = renderCommsPage();
    await pressPtt(container);

    act(() => cb().linkCue(LINK_CUE.NO_PEERS));
    audio.stopMic.mockClear();

    await act(async () => { resolveMic(true); });

    expect(audio.stopMic).toHaveBeenCalled();
    // A late encoder callback must not transmit either.
    const encoder = audio.startMic.mock.calls[0][0];
    ws.isOpen.mockReturnValue(true);
    encoder(new Uint8Array([1, 2, 3]).buffer);
    ws.isOpen.mockReturnValue(false);
    expect(sentTxAudio()).toHaveLength(0);
    expect(screen.queryByText('TX start')).not.toBeInTheDocument();
  });

  it('plays the restored cue and logs on RESTORED', () => {
    renderCommsPage();
    act(() => cb().linkCue(LINK_CUE.RESTORED));
    expect(audio.playBuffer).toHaveBeenCalledTimes(1);
    expect(audio.playBuffer.mock.calls[0][0]).toHaveLength(17 * 960);
    expect(screen.getByText(/Mesh link restored/)).toBeInTheDocument();
  });

  it('holds the restored cue during the operator TX and plays it on release', async () => {
    audio.startMic.mockResolvedValue(true);
    const { container } = renderCommsPage();
    await pressPtt(container);

    act(() => cb().linkCue(LINK_CUE.RESTORED));
    expect(audio.playBuffer).not.toHaveBeenCalled();
    expect(screen.getByText(/Mesh link restored/)).toBeInTheDocument();

    act(() => { fireEvent.mouseUp(container.querySelector('.ptt-ring')); });

    expect(audio.playBuffer).toHaveBeenCalledTimes(1);
    expect(audio.playBuffer.mock.calls[0][0]).toHaveLength(17 * 960);

    // Played once: the next release has nothing pending.
    await pressPtt(container);
    act(() => { fireEvent.mouseUp(container.querySelector('.ptt-ring')); });
    expect(audio.playBuffer).toHaveBeenCalledTimes(1);
  });

  it.each([
    { name: 'exactly 30 s still plays', waitMs: 30000, plays: 1 },
    { name: 'more than 30 s is dropped', waitMs: 30001, plays: 0 },
  ])('a restored cue held during TX: $name', async ({ waitMs, plays }) => {
    const t0 = 1700000000000;
    const now = vi.spyOn(Date, 'now').mockReturnValue(t0);
    try {
      audio.startMic.mockResolvedValue(true);
      const { container } = renderCommsPage();
      await pressPtt(container);
      act(() => cb().linkCue(LINK_CUE.RESTORED));

      now.mockReturnValue(t0 + waitMs);
      act(() => { fireEvent.mouseUp(container.querySelector('.ptt-ring')); });

      expect(audio.playBuffer).toHaveBeenCalledTimes(plays);
    } finally {
      now.mockRestore();
    }
  });

  it('holds the restored cue during a file TX and plays it when the file TX ends', async () => {
    const { container } = renderCommsPage();
    await startFileTx(container);

    act(() => cb().linkCue(LINK_CUE.RESTORED));
    expect(audio.playBuffer).not.toHaveBeenCalled();

    act(() => { fireEvent.click(screen.getByRole('button', { name: 'STOP' })); });

    expect(audio.playBuffer).toHaveBeenCalledTimes(1);
    expect(audio.playBuffer.mock.calls[0][0]).toHaveLength(17 * 960);
  });

  it('stops a looping file TX that the server refused', async () => {
    const { container } = renderCommsPage();
    await startFileTx(container, { loop: true });
    expect(container.querySelector('.ptt-ring').textContent).toBe('TX · ON');
    ws.sendByte.mockClear();

    act(() => cb().linkCue(LINK_CUE.NO_PEERS));

    expect(fileTx.stopPlayback).toHaveBeenCalled();
    expect(audio.clearEncoderCallback).toHaveBeenCalled();
    expect(ws.sendByte).toHaveBeenCalledWith(MSG_TYPE.PTT_UP);
    expect(audio.playBuffer).toHaveBeenCalledTimes(1);
    expect(audio.playBuffer.mock.calls[0][0]).toHaveLength(19 * 960);
    const ring = container.querySelector('.ptt-ring');
    expect(ring).not.toHaveClass('blocked');
    expect(ring.textContent).toBe('TX · HOLD');
    expect(screen.getByRole('button', { name: 'PLAY' })).not.toBeDisabled();
    expect(screen.getByRole('button', { name: 'STOP' })).toBeDisabled();
  });

  it('a NO_PEERS cue during a mic TX leaves the file TX panel alone', async () => {
    audio.startMic.mockResolvedValue(true);
    const { container } = renderCommsPage();
    await pressPtt(container);

    act(() => cb().linkCue(LINK_CUE.NO_PEERS));

    expect(fileTx.stopPlayback).not.toHaveBeenCalled();
    expect(container.querySelector('.ptt-ring')).toHaveClass('blocked');
  });

  it('clears the blocked state and still sends PTT_UP on release', async () => {
    audio.startMic.mockResolvedValue(true);
    const { container } = renderCommsPage();
    await pressPtt(container);
    act(() => cb().linkCue(LINK_CUE.NO_PEERS));
    ws.sendByte.mockClear();

    act(() => { fireEvent.mouseUp(container.querySelector('.ptt-ring')); });

    expect(ws.sendByte).toHaveBeenCalledWith(MSG_TYPE.PTT_UP);
    const ring = container.querySelector('.ptt-ring');
    expect(ring).not.toHaveClass('blocked');
    expect(ring.textContent).toBe('TX · HOLD');
  });
});

describe('TestCommsVoxRefusal', () => {
  const LOUD = 0.9;
  const QUIET = 0;

  // Stands in for the engine's single mic stream: levels reach the page only
  // while the mic is open, as in audioEngine.
  const fakeMic = () => {
    let onLevel = null;
    audio.startMicMonitor.mockImplementation(async (f) => { onLevel ??= f; return true; });
    audio.startMic.mockImplementation(async (_onChunk, f) => { onLevel = f; });
    audio.stopMic.mockImplementation(() => { onLevel = null; });
    audio.isMicActive.mockImplementation(() => onLevel !== null);
    return {
      open: (f) => { onLevel = f; },
      isOpen: () => onLevel !== null,
      feed: async (v) => {
        await act(async () => { onLevel?.(new Float32Array(16).fill(v)); });
      },
    };
  };
  const advance = async (ms) => {
    await act(async () => { vi.advanceTimersByTime(ms); });
  };
  const renderWithVox = async () => {
    const utils = renderCommsPage();
    fireEvent.click(screen.getByRole('button', { name: /^AUDIO$/i }));
    await act(async () => { fireEvent.click(screen.getByRole('switch', { name: 'VOX' })); });
    return utils;
  };
  const expectReleasedAndIdle = (container) => {
    expect(ws.sendByte.mock.calls).toEqual([[MSG_TYPE.PTT_UP]]);
    const ring = container.querySelector('.ptt-ring');
    expect(ring).not.toHaveClass('blocked');
    expect(ring.textContent).toBe('TX \u00b7 HOLD');
  };

  beforeEach(() => { vi.useFakeTimers(); });
  afterEach(() => {
    audio.startMicMonitor.mockReset();
    audio.startMic.mockReset();
    audio.stopMic.mockReset();
    audio.isMicActive.mockReset();
  });

  it('releases a VOX-keyed refusal once the operator goes quiet', async () => {
    const mic = fakeMic();
    const { container } = await renderWithVox();
    await mic.feed(LOUD);
    await advance(60);
    expect(ws.sendByte).toHaveBeenCalledWith(MSG_TYPE.PTT_DOWN);

    act(() => cb().linkCue(LINK_CUE.NO_PEERS));
    await advance(0);
    ws.sendByte.mockClear();

    // Still speaking: stays refused, with no new press and so no replayed cue.
    await mic.feed(LOUD);
    await advance(1000);
    expect(ws.sendByte).not.toHaveBeenCalled();
    expect(container.querySelector('.ptt-ring').textContent).toBe('NO PEERS');

    await mic.feed(QUIET);
    await advance(VOX_HANGTIME_MS + 100);

    expectReleasedAndIdle(container);
    // No phantom TX is left to hold back a later restored cue.
    audio.playBuffer.mockClear();
    act(() => cb().linkCue(LINK_CUE.RESTORED));
    expect(audio.playBuffer).toHaveBeenCalledTimes(1);
  });

  it('keeps metering when the refusal lands while the mic is still starting', async () => {
    const mic = fakeMic();
    let resolveMic;
    audio.startMic.mockImplementation((_onChunk, f) => new Promise((resolve) => {
      resolveMic = () => { mic.open(f); resolve(); };
    }));
    const { container } = await renderWithVox();
    await mic.feed(LOUD);
    await advance(60);
    audio.startMicMonitor.mockClear();

    act(() => cb().linkCue(LINK_CUE.NO_PEERS));
    // A second open alongside the pending startMic would leak a mic stream.
    expect(audio.startMicMonitor).not.toHaveBeenCalled();

    await act(async () => { resolveMic(); });
    ws.sendByte.mockClear();
    expect(audio.startMicMonitor).toHaveBeenCalledTimes(1);
    expect(mic.isOpen()).toBe(true);

    await mic.feed(QUIET);
    await advance(VOX_HANGTIME_MS + 100);

    expectReleasedAndIdle(container);
  });

  it('does not open a second monitor while one is still opening', async () => {
    fakeMic();
    const { container } = await renderWithVox();
    audio.startMicMonitor.mockClear();
    audio.startMicMonitor.mockReturnValue(new Promise(() => {}));

    // Refused, then released before the restarted monitor has opened.
    await pressPtt(container);
    act(() => cb().linkCue(LINK_CUE.NO_PEERS));
    releasePtt(container);

    expect(audio.startMicMonitor).toHaveBeenCalledTimes(1);
  });
});

describe('TestCommsCueCancel', () => {
  const sources = (n) => {
    const out = Array.from({ length: n }, () => ({ stop: vi.fn() }));
    out.forEach((src) => audio.playBuffer.mockReturnValueOnce(src));
    return out;
  };

  beforeEach(() => { audio.startMic.mockResolvedValue(undefined); });

  it.each([
    { name: 'a restored cue', cue: LINK_CUE.RESTORED },
    { name: 'a refusal cue', cue: LINK_CUE.NO_PEERS },
  ])('stops $name before the mic starts on a PTT press', async ({ cue }) => {
    const [playing, denied] = sources(2);
    const { container } = renderCommsPage();
    act(() => cb().linkCue(cue));

    await pressPtt(container);

    expect(playing.stop).toHaveBeenCalledTimes(1);
    expect(playing.stop.mock.invocationCallOrder[0])
      .toBeLessThan(audio.startMic.mock.invocationCallOrder[0]);

    // The refusal's own cue arrives after the press and must play out.
    act(() => cb().linkCue(LINK_CUE.NO_PEERS));
    expect(audio.playBuffer).toHaveBeenCalledTimes(2);
    expect(denied.stop).not.toHaveBeenCalled();
  });

  it('stops the restored cue that played on release', async () => {
    const [rise] = sources(1);
    const { container } = renderCommsPage();
    await pressPtt(container);
    act(() => cb().linkCue(LINK_CUE.RESTORED));
    releasePtt(container);
    expect(rise.stop).not.toHaveBeenCalled();

    await pressPtt(container);

    expect(rise.stop).toHaveBeenCalledTimes(1);
  });

  it('stops a previewed cue on a PTT press', async () => {
    fetchLinkAlerts.mockResolvedValueOnce({
      noPeersBlock: true,
      restoredTone: true,
      restoredAfterSec: 180,
      alertsSuppressed: false,
      peerTimeoutSec: 10,
      link: { status: 'connected', reachableNodes: 1, isolatedForSec: null, lastOutageSec: null },
    });
    const [preview] = sources(1);
    const { container } = renderCommsPage();
    fireEvent.click(screen.getByRole('button', { name: /^AUDIO$/i }));
    const [previewButton] = await screen.findAllByRole('button', { name: /Preview/ });
    await act(async () => { fireEvent.click(previewButton); });

    await pressPtt(container);

    expect(preview.stop).toHaveBeenCalledTimes(1);
  });
});

describe('TestCommsLeaveWhileKeyed', () => {
  const pttUps = () => ws.sendByte.mock.calls
    .map(([byte], i) => ({ byte, order: ws.sendByte.mock.invocationCallOrder[i] }))
    .filter(({ byte }) => byte === MSG_TYPE.PTT_UP);
  const expectOneReleaseBeforeDisconnect = () => {
    expect(pttUps()).toHaveLength(1);
    expect(pttUps()[0].order).toBeLessThan(ws.disconnect.mock.invocationCallOrder[0]);
  };

  it('releases a held PTT before disconnecting', async () => {
    audio.startMic.mockResolvedValue(undefined);
    const { container, unmount } = renderCommsPage();
    await pressPtt(container);
    audio.stopMic.mockClear();

    unmount();

    expectOneReleaseBeforeDisconnect();
    expect(audio.stopMic).toHaveBeenCalled();
    // A late encoder callback must not transmit on a later page's socket.
    const encoder = audio.startMic.mock.calls[0][0];
    ws.isOpen.mockReturnValue(true);
    encoder(new Uint8Array([1, 2, 3]).buffer);
    ws.isOpen.mockReturnValue(false);
    expect(sentTxAudio()).toHaveLength(0);
  });

  it('releases a looping file TX once, before disconnecting', async () => {
    const { container, unmount } = renderCommsPage();
    await startFileTx(container, { loop: true });

    unmount();

    expectOneReleaseBeforeDisconnect();
    expect(fileTx.stopPlayback).toHaveBeenCalled();
  });

  it('releases a file TX once when the AUDIO section closes', async () => {
    const { container } = renderCommsPage();
    await startFileTx(container, { loop: true });

    act(() => { fireEvent.click(screen.getByRole('button', { name: /^AUDIO$/i })); });

    expect(pttUps()).toHaveLength(1);
    expect(container.querySelector('.ptt-ring').textContent).toBe('TX \u00b7 HOLD');
    expect(ws.disconnect).not.toHaveBeenCalled();
  });

  it('sends no PTT_UP when leaving while idle', () => {
    const { unmount } = renderCommsPage();

    unmount();

    expect(pttUps()).toHaveLength(0);
    expect(ws.disconnect).toHaveBeenCalledTimes(1);
  });
});
