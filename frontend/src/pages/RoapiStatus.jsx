// =============================================================================
// RoapiStatus.jsx — which radio device is connected over Radio over API
// =============================================================================
//
// One .kv row, polled every 5 s while it is on screen. Only the device itself
// is in the live region: the running time changes by itself, and a screen
// reader must not read it out every time. Nothing here takes the focus.

import { useState, useRef, useCallback } from 'react';
import { fetchRoapiStatus } from '../services/roapiApi.js';
import { useVisibleInterval } from '../hooks/useVisibleInterval.js';

const POLL_MS = 5000;

// Formats whole seconds as "45 s", "14 min" or "2 h 14 min".
function formatConnectedFor(sec) {
  if (sec < 60) return `${sec} s`;
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min} min`;
  return `${Math.floor(min / 60)} h ${min % 60} min`;
}

// status is undefined before the first answer and null after a failed poll.
function describeDevice(status) {
  if (status === undefined) return 'Checking…';
  if (status === null) return 'Status unavailable';
  if (!status.connected) return 'None connected';
  return [status.name, status.version].filter(Boolean).join(' ');
}

export default function RoapiStatus() {
  const [status, setStatus] = useState(undefined);

  const latestRef = useRef(0); // number of the newest request

  // Showing the tab again asks at once, while an older request may still be
  // under way, so only the newest request's answer counts.
  const poll = useCallback(async () => {
    const seq = ++latestRef.current;
    const next = await fetchRoapiStatus();
    if (seq === latestRef.current) setStatus(next);
  }, []);

  useVisibleInterval(poll, POLL_MS);

  const device = describeDevice(status);
  const since = status?.connected ? `, connected ${formatConnectedFor(status.connectedForSec)}` : '';

  return (
    <div className="kv" role="group" aria-label="Radio over API device">
      <span className="k">Radio over API</span>
      <span className="v">
        <span aria-live="polite">{device}</span>
        {since}
      </span>
    </div>
  );
}
