// =============================================================================
// BatteryPower.jsx — Battery Power monitoring page
// =============================================================================

import { useState, useRef, useMemo, useCallback, useEffect } from 'react';
import { createClient } from '@connectrpc/connect';
import { transport } from '../services/connectClient.js';
import { BatteryService } from '../gen/openmanet/battery/v1/battery_service_pb.js';
import { BatteryState, CCCVPhase } from '../gen/openmanet/battery/v1/battery_pb.js';
import { useVisibleInterval } from '../hooks/useVisibleInterval.js';
import './BatteryPower.css';

const batteryClient = createClient(BatteryService, transport);

const STATE_NAMES = {
  [BatteryState.CHARGING]: 'charging',
  [BatteryState.DISCHARGING]: 'discharging',
  [BatteryState.FULL]: 'full',
  [BatteryState.IDLE]: 'idle',
};

const CCCV_NAMES = {
  [CCCVPhase.CC]: 'cc',
  [CCCVPhase.CV]: 'cv',
  [CCCVPhase.FULL]: 'full',
  [CCCVPhase.DISCHARGE]: 'discharge',
  [CCCVPhase.STANDBY]: 'standby',
};

function protoTimestampToMs(ts) {
  if (!ts) return 0;
  return Number(ts.seconds ?? 0) * 1000 + Math.floor(Number(ts.nanos ?? 0) / 1e6);
}

const POLL_MS = 2000;
const CAPACITY_STORAGE_KEY = 'openmanet_battery_capacity_mah';
const CAPACITY_OPTIONS = [2000, 2600, 3000, 3500, 5000, 6000, 8000, 10000];

function formatDuration(minutes) {
  if (minutes == null || !Number.isFinite(minutes) || minutes <= 0) return '—';
  if (minutes >= 60 * 48) return '> 48h';
  const totalMins = Math.round(minutes);
  const h = Math.floor(totalMins / 60);
  const m = totalMins % 60;
  if (h === 0) return `${m}m`;
  return `${h}h ${m.toString().padStart(2, '0')}m`;
}

function formatTimeLabel(tsMs) {
  if (!tsMs) return '';
  const d = new Date(tsMs);
  return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit' });
}

function levelSeverity(pct) {
  if (pct == null) return 'accent';
  if (pct <= 15) return 'crit';
  if (pct <= 35) return 'warn';
  return 'ok';
}

function readToken(name, fallback) {
  if (typeof window === 'undefined') return fallback;
  const val = getComputedStyle(document.documentElement).getPropertyValue(name).trim();
  return val || fallback;
}

function BatteryChart({
  samples,
  valueKey,
  unit,
  colorToken,
  minBound,
  maxBound,
  zeroLine = false,
  decimals = 2,
}) {
  const [hoverIdx, setHoverIdx] = useState(null);
  const wrapRef = useRef(null);
  const canvasRef = useRef(null);

  useEffect(() => {
    const wrap = wrapRef.current;
    const canvas = canvasRef.current;
    if (!wrap || !canvas) return undefined;

    const draw = () => {
      const rect = wrap.getBoundingClientRect();
      const width = Math.max(240, Math.floor(rect.width));
      const height = Math.max(160, Math.floor(rect.height));
      const dpr = window.devicePixelRatio || 1;
      canvas.width = width * dpr;
      canvas.height = height * dpr;
      const ctx = canvas.getContext('2d');
      if (!ctx) return;
      ctx.scale(dpr, dpr);
      ctx.clearRect(0, 0, width, height);

      const strokeColor = readToken(colorToken, readToken('--accent', 'cyan'));
      const mutedColor = readToken('--muted', 'gray');
      const borderColor = readToken('--border', 'rgba(0, 229, 255, 0.14)');
      const textColor = readToken('--text', 'white');

      const padL = 48;
      const padR = 14;
      const padT = 14;
      const padB = 24;
      const plotW = width - padL - padR;
      const plotH = height - padT - padB;

      if (!samples || samples.length < 2) {
        ctx.fillStyle = mutedColor;
        ctx.font = '11px monospace';
        ctx.fillText('Collecting telemetry samples…', padL, height / 2);
        return;
      }

      const vals = samples.map((s) => Number(s[valueKey] ?? 0));
      let lo = minBound !== undefined ? minBound : Math.min(...vals);
      let hi = maxBound !== undefined ? maxBound : Math.max(...vals);
      if (hi - lo < 0.01) {
        lo -= 0.5;
        hi += 0.5;
      } else if (minBound === undefined && maxBound === undefined) {
        const pad = (hi - lo) * 0.12;
        lo -= pad;
        hi += pad;
      }
      const range = hi - lo || 1;

      const xAt = (i) => padL + (i / (samples.length - 1)) * plotW;
      const yAt = (v) => padT + plotH - ((v - lo) / range) * plotH;

      // Horizontal grid lines + Y labels
      ctx.strokeStyle = borderColor;
      ctx.lineWidth = 1;
      ctx.font = '10px monospace';
      ctx.fillStyle = mutedColor;
      ctx.textAlign = 'right';
      ctx.textBaseline = 'middle';

      const steps = 4;
      for (let i = 0; i <= steps; i++) {
        const frac = i / steps;
        const val = lo + (1 - frac) * range;
        const y = Math.round(padT + frac * plotH) + 0.5;
        ctx.beginPath();
        ctx.moveTo(padL, y);
        ctx.lineTo(padL + plotW, y);
        ctx.stroke();
        ctx.fillText(`${val.toFixed(decimals)}${unit}`, padL - 6, y);
      }

      // Optional zero reference line
      if (zeroLine && lo < 0 && hi > 0) {
        const zy = Math.round(yAt(0)) + 0.5;
        ctx.save();
        ctx.setLineDash([4, 4]);
        ctx.strokeStyle = textColor;
        ctx.globalAlpha = 0.25;
        ctx.beginPath();
        ctx.moveTo(padL, zy);
        ctx.lineTo(padL + plotW, zy);
        ctx.stroke();
        ctx.restore();
      }

      // Area fill
      ctx.save();
      ctx.beginPath();
      ctx.moveTo(xAt(0), padT + plotH);
      for (let i = 0; i < samples.length; i++) {
        ctx.lineTo(xAt(i), yAt(vals[i]));
      }
      ctx.lineTo(xAt(samples.length - 1), padT + plotH);
      ctx.closePath();
      ctx.fillStyle = strokeColor;
      ctx.globalAlpha = 0.12;
      ctx.fill();
      ctx.restore();

      // Line stroke
      ctx.beginPath();
      for (let i = 0; i < samples.length; i++) {
        const x = xAt(i);
        const y = yAt(vals[i]);
        if (i === 0) ctx.moveTo(x, y);
        else ctx.lineTo(x, y);
      }
      ctx.strokeStyle = strokeColor;
      ctx.lineWidth = 1.8;
      ctx.stroke();

      // X-axis time labels
      ctx.fillStyle = mutedColor;
      ctx.textBaseline = 'top';
      ctx.textAlign = 'left';
      ctx.fillText(formatTimeLabel(samples[0].ts_ms), padL, padT + plotH + 6);
      ctx.textAlign = 'right';
      ctx.fillText(formatTimeLabel(samples[samples.length - 1].ts_ms), padL + plotW, padT + plotH + 6);

      // Hover crosshair
      if (hoverIdx != null && hoverIdx >= 0 && hoverIdx < samples.length) {
        const hx = xAt(hoverIdx);
        const hy = yAt(vals[hoverIdx]);
        ctx.save();
        ctx.strokeStyle = strokeColor;
        ctx.globalAlpha = 0.55;
        ctx.setLineDash([3, 3]);
        ctx.beginPath();
        ctx.moveTo(hx, padT);
        ctx.lineTo(hx, padT + plotH);
        ctx.stroke();
        ctx.restore();

        ctx.beginPath();
        ctx.arc(hx, hy, 3.5, 0, Math.PI * 2);
        ctx.fillStyle = strokeColor;
        ctx.fill();
      }
    };

    draw();
    const ro = new ResizeObserver(draw);
    ro.observe(wrap);
    return () => ro.disconnect();
  }, [samples, valueKey, unit, colorToken, minBound, maxBound, zeroLine, decimals, hoverIdx]);

  const handleMouseMove = (e) => {
    const canvas = canvasRef.current;
    if (!canvas || !samples || samples.length < 2) return;
    const rect = canvas.getBoundingClientRect();
    const padL = 48;
    const padR = 14;
    const plotW = rect.width - padL - padR;
    const relX = e.clientX - rect.left - padL;
    const frac = Math.max(0, Math.min(1, relX / (plotW || 1)));
    setHoverIdx(Math.round(frac * (samples.length - 1)));
  };

  const hovered = hoverIdx != null && samples?.[hoverIdx] ? samples[hoverIdx] : null;

  return (
    <div className="battery-chart-wrap" ref={wrapRef}>
      <canvas
        ref={canvasRef}
        className="battery-chart-canvas"
        onMouseMove={handleMouseMove}
        onMouseLeave={() => setHoverIdx(null)}
      />
      {hovered && (
        <div className="battery-chart-tooltip">
          {formatTimeLabel(hovered.ts_ms)} · {Number(hovered[valueKey]).toFixed(decimals)} {unit}
        </div>
      )}
    </div>
  );
}

export default function BatteryPower() {
  const [data, setData] = useState(null);
  const [error, setError] = useState(null);
  const [capacityMah, setCapacityMah] = useState(() => {
    try {
      const saved = Number(localStorage.getItem(CAPACITY_STORAGE_KEY));
      return saved > 0 ? saved : 3000;
    } catch {
      return 3000;
    }
  });

  const fetchBattery = useCallback(async () => {
    try {
      const resp = await batteryClient.getBatteryStatus({});
      const history = (resp.history || []).map((s) => ({
        ts_ms: protoTimestampToMs(s.timestamp),
        voltage_v: s.voltageV ?? 0,
        shunt_mv: s.shuntMv ?? 0,
        current_ma: s.currentMa ?? 0,
        power_w: s.powerW ?? 0,
        percentage: s.percentage ?? 0,
      }));
      setData({
        available: Boolean(resp.available),
        protocol: resp.protocol || 'i2c',
        charge_protocol: resp.chargeProtocol || 'CCCV',
        cccv_phase: CCCV_NAMES[resp.cccvPhase] || '',
        bus: resp.bus || '/dev/i2c-1',
        address: resp.address || '0x41',
        sensor: resp.sensor || 'INA219',
        voltage_v: resp.voltageV ?? 0,
        shunt_mv: resp.shuntMv ?? 0,
        current_ma: resp.currentMa ?? 0,
        power_w: resp.powerW ?? 0,
        percentage: resp.percentage ?? 0,
        state: STATE_NAMES[resp.state] || 'unknown',
        history,
        error: resp.error || '',
      });
      setError(null);
    } catch (err) {
      setError(err.message || 'Failed to read battery telemetry');
    }
  }, []);

  useVisibleInterval(fetchBattery, POLL_MS);

  const stats = useMemo(() => {
    const history = data?.history || [];
    if (history.length === 0) return null;
    const volts = history.map((h) => h.voltage_v);
    const powers = history.map((h) => h.power_w);
    return {
      vMin: Math.min(...volts),
      vMax: Math.max(...volts),
      pAvg: powers.reduce((a, b) => a + b, 0) / powers.length,
    };
  }, [data]);

  const handleCapacityChange = (e) => {
    const val = Number(e.target.value);
    setCapacityMah(val);
    try {
      localStorage.setItem(CAPACITY_STORAGE_KEY, String(val));
    } catch {
      // ignore storage errors
    }
  };

  if (error && !data) {
    return (
      <div className="lat-body">
        <div className="lat-alert crit">Unable to load battery telemetry: {error}</div>
      </div>
    );
  }

  if (data && !data.available) {
    return (
      <div className="lat-body">
        <div className="lat-panel">
          <h3>Battery Power</h3>
          <div className="muted">
            No battery monitor detected on this radio ({data.error || 'telemetry unavailable'}).
          </div>
        </div>
      </div>
    );
  }

  const pct = data?.percentage ?? 0;
  const sev = levelSeverity(pct);
  const voltageV = data?.voltage_v ?? 0;
  const currentMa = data?.current_ma ?? 0;
  const powerW = data?.power_w ?? 0;
  const state = data?.state || 'unknown';
  const protocolLabel = (data?.protocol || 'i2c').toUpperCase();
  const chargeProtocol = data?.charge_protocol || 'CCCV';
  const cccvPhase = data?.cccv_phase || '';

  const cccvLabels = {
    cc: 'CC (Constant Current)',
    cv: 'CV (Constant Voltage)',
    full: 'Full / Terminated',
    discharge: 'Discharging',
    standby: 'Standby',
  };
  const cccvLabel = cccvLabels[cccvPhase] || state.toUpperCase();

  const remainingMah = (pct / 100) * capacityMah;
  let timeRemainingLabel;
  let timeSubLabel;

  if (state === 'charging') {
    const chargeCurrent = Math.max(currentMa, 1);
    const neededMah = Math.max(0, capacityMah - remainingMah);
    let minsToFull = currentMa > 20 ? (neededMah / chargeCurrent) * 60 : null;
    if (minsToFull != null && cccvPhase === 'cv') {
      // CV phase tapers current asymptotically; apply 1.35x taper factor
      minsToFull *= 1.35;
    }
    timeRemainingLabel = minsToFull != null ? formatDuration(minsToFull) : 'Charging';
    timeSubLabel =
      cccvPhase === 'cv'
        ? 'CV taper · est. to full'
        : cccvPhase === 'cc'
        ? 'CC bulk · est. to full'
        : 'External power connected';
  } else if (state === 'full') {
    timeRemainingLabel = 'Full';
    timeSubLabel = 'External power connected';
  } else if (Math.abs(currentMa) > 10) {
    const minsLeft = (remainingMah / Math.abs(currentMa)) * 60;
    timeRemainingLabel = formatDuration(minsLeft);
    timeSubLabel = `At ${Math.abs(currentMa).toFixed(0)} mA draw`;
  } else {
    timeRemainingLabel = 'Standby';
    timeSubLabel = 'Low / zero load';
  }

  const stateChipClass =
    state === 'charging' || state === 'full'
      ? 'ok'
      : sev === 'crit'
      ? 'crit'
      : sev === 'warn'
      ? 'warn'
      : 'accent';

  const history = data?.history || [];

  return (
    <>
      <div className="lat-view-header">
        <div>
          <h2>Battery Power</h2>
          <div className="crumb">
            {data ? `${protocolLabel} // ${data.bus} // ${data.address} // ${data.sensor}` : 'Connecting to battery telemetry…'}
          </div>
        </div>
        <div className="lat-view-toolbar">
          <span className={`lat-chip ${stateChipClass}`}>{state.toUpperCase()}</span>
          <div className="lat-field">
            <label htmlFor="battery-capacity-select">Pack Capacity</label>
            <select
              id="battery-capacity-select"
              className="lat-select"
              value={capacityMah}
              onChange={handleCapacityChange}
            >
              {CAPACITY_OPTIONS.map((cap) => (
                <option key={cap} value={cap}>
                  {cap} mAh
                </option>
              ))}
            </select>
          </div>
        </div>
      </div>

      <div className="lat-body">
        <div className="battery-kpi-grid">
          <div className="lat-panel">
            <div className="panel-head">
              <h3>Battery Remaining</h3>
            </div>
            <div className={`battery-kpi-value ${sev}`}>{pct.toFixed(1)}%</div>
            <div className="battery-bar-track">
              <div
                className={`battery-bar-fill ${sev === 'warn' || sev === 'crit' ? sev : ''}`}
                style={{ width: `${Math.max(0, Math.min(100, pct))}%` }}
              />
            </div>
            <div className="battery-kpi-sub">
              <span>~{(voltageV / 3).toFixed(2)} V / cell</span>
              <span>{Math.round(remainingMah)} mAh</span>
            </div>
          </div>

          <div className="lat-panel">
            <div className="panel-head">
              <h3>Est. Time Remaining</h3>
            </div>
            <div className={`battery-kpi-value ${state === 'charging' || state === 'full' ? 'ok' : sev}`}>
              {timeRemainingLabel}
            </div>
            <div className="battery-kpi-sub">
              <span>{timeSubLabel}</span>
              <span>{((remainingMah / 1000) * 11.1).toFixed(1)} Wh</span>
            </div>
          </div>

          <div className="lat-panel">
            <div className="panel-head">
              <h3>Pack Voltage</h3>
            </div>
            <div className="battery-kpi-value accent">{voltageV.toFixed(2)} V</div>
            <div className="battery-kpi-sub">
              <span>Min {stats ? stats.vMin.toFixed(2) : '—'} V</span>
              <span>Max {stats ? stats.vMax.toFixed(2) : '—'} V</span>
            </div>
          </div>

          <div className="lat-panel">
            <div className="panel-head">
              <h3>Power &amp; Current</h3>
            </div>
            <div className="battery-kpi-value">{Math.abs(powerW).toFixed(2)} W</div>
            <div className="battery-kpi-sub">
              <span>{currentMa >= 0 ? `+${currentMa.toFixed(0)}` : currentMa.toFixed(0)} mA</span>
              <span>Avg {stats ? Math.abs(stats.pAvg).toFixed(2) : '—'} W</span>
            </div>
          </div>
        </div>

        <div className="battery-charts-grid">
          <div className="lat-panel">
            <div className="panel-head">
              <h3>Pack Voltage History (V)</h3>
            </div>
            <BatteryChart
              samples={history}
              valueKey="voltage_v"
              unit="V"
              colorToken="--accent"
              minBound={9.0}
              maxBound={12.8}
              decimals={2}
            />
          </div>

          <div className="lat-panel">
            <div className="panel-head">
              <h3>Battery Charge History (%)</h3>
            </div>
            <BatteryChart
              samples={history}
              valueKey="percentage"
              unit="%"
              colorToken="--ok"
              minBound={0}
              maxBound={100}
              decimals={1}
            />
          </div>

          <div className="lat-panel">
            <div className="panel-head">
              <h3>Power Draw History (W)</h3>
            </div>
            <BatteryChart
              samples={history}
              valueKey="power_w"
              unit="W"
              colorToken="--warn"
              zeroLine
              decimals={2}
            />
          </div>

          <div className="lat-panel">
            <div className="panel-head">
              <h3>Current History (mA)</h3>
            </div>
            <BatteryChart
              samples={history}
              valueKey="current_ma"
              unit="mA"
              colorToken="--accent"
              zeroLine
              decimals={0}
            />
          </div>
        </div>

        <div className="lat-panel">
          <div className="panel-head">
            <h3>Hardware Telemetry</h3>
          </div>
          <div className="battery-hw-grid">
            <div className="kv">
              <span className="k">Protocol</span>
              <span className="v">{protocolLabel} / {chargeProtocol}</span>
            </div>
            <div className="kv">
              <span className="k">CCCV Phase</span>
              <span className="v">{cccvLabel}</span>
            </div>
            <div className="kv">
              <span className="k">Source</span>
              <span className="v">{data?.bus || '/dev/i2c-1'}</span>
            </div>
            <div className="kv">
              <span className="k">Address</span>
              <span className="v">{data?.address || '0x41'}</span>
            </div>
            <div className="kv">
              <span className="k">Sensor IC</span>
              <span className="v">{data?.sensor || 'INA219'}</span>
            </div>
            <div className="kv">
              <span className="k">Shunt Voltage</span>
              <span className="v">{data ? `${data.shunt_mv.toFixed(2)} mV` : '—'}</span>
            </div>
            <div className="kv">
              <span className="k">History Samples</span>
              <span className="v">{history.length}</span>
            </div>
          </div>
        </div>
      </div>
    </>
  );
}
