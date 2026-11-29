// Derives the PTT button's texts and ring modifier from the press state.
// A blocked press (no mesh peers) wins over an active one.
export function pttDisplay({ blocked, active, activeCh, activeChName }) {
  if (blocked) {
    return { ringClass: ' blocked', buttonText: 'NO PEERS', label: 'NO PEERS · TX BLOCKED' };
  }
  if (active) {
    return {
      ringClass: ' tx',
      buttonText: 'TX · ON',
      label: `TRANSMITTING · CH ${activeCh} ${activeChName}`,
    };
  }
  return { ringClass: '', buttonText: 'TX · HOLD', label: 'TX · HOLD' };
}
