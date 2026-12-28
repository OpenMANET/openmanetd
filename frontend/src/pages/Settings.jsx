// =============================================================================
// Settings.jsx — Device settings page
// =============================================================================
// Rewritten for Lattice: section-nav header, multi-card grid, Lattice-styled
// inputs/toggles/buttons. Label copy is preserved so existing tests continue
// to assert against the same strings.

import React, { useState, useEffect, useCallback, useMemo, useRef } from 'react';
import { createClient } from "@connectrpc/connect";
import { transport } from "../services/connectClient.js";
import authFetch from "../services/authFetch.js";
import { DashboardService } from "../gen/openmanet/dashboard/v1/dashboard_service_pb.js";
import { QuickAction } from "../gen/openmanet/dashboard/v1/dashboard_pb.js";
import { CommsService } from "../gen/openmanet/comms/v1/comms_service_pb.js";
import { ControlSource } from "../gen/openmanet/comms/v1/config_pb.js";
import WhisperManager from "../components/WhisperManager.jsx";
import LatSelect from "../components/LatSelect.jsx";
import RoapiStatus from "./RoapiStatus.jsx";
import { useAuth } from '../contexts/useAuth.js';
import './Settings.css';

const dashboardClient = createClient(DashboardService, transport);
const commsClient = createClient(CommsService, transport);

function controlSourceToString(cs) {
  switch (cs) {
    case ControlSource.OPENVLM: return 'openvlm';
    case ControlSource.NANOPTT: return 'nanoptt';
    case ControlSource.BS22: return 'bs22';
    case ControlSource.BLUEALSA_XEVENT: return 'bluealsa_xevent';
    case ControlSource.ROIP: return 'roip';
    case ControlSource.NONE: return 'none';
    default:                    return 'web';
  }
}

function stringToControlSource(s) {
  switch (s) {
    case 'openvlm': return ControlSource.OPENVLM;
    case 'nanoptt': return ControlSource.NANOPTT;
    case 'bs22': return ControlSource.BS22;
    case 'bluealsa_xevent': return ControlSource.BLUEALSA_XEVENT;
    case 'roip': return ControlSource.ROIP;
    case 'none': return ControlSource.NONE;
    default:        return ControlSource.WEB;
  }
}

// The GetCommsConfig answer as the page's form fields.
function savedComms(resp) {
  return {
    comms_enabled: resp.commsEnabled,
    control_source: controlSourceToString(resp.controlSource),
    roapi_enabled: resp.roapiEnabled,
    roapi_available: resp.roapiAvailable,
    // Undefined from a node that does not know the setting.
    roapi_token_required: resp.roapiTokenRequired,
  };
}

// What the node holds now, or null when it cannot be read.
async function readSavedComms() {
  try {
    return savedComms(await commsClient.getCommsConfig({}));
  } catch {
    return null;
  }
}

const ROAPI_SOURCES = ['openvlm', 'nanoptt', 'none'];

// Whether the Radio over API switch can be used with the picked control source.
// The real rule is RoapiAvailable in internal/comms/device.go, and the node's
// roapi_available is its answer for the saved settings. This repeats only what a
// pick that is not saved yet needs. A saved source that would allow ROAPI but is
// reported unavailable means Bluetooth PTT is on, which no pick changes.
function roapiSelectable(picked, saved) {
  if (!ROAPI_SOURCES.includes(picked)) return false;
  // Undefined availability means the node could not be asked: go by the pick.
  return !ROAPI_SOURCES.includes(saved?.control_source) || saved.roapi_available !== false;
}

// What an update request leaves on the node, as far as it says, as form fields.
// before is the node's answer from just before the request. Availability depends
// on the source and on Bluetooth PTT, so it carries over only with the source.
function sentComms(req, before) {
  return {
    comms_enabled: req.enableComms,
    control_source: controlSourceToString(req.controlSource),
    roapi_enabled: req.roapiEnabled ?? before.roapiEnabled,
    roapi_available: req.controlSource === before.controlSource ? before.roapiAvailable : undefined,
    roapi_token_required: req.roapiTokenRequired ?? before.roapiTokenRequired,
  };
}

// Whether a node whose update failed may hold the request: it could not be
// asked (null), or it holds everything that was sent.
function mayHold(held, req) {
  if (held === null) return true;
  return held.comms_enabled === req.enableComms
    && held.control_source === controlSourceToString(req.controlSource)
    && (req.roapiEnabled === undefined || held.roapi_enabled === req.roapiEnabled)
    && (req.roapiTokenRequired === undefined || held.roapi_token_required === req.roapiTokenRequired);
}

// The message of one form, beside its button. The live region is always there,
// because a screen reader may not announce one that appears with its text.
function FormNotice({ notice }) {
  const ref = useRef(null);

  // On a phone the button can be at the bottom edge of the screen.
  useEffect(() => {
    if (notice) ref.current?.scrollIntoView?.({ block: 'nearest' });
  }, [notice]);

  return (
    <div ref={ref} className="settings-notice" role="status">
      {notice && <div className={`lat-alert ${notice.tone}`}>{notice.text}</div>}
    </div>
  );
}

// Simple YAML formatter for preview display (no external library needed).
function formatYaml(obj, indent) {
  if (!obj || typeof obj !== 'object') return '';
  const pad = '  '.repeat(indent);
  let out = '';
  for (const [key, val] of Object.entries(obj)) {
    if (val === null || val === undefined) {
      out += `${pad}${key}:\n`;
    } else if (Array.isArray(val)) {
      out += `${pad}${key}:\n`;
      val.forEach((item) => { out += `${pad}  - ${item}\n`; });
    } else if (typeof val === 'object') {
      out += `${pad}${key}:\n${formatYaml(val, indent + 1)}`;
    } else {
      out += `${pad}${key}: ${val}\n`;
    }
  }
  return out;
}

// Extra props go to the button, for toggles that need a role or a label.
function LatToggle({ checked, onChange, labelOn = 'On', labelOff = 'Off', className = '', ...props }) {
  return (
    <button
      {...props}
      type="button"
      className={`lat-toggle${checked ? ' on' : ''}${className ? ` ${className}` : ''}`}
      onClick={() => onChange(!checked)}
    >
      <span className="track"><span className="thumb" /></span>
      <span className="label">{checked ? labelOn : labelOff}</span>
    </button>
  );
}

export default function SettingsPage() {
  const { changePassword, authEnabled } = useAuth();
  const [hostname, setHostname] = useState('');
  const [originalHostname, setOriginalHostname] = useState('');
  const [config, setConfig] = useState({
    comms_enabled: true,
    control_source: 'web',
    debug: false,
  });
  const [originalConfig, setOriginalConfig] = useState(null);
  const [fullConfig, setFullConfig] = useState(null);
  const [showRaw, setShowRaw] = useState(false);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [restarting, setRestarting] = useState(false);
  const [error, setError] = useState(null);
  // { form: 'hostname' | 'service' | 'config', tone, text }, one at a time.
  const [notice, setNotice] = useState(null);
  // A failed update may have been saved by the node without comms starting, so
  // it must be possible to send it again even when the form matches the node.
  const [retry, setRetry] = useState(false);

  // Passphrase panel state.
  const [currentPw, setCurrentPw] = useState('');
  const [newPw, setNewPw] = useState('');
  const [confirmPw, setConfirmPw] = useState('');
  const [pwSaving, setPwSaving] = useState(false);
  const [pwError, setPwError] = useState(null);
  const [pwSuccess, setPwSuccess] = useState(null);

  const fetchSettings = useCallback(async () => {
    try {
      const results = await Promise.allSettled([
        authFetch('/api/settings/hostname').then(r => r.ok ? r.json() : Promise.reject(r.status)),
        authFetch('/api/settings/config').then(r => r.ok ? r.json() : Promise.reject(r.status)),
        commsClient.getCommsConfig({}),
      ]);

      if (results[0].status === 'fulfilled') {
        const h = results[0].value.hostname || results[0].value.name || '';
        setHostname(h);
        setOriginalHostname(h);
      }

      if (results[1].status === 'fulfilled') {
        setFullConfig(results[1].value);
      }

      // Prefer live RPC status; fall back to YAML config if RPC failed.
      let cfg;
      if (results[2].status === 'fulfilled') {
        const commsResp = results[2].value;
        cfg = {
          ...savedComms(commsResp),
          debug: results[1].status === 'fulfilled' ? (results[1].value.comms?.debug ?? false) : false,
        };
      } else if (results[1].status === 'fulfilled') {
        const comms = results[1].value.comms || {};
        cfg = {
          comms_enabled: comms.enable ?? true,
          control_source: comms.controlSource ?? 'web',
          debug: comms.debug ?? false,
        };
      }

      if (cfg) {
        setConfig(cfg);
        setOriginalConfig(cfg);
      }

      setError(null);
    } catch (e) {
      setError('Failed to load settings: ' + e.message);
    } finally {
      setLoading(false);
    }
  }, []);

  useEffect(() => {
    // Fetch-on-mount: pull persisted config from the daemon to seed the form.
    // eslint-disable-next-line react-hooks/set-state-in-effect
    fetchSettings();
  }, [fetchSettings]);

  // Build a live YAML preview by merging current UI state into the full config.
  const liveYaml = useMemo(() => {
    if (!fullConfig) return '';
    const merged = JSON.parse(JSON.stringify(fullConfig));
    if (!merged.comms) merged.comms = {};
    merged.comms.enable = config.comms_enabled;
    merged.comms.controlSource = config.control_source;
    merged.comms.debug = config.debug;
    if (config.roapi_enabled || (merged.comms.roapi && config.roapi_enabled !== undefined)) {
      merged.comms.roapi = { ...merged.comms.roapi, enable: config.roapi_enabled };
    }
    if (config.roapi_token_required
      || (merged.comms.roapi?.requireToken !== undefined && config.roapi_token_required !== undefined)) {
      merged.comms.roapi = { ...merged.comms.roapi, requireToken: config.roapi_token_required };
    }
    return formatYaml(merged, 0);
  }, [fullConfig, config]);

  const clearMessages = () => { setError(null); setNotice(null); };

  const handleSaveHostname = async () => {
    clearMessages();
    setSaving(true);
    try {
      const res = await authFetch('/api/settings/hostname', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ hostname }),
      });
      if (!res.ok) throw new Error('HTTP ' + res.status);
      setOriginalHostname(hostname);
      setNotice({ form: 'hostname', tone: 'ok', text: 'Hostname saved.' });
    } catch (e) {
      setNotice({ form: 'hostname', tone: 'crit', text: 'Failed to save hostname: ' + e.message });
    } finally {
      setSaving(false);
    }
  };

  const handleSaveConfig = async () => {
    clearMessages();
    setSaving(true);
    try {
      const enableChanged = config.comms_enabled !== originalConfig?.comms_enabled;
      const sourceChanged = config.control_source !== originalConfig?.control_source;
      const debugChanged = config.debug !== originalConfig?.debug;
      const roapiChanged = config.roapi_enabled !== originalConfig?.roapi_enabled;
      const tokenChanged = config.roapi_token_required !== originalConfig?.roapi_token_required;
      let next = { ...config };
      let unread = false;

      // Takes the node's values into the form, except where the user edited it
      // while this save was running, or keepMine says to keep the choice.
      const takeIntoForm = (node, keepMine = () => false) => setConfig((c) => ({
        ...c,
        ...Object.fromEntries(Object.entries(node).filter(([k]) => c[k] === config[k] && !keepMine(k))),
      }));

      // Live-apply enable, control source and ROAPI via the comms RPC. The
      // handler persists to YAML and bounces only the comms subsystem — no
      // daemon restart needed.
      if (retry || enableChanged || sourceChanged || roapiChanged || tokenChanged) {
        // The RPC always writes enable and control source. Read them first, so
        // that one the user did not change goes back as the node has it now,
        // not as it was when this page loaded.
        const now = await commsClient.getCommsConfig({});
        const req = {
          enableComms: enableChanged ? config.comms_enabled : now.commsEnabled,
          controlSource: sourceChanged ? stringToControlSource(config.control_source) : now.controlSource,
        };
        // Left out means unchanged.
        if (roapiChanged) req.roapiEnabled = config.roapi_enabled;
        if (tokenChanged) req.roapiTokenRequired = config.roapi_token_required;

        try {
          await commsClient.updateCommsConfig(req);
        } catch (e) {
          // The node saves before it starts comms, so it may hold the request.
          const held = await readSavedComms();
          const node = held ?? sentComms(req, now);
          takeIntoForm(node, (k) => config[k] !== originalConfig?.[k]);
          // Without an answer, what the user changed counts as unknown: it equals
          // nothing, so the form's value is sent again, whichever way it is turned.
          // What the user did not change counts as what the node had just before,
          // so that the next save takes the node's value, not this page's old one.
          setOriginalConfig((o) => ({
            ...o,
            ...(held ?? {
              comms_enabled: enableChanged ? undefined : now.commsEnabled,
              control_source: sourceChanged ? undefined : controlSourceToString(now.controlSource),
              roapi_available: undefined,
              roapi_enabled: roapiChanged ? undefined : now.roapiEnabled,
              roapi_token_required: tokenChanged ? undefined : now.roapiTokenRequired,
            }),
          }));
          // Kept but not running, it has to be sent again. A request the node
          // did not take leaves an earlier kept one as it was.
          const kept = mayHold(held, req);
          setRetry((r) => r || kept);
          throw e;
        }
        setRetry(false);

        // Only the node knows whether ROAPI is available with what it saved.
        const held = await readSavedComms();
        unread = held === null;
        const node = held ?? sentComms(req, now);
        next = { ...next, ...node };
        takeIntoForm(node);
        // These are saved even if the debug write below fails.
        setOriginalConfig((o) => ({ ...next, debug: o.debug }));
      }

      // Debug has no live-apply path; written to YAML and takes effect
      // after a daemon restart.
      if (debugChanged) {
        const res = await authFetch('/api/settings/config', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({
            comms: {
              debug: config.debug,
            },
          }),
        });
        if (!res.ok) throw new Error('HTTP ' + res.status);
      }

      setOriginalConfig(next);
      if (unread) {
        setNotice({
          form: 'config',
          tone: 'warn',
          text: 'Configuration saved, but the settings could not be read back. '
            + 'Reload the page to see what the node holds.',
        });
      } else {
        setNotice({ form: 'config', tone: 'ok', text: 'Configuration saved.' });
      }
    } catch (e) {
      setNotice({ form: 'config', tone: 'crit', text: 'Failed to save config: ' + e.message });
    } finally {
      setSaving(false);
    }
  };

  const handleRestart = async () => {
    setRestarting(true);
    clearMessages();
    try {
      const resp = await dashboardClient.executeQuickAction({
        action: QuickAction.RESTART_OPENMANETD,
      });
      if (!resp.success) throw new Error(resp.message || 'action failed');
      setNotice({ form: 'service', tone: 'ok', text: 'openmanetd restart requested.' });
    } catch (e) {
      setNotice({ form: 'service', tone: 'crit', text: 'Failed to restart: ' + e.message });
    } finally {
      setTimeout(() => setRestarting(false), 2000);
    }
  };

  const handleChangePassword = async (e) => {
    e?.preventDefault?.();
    setPwError(null);
    setPwSuccess(null);

    if (!newPw) {
      setPwError('New passphrase is required.');
      return;
    }
    if (newPw !== confirmPw) {
      setPwError('Passphrases do not match.');
      return;
    }

    setPwSaving(true);
    try {
      await changePassword(currentPw, newPw);
      setPwSuccess('Passphrase updated.');
      setCurrentPw('');
      setNewPw('');
      setConfirmPw('');
    } catch (err) {
      setPwError(err?.message || 'Failed to change passphrase.');
    } finally {
      setPwSaving(false);
    }
  };

  if (loading) {
    return (
      <div className="settings-wrapper">
        <h2 className="settings-h2">Settings</h2>
        <div className="lat-panel settings-loading">
          <div className="spinner" />
          <div>Loading settings...</div>
        </div>
      </div>
    );
  }

  const hostnameChanged = hostname !== originalHostname;
  const configChanged = originalConfig && (
    config.comms_enabled !== originalConfig.comms_enabled ||
    config.control_source !== originalConfig.control_source ||
    config.roapi_enabled !== originalConfig.roapi_enabled ||
    config.roapi_token_required !== originalConfig.roapi_token_required ||
    config.debug !== originalConfig.debug
  );

  // Undefined when the node's comms settings could not be read.
  const roapiKnown = config.roapi_enabled !== undefined;
  const roapiUsable = roapiSelectable(config.control_source, originalConfig);
  // A node whose login is off asks for no token, whatever the setting says.
  const showTokenSwitch = authEnabled && roapiUsable
    && config.roapi_enabled === true
    && config.roapi_token_required !== undefined;
  const showRoapiStatus = roapiUsable
    && originalConfig?.roapi_enabled === true
    && originalConfig.roapi_available === true
    && originalConfig.comms_enabled === true;

  const noticeFor = (form) => (notice?.form === form ? notice : null);

  return (
    <div className="settings-wrapper">
      <div className="lat-topbar">
        <div className="node-id">
          SETTINGS
          <span className="ip">openmanetd</span>
        </div>
        {configChanged && (
          <div className="chips">
            <span className="lat-chip warn"><span className="dot" /> UNSAVED CHANGES</span>
          </div>
        )}
      </div>
      <div className="lat-view-header">
        <div>
          <h2>◇ Settings</h2>
          <div className="crumb">Hostname · Service · Configuration · Raw YAML</div>
        </div>
      </div>

      {error && <div className="settings-banner crit">{error}</div>}

      <div className="lat-body settings-grid">

        {/* Hostname */}
        <div className="lat-panel">
          <div className="panel-head"><h3>Hostname</h3></div>
          <div className="settings-row">
            <input
              className="lat-input"
              type="text"
              value={hostname}
              onChange={(e) => setHostname(e.target.value)}
              placeholder="device-hostname"
            />
            <button
              className="lat-btn primary"
              onClick={handleSaveHostname}
              disabled={saving || !hostnameChanged}
              type="button"
            >
              {saving ? 'Saving...' : 'Save'}
            </button>
            <FormNotice notice={noticeFor('hostname')} />
          </div>
        </div>

        {/* Service Control */}
        <div className="lat-panel">
          <div className="panel-head"><h3>Service Control</h3></div>
          <div className="settings-action">
            <button
              className="lat-btn danger solid"
              onClick={handleRestart}
              disabled={restarting}
              type="button"
            >
              {restarting ? 'Restarting...' : 'Restart openmanetd'}
            </button>
            <FormNotice notice={noticeFor('service')} />
          </div>
        </div>

        {/* Passphrase (operator account) */}
        {authEnabled && (
          <div className="lat-panel">
            <div className="panel-head"><h3>Passphrase</h3></div>
            <form className="settings-password-form" onSubmit={handleChangePassword}>
              <div className="lat-field">
                <label htmlFor="current-pw">Current Passphrase</label>
                <input
                  id="current-pw"
                  className="lat-input"
                  type="password"
                  autoComplete="current-password"
                  value={currentPw}
                  onChange={(e) => setCurrentPw(e.target.value)}
                  disabled={pwSaving}
                />
              </div>
              <div className="lat-field">
                <label htmlFor="new-pw">New Passphrase</label>
                <input
                  id="new-pw"
                  className="lat-input"
                  type="password"
                  autoComplete="new-password"
                  value={newPw}
                  onChange={(e) => setNewPw(e.target.value)}
                  disabled={pwSaving}
                />
              </div>
              <div className="lat-field">
                <label htmlFor="confirm-pw">Confirm New Passphrase</label>
                <input
                  id="confirm-pw"
                  className="lat-input"
                  type="password"
                  autoComplete="new-password"
                  value={confirmPw}
                  onChange={(e) => setConfirmPw(e.target.value)}
                  disabled={pwSaving}
                />
              </div>

              {pwError && <div className="lat-alert crit" role="alert">{pwError}</div>}
              {pwSuccess && <div className="lat-alert ok" role="status">{pwSuccess}</div>}

              <button
                type="submit"
                className="lat-btn primary"
                disabled={pwSaving || !newPw || !confirmPw}
              >
                {pwSaving ? 'Updating…' : 'Update Passphrase'}
              </button>
            </form>
          </div>
        )}

        {/* Whisper Speech-to-Text (its own card) */}
        <WhisperManager />

        {/* OpenMANETd Config */}
        <div className="lat-panel col-span-all">
          <div className="panel-head"><h3>OpenMANETd Configuration</h3></div>

          <div className="settings-config-grid">
            <div className="lat-field">
              <label>Comms Radio</label>
              <LatToggle
                checked={config.comms_enabled}
                onChange={(v) => setConfig(c => ({ ...c, comms_enabled: v }))}
                labelOn="Enabled"
                labelOff="Disabled"
              />
            </div>

            <div className="settings-source">
              <div className="lat-field">
                <label>Control Source</label>
                <LatSelect
                  ariaLabel="Control Source"
                  value={config.control_source}
                  onChange={(v) => setConfig(c => ({ ...c, control_source: v }))}
                  options={[
                    { value: 'openvlm', label: 'OpenVLM (default)' },
                    { value: 'web',     label: 'Web UI' },
                    { value: 'nanoptt', label: 'nanoPTT' },
                    { value: 'bs22', label: 'BTECH BS-22 (native Bluetooth)' },
                    { value: 'bluealsa_xevent', label: 'BlueALSA XEVENT (Bluetooth audio)' },
                    { value: 'roip', label: 'ROIP (wired radio bridge)' },
                    { value: 'none', label: 'None (no headset)' },
                  ]}
                />
              </div>

              {roapiKnown && (
                <div className="lat-field">
                  <label htmlFor="roapi-enabled">Radio over API</label>
                  <LatToggle
                    id="roapi-enabled"
                    className="settings-roapi-toggle"
                    role="switch"
                    aria-checked={config.roapi_enabled}
                    aria-describedby={roapiUsable ? undefined : 'roapi-unavailable'}
                    disabled={!roapiUsable}
                    checked={config.roapi_enabled}
                    onChange={(v) => setConfig(c => ({ ...c, roapi_enabled: v }))}
                  />
                  {!roapiUsable && (
                    <span id="roapi-unavailable" className="lat-hint">
                      Not available with this control source.
                    </span>
                  )}
                </div>
              )}

              {showTokenSwitch && (
                <div className="lat-field">
                  <label htmlFor="roapi-token-required">Require access token</label>
                  <LatToggle
                    id="roapi-token-required"
                    className="settings-roapi-toggle"
                    role="switch"
                    aria-checked={config.roapi_token_required}
                    aria-describedby="roapi-token-hint"
                    checked={config.roapi_token_required}
                    onChange={(v) => setConfig(c => ({ ...c, roapi_token_required: v }))}
                  />
                  <span id="roapi-token-hint" className="lat-hint">
                    {config.roapi_token_required
                      ? 'The device needs the token in roapi.token on the node.'
                      : 'Any device that can reach this node can connect and talk.'}
                  </span>
                </div>
              )}
            </div>

            <div className="lat-field">
              <label>Debug Mode</label>
              <LatToggle
                checked={config.debug}
                onChange={(v) => setConfig(c => ({ ...c, debug: v }))}
                labelOn="On"
                labelOff="Off"
              />
            </div>
          </div>

          <div className="settings-save-row">
            <button
              className="lat-btn primary"
              onClick={handleSaveConfig}
              disabled={saving || !(configChanged || retry)}
              type="button"
            >
              {saving ? 'Saving...' : 'Save Configuration'}
            </button>
            {configChanged && (
              <span className="settings-unsaved">Unsaved changes</span>
            )}
            <FormNotice notice={noticeFor('config')} />
          </div>
          {/* Last in the panel: its answer arrives late and can wrap to several
              lines, which above the message would push it under a phone's tab bar. */}
          {showRoapiStatus && <RoapiStatus />}
        </div>

        {/* Raw Config View */}
        <div className="lat-panel col-span-all">
          <button
            type="button"
            className="settings-raw-toggle"
            onClick={() => setShowRaw(!showRaw)}
          >
            <span className="settings-chevron">{showRaw ? '\u25BC' : '\u25B6'}</span>
            <h3>Raw Configuration (YAML)</h3>
          </button>
          {showRaw && (
            <pre className="settings-yaml">
              {liveYaml || 'No configuration data available.'}
            </pre>
          )}
        </div>
      </div>
    </div>
  );
}
