// =============================================================================
// ToggleRow.jsx — one boolean setting: label and hint on the left, switch on
// the right
// =============================================================================

import { useId } from 'react';

export default function ToggleRow({ label, hint, checked, disabled, onChange }) {
  const labelId = useId();
  const hintId = useId();
  const on = checked === true;

  return (
    <div className="lat-row">
      <div className="lat-row-text">
        <span className="lat-row-label" id={labelId}>{label}</span>
        {hint ? <span className="lat-hint" id={hintId}>{hint}</span> : null}
      </div>
      <button
        type="button"
        className={`lat-toggle${on ? ' on' : ''}`}
        role="switch"
        aria-checked={on}
        aria-labelledby={labelId}
        aria-describedby={hint ? hintId : undefined}
        disabled={disabled}
        onClick={() => onChange(!on)}
      >
        <span className="track"><span className="thumb" /></span>
        <span className="label">{on ? 'On' : 'Off'}</span>
      </button>
    </div>
  );
}
