// =============================================================================
// StepNoHalowRadio.jsx — Error page when no supported mesh radio is detected
// =============================================================================
//
export default function StepNoHalowRadio({ onRetry }) {
  return (
    <div className="lat-body grid-3">
      <div className="lat-panel col-span-all" role="alert">
        <div className="panel-head">
          <h3>No Supported Mesh Radio</h3>
          <div className="actions">
            <button className="lat-btn primary" type="button" onClick={onRetry}>Check again</button>
          </div>
        </div>
        <div className="lat-alert crit">
          Setup needs a HaLow radio or a supported 2.4 GHz MT7915 or MT7916 radio.
        </div>
      </div>
    </div>
  );
}
