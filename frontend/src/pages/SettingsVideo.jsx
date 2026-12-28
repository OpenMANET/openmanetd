import { useEffect, useRef, useState } from 'react';
import { useVisibleInterval } from '../hooks/useVisibleInterval.js';
import DataTable from '../components/DataTable.jsx';
import ToggleRow from '../components/ToggleRow.jsx';
import { videoClient } from '../services/videoApi.js';
import './SettingsVideo.css';

const DASH = '—';
const DEFAULT_ADAPTIVE = { enabled: false, minKbps: 125, maxKbps: 1100 };
const TRANSPORTS = [{ value: 'srt', label: 'SRT' }, { value: 'rtsp', label: 'RTSP' }];
const TRANSFER_LABELS = { open: 'opened', close: 'closed' };

function formatBytes(value) {
  if (value == null) return DASH;
  const n = Number(value);
  if (!Number.isFinite(n)) return DASH;
  if (n < 1024) return `${n} B`;
  if (n < 1024 ** 2) return `${(n / 1024).toFixed(1)} KB`;
  if (n < 1024 ** 3) return `${(n / 1024 ** 2).toFixed(1)} MB`;
  return `${(n / 1024 ** 3).toFixed(2)} GB`;
}

// True when every option the page sent reads back the same from the node.
function sameOptions(sent, stored) {
  if (!stored) return false;
  return Object.keys(sent).every((key) => key.startsWith('$') || JSON.stringify(sent[key]) === JSON.stringify(stored[key]));
}

function formatRtt(value) {
  return value == null ? DASH : value.toFixed(1);
}

const CONNECTION_COLUMNS = [
  { key: 'state', label: 'State', render: (peer) => <><span className="dot-i ok" />{peer.state}</> },
  { key: 'path', label: 'Path', render: (peer) => peer.path },
  { key: 'remote', label: 'Remote', render: (peer) => peer.remoteAddr },
  { key: 'rtt', label: 'RTT', className: 'num', headerClass: 'num', render: (peer) => peer.rttMillis == null ? DASH : `${formatRtt(peer.rttMillis)} ms` },
  { key: 'buffer', label: 'Send buf', className: 'num', headerClass: 'num', render: (peer) => peer.sendBufferMillis == null ? DASH : `${peer.sendBufferMillis} ms` },
  { key: 'sent', label: 'Sent', className: 'num', headerClass: 'num', render: (peer) => formatBytes(peer.bytesSent) },
  { key: 'received', label: 'Received', className: 'num', headerClass: 'num', render: (peer) => formatBytes(peer.bytesReceived) },
];
const connectionKey = (peer) => peer.id;

// Read-only URL with a copy button. The clipboard API only exists on secure
// origins, and a mesh node is usually reached over plain HTTP, so fall back
// to selecting the field and copying the selection.
function CopyField({ id, label, value }) {
  const [copied, setCopied] = useState(false);
  const input = useRef(null);
  const timer = useRef(null);

  useEffect(() => () => clearTimeout(timer.current), []);

  // select() alone does not move focus, and the copy shortcut acts on the
  // focused element.
  function selectForCopy() {
    input.current?.focus();
    input.current?.select();
  }

  async function copy() {
    try {
      if (navigator.clipboard?.writeText) {
        await navigator.clipboard.writeText(value);
      } else {
        selectForCopy();
        if (!document.execCommand('copy')) return;
      }
    } catch {
      // Leave the URL focused and selected so Ctrl/Cmd+C still copies it.
      selectForCopy();
      return;
    }
    setCopied(true);
    clearTimeout(timer.current);
    timer.current = setTimeout(() => setCopied(false), 1500);
  }

  return (
    <div className="lat-field">
      <label htmlFor={id}>{label}</label>
      <div className="lat-copy">
        <input id={id} ref={input} className="lat-input" readOnly value={value} onFocus={(e) => e.target.select()} />
        <button type="button" className="lat-btn" aria-label={`Copy ${label}`} onClick={copy}>{copied ? 'Copied' : 'Copy'}</button>
      </div>
    </div>
  );
}

function TransferChip({ state }) {
  const open = state === 'open';
  const label = TRANSFER_LABELS[state];
  // Not live state: the node does not report whether a path is open.
  return (
    <span className={`lat-chip ${open ? 'ok' : 'muted'}`} title="Last action taken on this page, not live state">
      {label ? `Last: ${label}` : 'Unknown'}
    </span>
  );
}

export default function SettingsVideo() {
  const [settings, setSettings] = useState(null);
  const [draft, setDraft] = useState(null);
  const [loadError, setLoadError] = useState('');
  const [status, setStatus] = useState(null);
  const [statusError, setStatusError] = useState('');
  const [saveNote, setSaveNote] = useState(null);
  const [transferNote, setTransferNote] = useState(null);
  const [transfers, setTransfers] = useState({});
  const [busy, setBusy] = useState(false);
  const [source, setSource] = useState('');
  const polling = useRef(false);
  const transportRefs = useRef([]);

  useVisibleInterval(async () => {
    if (polling.current) return;
    polling.current = true;
    try { setStatus(await videoClient.getVideoStatus({})); setStatusError(''); }
    catch (err) { setStatusError(err.message); setStatus(null); }
    finally { polling.current = false; }
  }, 3000);

  useEffect(() => {
    let active = true;
    videoClient.getVideoSettings({}).then((data) => {
      if (active) { setSettings(data); setDraft(data.options); }
    }).catch((err) => { if (active) setLoadError(err.message); });
    return () => { active = false; };
  }, []);

  const connections = status?.connections ?? [];
  const liveAdaptive = status?.adaptive;
  const livePush = status?.push;
  const chips = status ? (
    <>
      <span className={`lat-chip ${connections.length ? 'ok' : 'muted'}`}>
        {connections.length ? <span className="dot" /> : null}{connections.length} connected
      </span>
      {liveAdaptive ? <span className="lat-chip"><span className="dot" />{liveAdaptive.kbps} kbit/s</span> : null}
      {livePush ? <span className={`lat-chip ${livePush.state === 'Sending' ? 'ok' : 'warn'}`}><span className="dot" />Push {livePush.state}</span> : null}
    </>
  ) : null;
  const header = (
    <div className="lat-view-header">
      <div><h2>Video</h2><div className="crumb">Settings / Camera, encoder and SRT transport</div></div>
      <div className="lat-view-toolbar">{chips}</div>
    </div>
  );

  if (!draft) {
    const loading = loadError
      ? <div className="lat-alert crit" role="alert">{loadError}</div>
      : <div className="lat-empty" role="status">Loading video settings…</div>;
    return <>{header}<div className="lat-body">{loading}</div></>;
  }

  const change = (key, value) => {
    setDraft((previous) => ({ ...previous, [key]: value }));
    setSaveNote(null);
  };

  async function save(event) {
    event.preventDefault();
    setBusy(true);
    setSaveNote(null);
    try {
      const { options: saved } = await videoClient.updateVideoSettings({ options: draft });
      setSettings((previous) => ({ ...previous, options: saved }));
      setDraft((current) => current === draft ? saved : current);
      setSaveNote({ text: 'Video settings saved.' });
    } catch (err) {
      // The node commits the settings before it reloads the video services, so
      // a failed save may still have been stored. Read back what it holds.
      let stored = null;
      try { stored = await videoClient.getVideoSettings({}); } catch { stored = null; }
      if (!stored) {
        setSaveNote({ text: `${err.message} Could not confirm whether the settings were saved.`, error: true });
      } else {
        setSettings(stored);
        if (sameOptions(draft, stored.options)) {
          // Stored, so nothing is unsaved unless the operator kept editing.
          setDraft((current) => current === draft ? stored.options : current);
          setSaveNote({ text: 'Video settings saved.', warning: err.message });
        } else {
          setSaveNote({ text: err.message, error: true });
        }
      }
    } finally {
      setBusy(false);
    }
  }

  // Roving-tabindex radio group, as in LinkAlertsPanel: one Tab stop, arrows
  // move focus to the next or previous option, wrapping, and select it.
  function onTransportKeyDown(event) {
    let step = 0;
    if (event.key === 'ArrowRight' || event.key === 'ArrowDown') step = 1;
    else if (event.key === 'ArrowLeft' || event.key === 'ArrowUp') step = -1;
    if (step === 0) return;
    event.preventDefault();
    const count = TRANSPORTS.length;
    const focused = transportRefs.current.indexOf(event.target);
    const next = ((focused === -1 ? transportTabStop : focused) + step + count) % count;
    transportRefs.current[next]?.focus();
    change('transport', TRANSPORTS[next].value);
  }

  function discard() {
    setDraft(settings.options);
    setSaveNote(null);
  }

  async function transfer(kind, action) {
    setBusy(true);
    setTransferNote(null);
    try {
      await videoClient.executeVideoTransfer({ kind, action, source });
      setTransfers((previous) => ({ ...previous, [kind]: action }));
      setTransferNote({ text: action === 'open' ? 'Transfer opened.' : 'Transfer closed.' });
    } catch (err) {
      setTransferNote({ text: err.message, error: true });
    } finally {
      setBusy(false);
    }
  }

  const host = window.location.hostname;
  const options = settings.options;
  const latencyQuery = options.latency ? `&latency=${options.latency * 1000}` : '';
  const srt = (action, path) => `srt://${host}:${settings.srtPort}?streamid=${action}:${path}${latencyQuery}`;
  const playback = options.transport === 'rtsp'
    ? `rtsp://${host}:${settings.rtspPort}/${settings.cameraPath}`
    : srt('read', settings.cameraPath);
  const adaptive = draft.adaptive ?? DEFAULT_ADAPTIVE;
  const transportIdx = TRANSPORTS.findIndex((item) => item.value === draft.transport);
  const transportTabStop = transportIdx === -1 ? 0 : transportIdx;
  const setAdaptive = (patch) => change('adaptive', { ...adaptive, ...patch });
  const dirty = JSON.stringify(draft) !== JSON.stringify(options);
  const hardwareLocked = settings.softwareAvailable ? draft.resolution === '1440p' : draft.hardwareAcceleration;
  const hardwareHint = settings.softwareAvailable
    ? 'Turn off to select 1440p. Select a lower resolution to turn it back on.'
    : 'Software H.264 encoding is unavailable on this image.';
  const savedOk = saveNote && !saveNote.error;
  const saveError = saveNote?.error ? saveNote.text : '';
  const saveWarning = saveNote?.warning ?? '';
  const showClean = !dirty && !savedOk;

  const savedAdaptive = options.adaptive;
  const span = savedAdaptive ? savedAdaptive.maxKbps - savedAdaptive.minKbps : 0;
  const adaptivePct = liveAdaptive && span > 0
    ? Math.min(100, Math.max(0, ((liveAdaptive.kbps - savedAdaptive.minKbps) / span) * 100))
    : null;
  const routes = Object.entries(liveAdaptive?.meshRoutes ?? {});
  const pushSending = livePush?.state === 'Sending';
  // A uint64 arrives as a BigInt, which React 18 renders as nothing.
  const retransmits = String(livePush?.retransmissions ?? 0);

  // Only a successful status read can say that something is not running.
  const statusPending = statusError
    ? <div className="lat-empty">Status unavailable.</div>
    : !status ? <div className="lat-empty" role="status">Loading…</div> : null;

  const connectionsBody = statusError
    ? <div className="lat-alert crit" role="alert">{statusError}</div>
    : !status
      ? <div className="lat-empty" role="status">Loading statistics…</div>
      : <DataTable ariaLabel="SRT connections" columns={CONNECTION_COLUMNS} rows={connections} rowKey={connectionKey} cardTitleKey="remote" emptyLabel="No active listener connections." />;

  return (
    <>
      {header}
      <div className="lat-body grid-3">
        <div className="lat-section">Configuration <span className="note">Saved together · applies the next time the camera starts</span></div>

        <form className="video-config" onSubmit={save}>
          <div className="video-config-panels">
          <section className="lat-panel">
            <div className="panel-head"><h3>Camera playback</h3></div>
            <div className="lat-field">
              <label id="video-transport-label">Preferred transport</label>
              <div className="lat-seg video-transport" role="radiogroup" aria-labelledby="video-transport-label" onKeyDown={onTransportKeyDown}>
                {TRANSPORTS.map((item, i) => (
                  <button key={item.value} ref={(el) => { transportRefs.current[i] = el; }} type="button" role="radio"
                    aria-checked={i === transportIdx} tabIndex={i === transportTabStop ? 0 : -1}
                    className={i === transportIdx ? 'active' : ''} onClick={() => change('transport', item.value)}>
                    {item.label}
                  </button>
                ))}
              </div>
            </div>
            <div className="lat-field">
              <label htmlFor="video-latency">SRT caller latency (ms)</label>
              <input id="video-latency" className="lat-input" type="number" min="20" max="8000" step="1" placeholder="Client default"
                value={draft.latency || ''} onChange={(e) => change('latency', Number(e.target.value))} />
              <span className="hint">20 – 8000 · blank uses the client default</span>
            </div>
            <CopyField id="video-playback-url" label="Camera playback URL" value={playback} />
            <ToggleRow label="Advertise camera via CoT"
              hint="Announces the saved playback transport. Turning this off stops future camera announcements."
              checked={draft.cameraCotEnabled ?? true} onChange={(value) => change('cameraCotEnabled', value)} />
          </section>

          <section className="lat-panel">
            <div className="panel-head"><h3>Local H.264 encoder</h3></div>
            <div className="lat-field">
              <label htmlFor="video-resolution">Resolution</label>
              <select id="video-resolution" className="lat-select" value={draft.resolution || 'current'} onChange={(e) => change('resolution', e.target.value)}>
                <option value="current">Keep current resolution</option>
                <option value="720p">1280 × 720</option>
                <option value="1080p">1920 × 1080</option>
                <option value="1440p" disabled={draft.hardwareAcceleration || !settings.softwareAvailable}>2560 × 1440 (CPU, up to 10 fps)</option>
              </select>
              <span className="hint">Applies to all viewers at the next camera start</span>
            </div>
            <ToggleRow label="Hardware acceleration" hint={hardwareHint}
              checked={draft.hardwareAcceleration === true} disabled={hardwareLocked}
              onChange={(value) => change('hardwareAcceleration', value)} />
            {draft.transport === 'srt' ? (
              <>
                <ToggleRow label="GhostNet adaptive bitrate"
                  hint="Follows the radio Batman selects for each viewer. The camera keeps the selected resolution."
                  checked={adaptive.enabled === true} onChange={(value) => setAdaptive({ enabled: value })} />
                {adaptive.enabled ? (
                  <div className="lat-sub">
                    <div className="lat-pair">
                      <div className="lat-field">
                        <label htmlFor="video-min-kbps">Minimum bitrate (kbit/s)</label>
                        <input id="video-min-kbps" className="lat-input" required type="number" min="1" max={adaptive.maxKbps}
                          value={adaptive.minKbps || ''} onChange={(e) => setAdaptive({ minKbps: Number(e.target.value) })} />
                      </div>
                      <div className="lat-field">
                        <label htmlFor="video-max-kbps">Maximum bitrate (kbit/s)</label>
                        <input id="video-max-kbps" className="lat-input" required type="number" min={adaptive.minKbps || 1} max="100000"
                          value={adaptive.maxKbps || ''} onChange={(e) => setAdaptive({ maxKbps: Number(e.target.value) })} />
                      </div>
                    </div>
                  </div>
                ) : null}
              </>
            ) : null}
          </section>

          <section className="lat-panel">
            <div className="panel-head"><h3>Outgoing push</h3></div>
            <ToggleRow label="Push video to a remote SRT listener" hint="This node dials out and sends the camera."
              checked={draft.push === true} onChange={(value) => change('push', value)} />
            {draft.push ? (
              <div className="lat-sub">
                <div className="lat-field">
                  <label htmlFor="video-push-path">Local camera path</label>
                  <input id="video-push-path" className="lat-input" value={draft.path} placeholder={settings.cameraPath} onChange={(e) => change('path', e.target.value)} />
                </div>
                <div className="lat-field">
                  <label htmlFor="video-push-destination">Remote publish URL</label>
                  <input id="video-push-destination" className="lat-input" required value={draft.destination}
                    placeholder="srt://host:8890?streamid=publish:srt-ingest" onChange={(e) => change('destination', e.target.value)} />
                </div>
              </div>
            ) : null}
          </section>
          </div>

          <div className={`lat-savebar${dirty ? ' dirty' : ''}`}>
            <div className="state" role="status">
              {savedOk ? <span className="ok">{saveNote.text}</span> : null}
              {saveError ? <span className="warn">Save failed</span> : null}
              {dirty ? <span className="warn">Unsaved changes</span> : null}
              {showClean ? <span>No unsaved changes</span> : null}
            </div>
            <div className="actions">
              <button type="button" className="lat-btn ghost" disabled={busy || !dirty} onClick={discard}>Discard</button>
              <button type="submit" className="lat-btn primary" disabled={busy}>Save video settings</button>
            </div>
          </div>
          {saveError ? <div className="lat-alert crit" role="alert">{saveError}</div> : null}
          {saveWarning ? <div className="lat-alert warn" role="alert">{saveWarning}</div> : null}
        </form>

        <div className="lat-section">Transfers <span className="note">Take effect immediately · close when MediaMTX restarts · chips show the last action taken here, not live state</span></div>
        {transferNote ? (
          <div className={`lat-alert lat-span-all${transferNote.error ? ' crit' : ''}`} role={transferNote.error ? 'alert' : 'status'}>{transferNote.text}</div>
        ) : null}

        <section className="lat-panel">
          <div className="panel-head"><h3>SRT ingest</h3><TransferChip state={transfers.ingest} /></div>
          <div className="lat-hint">Accept a publisher on this node.</div>
          <div className="lat-alert warn">Anyone who can reach a publishing port can send to the open path.</div>
          <CopyField id="video-ingest-publish" label="Encoder publish URL" value={srt('publish', 'srt-ingest')} />
          <CopyField id="video-ingest-playback" label="Ingest playback URL" value={srt('read', 'srt-ingest')} />
          <div className="lat-btnrow">
            <button type="button" className="lat-btn primary" disabled={busy} onClick={() => transfer('ingest', 'open')}>Open ingest</button>
            <button type="button" className="lat-btn" disabled={busy} onClick={() => transfer('ingest', 'close')}>Close ingest</button>
          </div>
        </section>

        <section className="lat-panel col-span-2">
          <div className="panel-head"><h3>SRT relay</h3><TransferChip state={transfers.relay} /></div>
          <div className="lat-hint">Pull from a remote SRT listener when a viewer connects.</div>
          <div className="lat-field">
            <label htmlFor="video-relay-source">Remote source URL</label>
            <input id="video-relay-source" className="lat-input" value={source} placeholder="srt://host:8890?streamid=read:rpicamera" onChange={(e) => setSource(e.target.value)} />
            <span className="hint">Required to open the relay</span>
          </div>
          <CopyField id="video-relay-playback" label="Relay playback URL" value={srt('read', 'srt-relay')} />
          <div className="lat-btnrow">
            <button type="button" className="lat-btn primary" disabled={busy || !source} onClick={() => transfer('relay', 'open')}>Open relay</button>
            <button type="button" className="lat-btn" disabled={busy} onClick={() => transfer('relay', 'close')}>Close relay</button>
          </div>
        </section>

        <div className="lat-section">Live status <span className="note">Updates every 3 s</span></div>

        <section className="lat-panel col-span-2">
          <div className="panel-head">
            <h3>SRT connections</h3>
            {connections.length ? <span className="lat-chip ok"><span className="dot" />{connections.length} active</span> : null}
          </div>
          {connectionsBody}
        </section>

        <section className="lat-panel">
          <div className="panel-head"><h3>Adaptive bitrate</h3></div>
          {statusPending}
          {status && !liveAdaptive ? <div className="lat-empty">Adaptive bitrate not running.</div> : null}
          {liveAdaptive ? (
            <>
              <div className="big-num">{liveAdaptive.kbps}<span className="unit">kbit/s target</span></div>
              {adaptivePct != null ? (
                <div className="pbar-row">
                  <span className="pbar-label">{savedAdaptive.minKbps}</span>
                  <div className="pbar"><span style={{ width: `${adaptivePct}%` }} /></div>
                  <span className="pbar-val">{savedAdaptive.maxKbps}</span>
                </div>
              ) : null}
              <div className="kv"><span className="k">Decision</span><span className="v">{liveAdaptive.reason}</span></div>
              {routes.map(([peer, hop]) => (
                <div className="kv" key={peer}><span className="k">{peer}</span><span className="v">{hop.hardIfname} via {hop.neighAddress}</span></div>
              ))}
            </>
          ) : null}
        </section>

        <section className="lat-panel col-span-all">
          <div className="panel-head">
            <h3>Outgoing push</h3>
            {livePush ? <span className={`lat-chip ${pushSending ? 'ok' : 'warn'}`}><span className="dot" />{livePush.state}</span> : null}
          </div>
          {statusPending}
          {status && !livePush ? <div className="lat-empty">No outgoing push.</div> : null}
          {livePush ? (
            <div className="video-stat-grid">
              <div>
                <div className="kv"><span className="k">Remote</span><span className="v">{livePush.remoteAddr}</span></div>
                {pushSending ? <div className="kv"><span className="k">RTT / buffer</span><span className="v">{formatRtt(livePush.rttMillis)} / {livePush.sendBufferMillis} ms</span></div> : null}
              </div>
              {pushSending ? (
                <div>
                  <div className="kv"><span className="k">Sent</span><span className="v">{formatBytes(livePush.bytesSent)}</span></div>
                  <div className="kv"><span className="k">Retransmits</span><span className="v">{retransmits} packets</span></div>
                </div>
              ) : null}
            </div>
          ) : null}
        </section>
      </div>
    </>
  );
}
