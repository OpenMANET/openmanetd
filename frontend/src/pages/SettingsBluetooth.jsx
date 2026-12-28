import { useState, useRef, useCallback, useEffect } from 'react';
import { Code } from '@connectrpc/connect';
import { BluetoothAction as Action, fetchBluetoothStatus, executeBluetoothAction, updateBluetoothPreferences } from '../services/bluetoothApi.js';
import { useVisibleInterval } from '../hooks/useVisibleInterval.js';
import Stepper from '../components/Stepper.jsx';
import ToggleRow from '../components/ToggleRow.jsx';
import './SettingsBluetooth.css';

const scanLabel = 'Scanning for PTT devices';
const offLabel = 'Turning Bluetooth off';
const STEPS = ['Turn on', 'Pair PTT', 'Test', 'In use'];

export default function SettingsBluetooth() {
  const [status, setStatus] = useState(null);
  const [failure, setFailure] = useState(null);
  const [statusUnavailable, setStatusUnavailable] = useState(false);
  const [busy, setBusy] = useState('');
  const [controller, setController] = useState('');
  const [notice, setNotice] = useState('');
  const poll = useRef(null);
  const operation = useRef(null);

  const refresh = useCallback(async () => {
    if (poll.current) return;
    const request = new AbortController();
    poll.current = request;
    try {
      const next = await fetchBluetoothStatus(request.signal);
      if (!request.signal.aborted) {
        setStatus(next);
        setStatusUnavailable(false);
        setFailure((current) => current?.confirmed?.(next) ? null : current);
      }
    } catch {
      if (!request.signal.aborted) setStatusUnavailable(true);
    } finally {
      if (poll.current === request) poll.current = null;
    }
  }, []);

  useVisibleInterval(refresh, status?.ready && !status.active && !busy && !statusUnavailable ? 500 : status?.enabled ? 2000 : 5000);
  useEffect(() => () => {
    poll.current?.abort();
    poll.current = null;
    operation.current?.abort();
  }, []);

  async function run(label, task, confirmed) {
    operation.current?.abort();
    const request = new AbortController();
    operation.current = request;
    setBusy(label);
    setFailure(null);
    setNotice('');
    try {
      await task(request.signal);
    } catch (err) {
      if (!request.signal.aborted) {
        const message = err.rawMessage || err.message || 'Bluetooth action failed.';
        const uncertain = err.code === Code.DeadlineExceeded || err.code === Code.Unavailable || /timed out|deadline exceeded/i.test(message);
        setFailure({ message, uncertain, confirmed });
      }
    } finally {
      if (operation.current === request && !request.signal.aborted) {
        poll.current?.abort();
        poll.current = null;
        await refresh();
        if (operation.current === request && !request.signal.aborted) {
          operation.current = null;
          setBusy('');
        }
      }
    }
  }

  const controllers = status?.controllers || [];
  const available = status?.available === true;
  const enabled = status?.enabled === true;
  const active = status?.active === true;
  const ready = status?.ready === true;
  const saved = Boolean(status?.savedDeviceAddress);
  // Transmission needs both: the operator's go-ahead and a verified link. After
  // a startup reconnect or a dropped link the go-ahead outlives the link.
  const inUse = active && ready;
  const linkDown = active && !ready;
  const selectedController = controllers.some((item) => item.path === controller) ? controller : controllers[0]?.path || '';
  // The browser's choice only matters while Bluetooth is off. Once it is on,
  // the node says which adapter is powered (a startup reconnect may have
  // picked another one).
  const poweredController = enabled ? controllers.find((item) => item.powered)?.path : '';
  const currentController = poweredController || selectedController;
  const devices = (status?.accessories || []).filter((item) => item.supported && item.controllerPath === currentController);
  const working = busy !== '';
  const controlsBlocked = working || statusUnavailable;
  const selected = (status?.accessories || []).find((item) => item.path === status?.selectedDevicePath);
  const selectedName = selected?.name || status?.savedDeviceName || 'Bluetooth PTT';
  const pairing = enabled && !status?.connectionAllowed ? 'Disconnected' : 'Setup';
  // The saved PTT has its own row once it is connected, including while its
  // audio and buttons are still coming up; listing it again would offer a
  // Connect button that restarts setup.
  const found = devices.filter((device) => !(saved && device.path === status.selectedDevicePath && (ready || device.connected)));
  const canChoosePTT = found.length > 0;
  const preparingAudio = status?.connectionAllowed && selected?.connected && !status.ready;
  const progress = busy === scanLabel && canChoosePTT
    ? 'PTT found. Choose it below to continue.'
    : busy ? `${busy}…` : preparingAudio && !statusUnavailable ? 'PTT connected. Getting audio and buttons ready…' : '';
  const stateLabel = statusUnavailable ? 'Checking status' : !available ? 'Unavailable' : !enabled ? 'Off' : inUse ? 'In use' : linkDown ? 'Link not ready' : ready ? 'Ready to test' : pairing;
  const error = !working ? failure : null;
  const begin = () => run('Starting setup', async (signal) => {
    await executeBluetoothAction(Action.BEGIN_SETUP, { controllerPath: currentController }, signal);
    await refresh();
    if (signal.aborted) return;
    setBusy(scanLabel);
    await executeBluetoothAction(Action.DISCOVER, {}, signal);
  });
  const action = (value, label, fields, confirmed) => run(label, (signal) => executeBluetoothAction(value, fields, signal), confirmed);
  const off = () => action(Action.OFF, offLabel);
  const connect = (device) => action(Action.CONNECT, device.paired ? 'Connecting PTT' : 'Pairing PTT',
    { devicePath: device.path }, (next) => next?.ready && next.selectedDevicePath === device.path);
  const toggleBoot = () => run('Saving startup preference', (signal) => updateBluetoothPreferences(!status.autoEnable, signal));
  const testTone = () => run('Playing test tone', async (signal) => {
    await executeBluetoothAction(Action.TEST_TONE, {}, signal);
    if (!signal.aborted) setNotice('Listen for a tone from the PTT speaker.');
  });

  const forget = () => action(Action.FORGET, 'Forgetting PTT', undefined, (next) => next && !next.savedDeviceAddress);
  const disconnect = () => action(Action.DISCONNECT, 'Disconnecting');
  const activate = () => action(Action.ACTIVATE, 'Activating PTT', undefined, (next) => next?.active);
  const scan = status?.connectionAllowed ? () => action(Action.DISCOVER, scanLabel) : begin;

  const audioOk = status?.audioReady === true && status?.hfpReady === true;
  const buttonsOk = status?.buttonsReady === true;
  const pressed = status?.buttonPressed === true;
  const checksReady = (audioOk ? 1 : 0) + (buttonsOk ? 1 : 0);
  const step = inUse ? 3 : ready ? 2 : enabled ? 1 : 0;
  const chipTone = statusUnavailable || linkDown ? 'warn' : inUse ? 'ok' : enabled && available ? '' : 'muted';
  const chipClass = `lat-chip ${chipTone}`.trim();
  const showOff = available && (enabled || working);
  const adapter = controllers.find((item) => item.path === currentController);
  const adapterName = adapter?.name || adapter?.address || '';
  const noneFound = enabled && devices.length === 0;
  const guidance = inUse ? 'PTT in use. Hold PTT to speak to the selected talk group.'
    : linkDown ? 'This PTT is set for use, but its link is not ready. Transmission is blocked until audio and buttons are ready.'
    : ready ? 'PTT connected. Press and release PTT, play a test tone, then choose Use this PTT.'
      : enabled ? 'Choose your PTT below. Scanning stops after 20 seconds.'
        : 'Bluetooth is off. It stays off until you start setup.';
  const showStale = statusUnavailable && !working;
  const showError = error && !statusUnavailable;
  const showGuidance = !showStale && !showError && (!progress || linkDown);
  const guidanceTone = inUse ? ' ok' : linkDown ? ' warn' : '';
  const linkHint = inUse ? '' : linkDown ? 'Waiting for the PTT link. Transmission stays blocked until both checks are ready.' : saved || ready
    ? 'Press and release PTT to see the indicator change, then play a tone. Testing does not transmit voice to the mesh.'
    : 'Connect a PTT to run the checks.';

  return (
    <>
      <div className="lat-view-header">
        <div><h2>Bluetooth</h2><div className="crumb">Settings / Bluetooth PTT accessory</div></div>
        <div className="lat-view-toolbar">
          <span className={chipClass}>{enabled && available ? <span className="dot" /> : null}{stateLabel}</span>
          {showOff ? <button type="button" className="lat-btn danger" onClick={off} disabled={busy === offLabel}>Bluetooth off</button> : null}
        </div>
      </div>
      <div className="lat-body grid-2x">
        {!status ? (
          <section className="lat-panel col-span-all">
            <div className="panel-head"><h3>Bluetooth hardware</h3></div>
            {showStale ? <div className="lat-alert warn" role="status">Waiting for the radio to respond. Bluetooth status may be out of date.</div> : null}
            <div className="lat-empty" role="status">Loading Bluetooth status…</div>
            <div className="lat-btnrow"><button type="button" className="lat-btn" onClick={refresh}>Retry</button></div>
          </section>
        ) : null}

        {status && !available ? (
          <section className="lat-panel col-span-all">
            <div className="panel-head"><h3>Bluetooth adapter</h3></div>
            <div className="lat-alert warn" role="status">No Bluetooth controller found</div>
            <div className="lat-hint">Some CM4 modules do not include Bluetooth. Connect a supported USB Bluetooth adapter to use a Bluetooth PTT. Detecting an adapter does not turn its radio on.</div>
          </section>
        ) : null}

        {available ? (
          <section className="lat-panel col-span-all">
            <Stepper steps={STEPS} currentIndex={step} labelsOnMobile />
            {showStale ? <div className="lat-alert warn" role="status">Waiting for the radio to respond. Bluetooth status may be out of date.</div> : null}
            {showError && error.uncertain ? <div className="lat-alert warn" role="status">The radio did not confirm that action. Check the status below before trying again.</div> : null}
            {showError && !error.uncertain ? <div className="lat-alert crit" role="alert">{error.message}</div> : null}
            {progress ? <div className="lat-alert" role="status">{progress}</div> : null}
            {showGuidance ? <div className={`lat-alert${guidanceTone}`} role="status">{guidance}</div> : null}
          </section>
        ) : null}

        {available ? (
          <section className="lat-panel bluetooth-device-panel">
            <div className="panel-head">
              <h3>PTT device</h3>
              {enabled ? <div className="actions"><button type="button" disabled={controlsBlocked} onClick={scan}>Scan again</button></div> : null}
            </div>

            {controllers.length > 1 ? (
              <div className="lat-field">
                <label htmlFor="bluetooth-controller">Bluetooth adapter</label>
                <select id="bluetooth-controller" className="lat-select" value={currentController} disabled={enabled || working} onChange={(event) => setController(event.target.value)}>
                  {controllers.map((item) => <option key={item.path} value={item.path}>{item.name || item.address}</option>)}
                </select>
              </div>
            ) : null}

            {saved ? (
              <div className={`lat-device${ready ? ' selected' : ''}`}>
                <div className="lat-device-id">
                  <span className="lat-device-name">{selectedName}</span>
                  <span className="lat-device-addr">{status.savedDeviceAddress}</span>
                </div>
                <div className="lat-device-actions">
                  {ready ? <span className="lat-chip ok"><span className="dot" />Connected</span> : <span className="lat-chip muted">Saved PTT</span>}
                  {status.connectionAllowed ? <button type="button" className="lat-btn" disabled={controlsBlocked} onClick={disconnect}>Disconnect</button> : null}
                  <button type="button" className="lat-btn danger" disabled={controlsBlocked} onClick={forget}>Forget PTT</button>
                </div>
              </div>
            ) : null}

            {enabled && adapterName ? <div className="kv"><span className="k">Adapter</span><span className="v">{adapterName}</span></div> : null}

            {!enabled ? (
              <>
                <ol className="lat-steps">
                  <li>Turn on the BS-22.</li>
                  <li>Double-press its power / side key quickly to enter pairing mode.</li>
                  <li>Start setup below, then pick the PTT from the list.</li>
                </ol>
                <div className="lat-btnrow">
                  <button type="button" className="lat-btn primary" disabled={controlsBlocked} onClick={begin}>Start Bluetooth setup</button>
                  <a className="lat-btn ghost" href="https://baofengtech.com/product/bs-22/" target="_blank" rel="noreferrer">BTECH pairing instructions</a>
                </div>
                <div className="lat-hint">A saved pairing is kept while Bluetooth is off.</div>
              </>
            ) : null}

            {enabled && found.length > 0 ? (
              <>
                <div className="lat-subhead">Found · {found.length}</div>
                {found.map((device) => (
                  <div className="lat-device" key={device.path}>
                    <div className="lat-device-id">
                      <span className="lat-device-name">{device.name}</span>
                      <span className="lat-device-addr">{device.address}</span>
                    </div>
                    <div className="lat-device-actions">
                      <span className={`lat-chip${device.paired ? ' ok' : ''}`}>{device.paired ? 'Paired' : 'New'}</span>
                      <button type="button" className={`lat-btn${device.paired ? '' : ' primary'}`} disabled={statusUnavailable || (working && busy !== scanLabel)} onClick={() => connect(device)}>
                        {device.paired ? 'Connect' : 'Pair and connect'}
                      </button>
                    </div>
                  </div>
                ))}
              </>
            ) : null}
            {noneFound ? <div className="lat-empty">No supported PTT devices found.</div> : null}
            {enabled && !ready ? <div className="lat-hint">Not listed? Check the PTT is in pairing mode and scan again.</div> : null}
            {status.connectionAllowed && !saved ? (
              <div className="lat-btnrow"><button type="button" className="lat-btn" disabled={controlsBlocked} onClick={disconnect}>Disconnect</button></div>
            ) : null}
          </section>
        ) : null}

        {available ? (
          <section className="lat-panel">
            <div className="panel-head">
              <h3>Link check</h3>
              <span className={`lat-chip ${checksReady === 2 ? 'ok' : 'muted'}`}>{checksReady === 2 ? '2 / 2 ready' : 'Waiting for PTT'}</span>
            </div>
            <div>
              <div className="lat-checkrow">
                <span><span className={`dot-i${audioOk ? ' ok' : ''}`} />PTT audio</span>
                <span className={`state${audioOk ? ' ok' : ''}`}>{audioOk ? 'Ready' : 'Waiting'}</span>
              </div>
              <div className="lat-checkrow">
                <span><span className={`dot-i${buttonsOk ? ' ok' : ''}`} />Button connection</span>
                <span className={`state${buttonsOk ? ' ok' : ''}`}>{buttonsOk ? 'Ready' : 'Waiting'}</span>
              </div>
              <div className="lat-checkrow" role="status">
                <span><span className={`dot-i${pressed ? ' ok' : ''}`} />PTT button</span>
                <span className={`state${pressed ? ' accent' : ''}`}>{pressed ? 'Pressed' : 'Released'}</span>
              </div>
            </div>
            {linkHint ? <div className="lat-hint">{linkHint}</div> : null}
            {notice ? <div className="lat-alert" role="status">{notice}</div> : null}
            <div className="lat-btnrow">
              <button type="button" className="lat-btn" disabled={controlsBlocked || !audioOk || pressed} onClick={testTone}>Play test tone</button>
              {!active ? <button type="button" className="lat-btn primary" disabled={controlsBlocked || !ready} onClick={activate}>Use this PTT</button> : null}
            </div>
          </section>
        ) : null}

        {available ? (
          <section className="lat-panel">
            <div className="panel-head"><h3>Startup</h3></div>
            <ToggleRow
              label="Enable and reconnect at startup"
              hint="Use this PTT turns this on. Bluetooth off turns it off."
              checked={status.autoEnable === true}
              disabled={controlsBlocked || !saved}
              onChange={toggleBoot}
            />
          </section>
        ) : null}
      </div>
    </>
  );
}
