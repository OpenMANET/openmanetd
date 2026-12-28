// =============================================================================
// LinkAlertsPanel.jsx — Mesh link alert settings (CommsService.GetLinkAlertsConfig
// / UpdateLinkAlertsConfig)
// =============================================================================
//
// Shows the node's mesh link state and lets the operator choose whether PTT
// is refused when no mesh node is heard, and whether a "link restored" tone
// plays after an outage. Settings persist on the device and never restart
// comms. State is polled so changes made elsewhere converge into the UI;
// each control keeps an optimistic `pending` value until its writes settle.
// A setting has at most one write in flight, followed by only the latest
// value chosen meanwhile, and stale responses never replace newer state.

import React, { useState, useRef, useCallback } from 'react';
import { fetchLinkAlerts, updateLinkAlerts } from '../services/commsApi.js';
import { useVisibleInterval } from '../hooks/useVisibleInterval.js';
import { LINK_CUE } from '../constants.js';
import { ControlSource } from '../gen/openmanet/comms/v1/config_pb.js';

const POLL_MS = 5000;
const TICK_MS = 1000;

const THRESHOLD_PRESETS = [
  { sec: 60, label: '1 MIN' },
  { sec: 120, label: '2 MIN' },
  { sec: 180, label: '3 MIN' },
  { sec: 300, label: '5 MIN' },
  { sec: 600, label: '10 MIN' },
  { sec: 900, label: '15 MIN' },
];

// Formats whole seconds as "2m 14s" / "45s" / "1h 5m".
function formatDuration(totalSec) {
  const sec = Math.max(0, Math.floor(totalSec));
  if (sec < 60) return `${sec}s`;
  const m = Math.floor(sec / 60);
  if (m < 60) return `${m}m ${sec % 60}s`;
  return `${Math.floor(m / 60)}h ${m % 60}m`;
}

// Maps the link state to the Mesh link row's text and .v modifier.
// elapsedSinceFetchSec is the browser's own monotonic time since the poll
// that produced link, added to the device's isolatedForSec.
function describeLink(link, elapsedSinceFetchSec) {
  if (link.status === 'connected') {
    const n = link.reachableNodes;
    return { text: `● CONNECTED · ${n} ${n === 1 ? 'NODE' : 'NODES'}`, tone: 'ok' };
  }
  if (link.status === 'isolated') {
    // Elapsed time comes from the device's monotonic clock; the browser and
    // an RTC-less node's wall clock can disagree by hours. Between polls the
    // browser's monotonic clock advances it.
    return { text: `● ISOLATED · ${formatDuration((link.isolatedForSec ?? 0) + elapsedSinceFetchSec)}`, tone: 'crit' };
  }
  return { text: 'UNKNOWN', tone: 'muted' };
}

export default function LinkAlertsPanel({ onPreview }) {
  const [state, setState] = useState(null);     // last known link alerts state
  const [pending, setPending] = useState({});   // { noPeersBlock?, restoredTone?, restoredAfterSec? } optimistic overrides
  const [error, setError] = useState(false);
  const [elapsedSinceFetchSec, setElapsed] = useState(0); // browser-monotonic seconds since the last poll
  const polledAtRef = useRef(0);                // performance.now() of the last successful poll
  const radioRefs = useRef([]);
  const writesRef = useRef(new Map());          // setting -> { queued } while it has a write in flight
  const writeEpochRef = useRef(0);              // bumps when a setting's writes start and settle
  const pollSeqRef = useRef(0);                 // order polls were started in
  const appliedPollRef = useRef(0);             // newest poll whose answer was used

  const poll = useCallback(async () => {
    const seq = ++pollSeqRef.current;
    const epoch = writeEpochRef.current;
    const next = await fetchLinkAlerts();
    // A slow poll must not replace what a later one already showed.
    if (seq < appliedPollRef.current) return;
    appliedPollRef.current = seq;
    if (next === null) {
      setError(true);
      return;
    }
    setError(false);
    polledAtRef.current = performance.now();
    setElapsed(0);
    // Settings read before or during a write may still be the old ones.
    const staleSettings = epoch !== writeEpochRef.current || writesRef.current.size > 0;
    setState((s) => {
      if (!staleSettings || s === null) return next;
      const { noPeersBlock, restoredTone, restoredAfterSec } = s;
      return { ...next, noPeersBlock, restoredTone, restoredAfterSec };
    });
  }, []);

  useVisibleInterval(poll, POLL_MS);

  const isolated = state?.link.status === 'isolated';
  const tick = useCallback(() => {
    if (isolated) setElapsed((performance.now() - polledAtRef.current) / 1000);
  }, [isolated]);
  useVisibleInterval(tick, TICK_MS);

  // Applies one control's change: show it immediately and send it. While that
  // setting already has a write in flight, just remember the newest value; the
  // running call sends it next. Then drop the override and merge the answer.
  const commit = useCallback(async (key, value) => {
    setPending((p) => ({ ...p, [key]: value }));
    const writes = writesRef.current;
    const inFlight = writes.get(key);
    if (inFlight) {
      inFlight.queued = value;
      return;
    }
    const write = {};
    writes.set(key, write);
    writeEpochRef.current += 1;

    let saved = null; // the last answer the server accepted
    let result = null;
    let sending = value;
    while (sending !== undefined) {
      result = await updateLinkAlerts({ [key]: sending });
      if (result !== null) saved = result;
      sending = write.queued;
      write.queued = undefined;
    }

    writes.delete(key);
    writeEpochRef.current += 1;
    setPending((p) => {
      const rest = { ...p };
      delete rest[key];
      return rest;
    });
    setError(result === null);
    // Only this setting: the response may predate another setting's write.
    if (saved !== null) setState((s) => (s === null ? s : { ...s, [key]: saved[key] }));
  }, []);

  const loading = state === null && !error;
  const ready = state !== null;
  const suppressed = state?.alertsSuppressed === true;
  const suppressedWhy = state?.controlSource === ControlSource.NONE
    ? 'Link alerts are off because this node has no headset.'
    : 'ROIP bridge: link alerts are off because the speaker output feeds the radio.';
  const blockOn = pending.noPeersBlock ?? state?.noPeersBlock === true;
  const toneOn = pending.restoredTone ?? state?.restoredTone === true;
  const afterSec = pending.restoredAfterSec ?? state?.restoredAfterSec ?? 0;
  const linkRow = ready ? describeLink(state.link, elapsedSinceFetchSec) : null;
  const lastOutageSec = state?.link.lastOutageSec ?? null;
  const lastOutage = lastOutageSec === null ? 'None since boot' : formatDuration(lastOutageSec);

  const peerTimeoutSec = state?.peerTimeoutSec ?? 10;
  const presetsDisabled = !toneOn || suppressed;
  const checkedIdx = THRESHOLD_PRESETS.findIndex((p) => p.sec === afterSec);
  const tabStopIdx = checkedIdx === -1 ? 0 : checkedIdx;
  const presets = THRESHOLD_PRESETS.map((preset, i) => ({
    sec: preset.sec,
    label: preset.label,
    checked: i === checkedIdx,
    tabIndex: i === tabStopIdx ? 0 : -1,
    className: i === checkedIdx ? 'active' : '',
  }));

  // Roving-tabindex keyboard model: arrows move from the focused radio to the
  // next or previous preset, wrapping, and select it; focus follows.
  const onPresetKeyDown = (e) => {
    if (presetsDisabled) return;
    let step = 0;
    if (e.key === 'ArrowRight' || e.key === 'ArrowDown') step = 1;
    else if (e.key === 'ArrowLeft' || e.key === 'ArrowUp') step = -1;
    if (step === 0) return;
    e.preventDefault();
    const n = THRESHOLD_PRESETS.length;
    const focusedIdx = radioRefs.current.indexOf(e.target);
    const from = focusedIdx === -1 ? tabStopIdx : focusedIdx;
    const next = (from + step + n) % n;
    radioRefs.current[next]?.focus();
    commit('restoredAfterSec', THRESHOLD_PRESETS[next].sec);
  };

  const toggleBlock = () => commit('noPeersBlock', !blockOn);
  const toggleTone = () => commit('restoredTone', !toneOn);
  const previewNoPeers = () => onPreview(LINK_CUE.NO_PEERS);
  const previewRestored = () => onPreview(LINK_CUE.RESTORED);

  return (
    <div className="lat-panel">
      <div className="panel-head"><h3>Link Alerts</h3></div>

      {loading && <div className="comms-device-audio-empty">Loading…</div>}

      {error && <div className="lat-alert crit">Link alerts unavailable — request failed.</div>}

      {ready && (
        <>
          {suppressed && (
            <div className="lat-alert warn">{suppressedWhy}</div>
          )}

          <div className="kv">
            <span className="k">Mesh link</span>
            <span className={`v ${linkRow.tone}`}>{linkRow.text}</span>
          </div>
          <div className="kv">
            <span className="k">Last outage</span>
            <span className="v">{lastOutage}</span>
          </div>

          <div className="comms-link-row">
            <button
              type="button"
              className={`lat-toggle${blockOn ? ' on' : ''}`}
              aria-pressed={blockOn}
              disabled={suppressed}
              onClick={toggleBlock}
            >
              <span className="track"><span className="thumb"></span></span>
              <span className="label">Block PTT when isolated</span>
            </button>
            <button type="button" className="lat-btn ghost sm" onClick={previewNoPeers}>
              ▶ Preview
            </button>
          </div>
          <p className="lat-hint comms-link-hint">
            When no mesh node has been heard for {peerTimeoutSec} s, PTT plays a low triple tone and sends nothing.
          </p>

          <div className="comms-link-row">
            <button
              type="button"
              className={`lat-toggle${toneOn ? ' on' : ''}`}
              aria-pressed={toneOn}
              disabled={suppressed}
              onClick={toggleTone}
            >
              <span className="track"><span className="thumb"></span></span>
              <span className="label">Link restored tone</span>
            </button>
            <button type="button" className="lat-btn ghost sm" onClick={previewRestored}>
              ▶ Preview
            </button>
          </div>
          <p className="lat-hint comms-link-hint">
            Plays a rising tone when a node is heard again after an outage of at least:
          </p>

          <div
            className="lat-seg"
            role="radiogroup"
            aria-label="Restore after outage of"
            onKeyDown={onPresetKeyDown}
          >
            {presets.map((preset, i) => (
              <button
                key={preset.sec}
                ref={(el) => { radioRefs.current[i] = el; }}
                type="button"
                role="radio"
                aria-checked={preset.checked}
                tabIndex={preset.tabIndex}
                className={preset.className}
                disabled={presetsDisabled}
                onClick={() => commit('restoredAfterSec', preset.sec)}
              >
                {preset.label}
              </button>
            ))}
          </div>
        </>
      )}
    </div>
  );
}
