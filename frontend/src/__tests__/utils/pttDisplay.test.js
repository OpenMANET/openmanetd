import { describe, it, expect } from 'vitest';
import { pttDisplay } from '../../utils/pttDisplay.js';

describe('PttDisplay', () => {
  const ch = { activeCh: 2, activeChName: 'OPS' };

  it('idle', () => {
    expect(pttDisplay({ blocked: false, active: false, ...ch })).toEqual({
      ringClass: '', buttonText: 'TX · HOLD', label: 'TX · HOLD',
    });
  });
  it('transmitting', () => {
    expect(pttDisplay({ blocked: false, active: true, ...ch })).toEqual({
      ringClass: ' tx', buttonText: 'TX · ON', label: 'TRANSMITTING · CH 2 OPS',
    });
  });
  it('blocked wins over active', () => {
    expect(pttDisplay({ blocked: true, active: true, ...ch })).toEqual({
      ringClass: ' blocked', buttonText: 'NO PEERS', label: 'NO PEERS · TX BLOCKED',
    });
  });
  it('blocked while not active', () => {
    expect(pttDisplay({ blocked: true, active: false, ...ch }).buttonText).toBe('NO PEERS');
  });
});
