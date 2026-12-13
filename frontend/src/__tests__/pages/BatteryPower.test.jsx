// =============================================================================
// BatteryPower.test.jsx — Tests for Battery Power telemetry page
// =============================================================================

import { vi, describe, it, expect, beforeEach, afterEach } from 'vitest';
import { render, screen, fireEvent, waitFor, cleanup } from '@testing-library/react';
import BatteryPower from '../../pages/BatteryPower.jsx';
import { BatteryState, CCCVPhase } from '../../gen/openmanet/battery/v1/battery_pb.js';

const mockGetBatteryStatus = vi.fn();

vi.mock('@connectrpc/connect', () => ({
  createClient: () => ({
    getBatteryStatus: (...args) => mockGetBatteryStatus(...args),
  }),
}));

vi.mock('../../services/connectClient.js', () => ({
  transport: {},
}));

beforeEach(() => {
  mockGetBatteryStatus.mockReset();
  localStorage.clear();
  globalThis.ResizeObserver = class {
    observe() {}
    disconnect() {}
  };
  HTMLCanvasElement.prototype.getContext = vi.fn(() => ({
    scale: vi.fn(),
    clearRect: vi.fn(),
    fillText: vi.fn(),
    beginPath: vi.fn(),
    moveTo: vi.fn(),
    lineTo: vi.fn(),
    closePath: vi.fn(),
    stroke: vi.fn(),
    fill: vi.fn(),
    save: vi.fn(),
    restore: vi.fn(),
    setLineDash: vi.fn(),
    arc: vi.fn(),
  }));
});

afterEach(() => {
  cleanup();
});

function makeStatus(overrides = {}) {
  return {
    available: true,
    protocol: 'i2c',
    chargeProtocol: 'CCCV',
    cccvPhase: CCCVPhase.DISCHARGE,
    bus: '/dev/i2c-1',
    address: '0x41',
    sensor: 'INA219',
    voltageV: 12.25,
    shuntMv: -1.5,
    currentMa: -150,
    powerW: -1.84,
    percentage: 89.5,
    state: BatteryState.DISCHARGING,
    history: [
      {
        timestamp: { seconds: 1700000000, nanos: 0 },
        voltageV: 12.28,
        shuntMv: -1.4,
        currentMa: -140,
        powerW: -1.72,
        percentage: 90.0,
      },
      {
        timestamp: { seconds: 1700000002, nanos: 0 },
        voltageV: 12.25,
        shuntMv: -1.5,
        currentMa: -150,
        powerW: -1.84,
        percentage: 89.5,
      },
    ],
    error: '',
    ...overrides,
  };
}

describe('BatteryPower', () => {
  it('renders discharging telemetry and allows changing pack capacity up to 10000 mAh', async () => {
    mockGetBatteryStatus.mockResolvedValue(makeStatus());

    render(<BatteryPower />);

    await waitFor(() => {
      expect(screen.getByText('89.5%')).toBeTruthy();
    });

    expect(screen.getByText('12.25 V')).toBeTruthy();
    expect(screen.getByText('1.84 W')).toBeTruthy();
    expect(screen.getByText('I2C / CCCV')).toBeTruthy();
    expect(screen.getByText('Discharging')).toBeTruthy();

    const select = screen.getByLabelText('Pack Capacity');
    fireEvent.change(select, { target: { value: '10000' } });
    expect(localStorage.getItem('openmanet_battery_capacity_mah')).toBe('10000');
  });

  it('renders CC and CV charging phases', async () => {
    mockGetBatteryStatus.mockResolvedValue(
      makeStatus({
        state: BatteryState.CHARGING,
        cccvPhase: CCCVPhase.CV,
        currentMa: 200,
        voltageV: 12.5,
        percentage: 97.0,
      })
    );

    render(<BatteryPower />);

    await waitFor(() => {
      expect(screen.getByText('CV (Constant Voltage)')).toBeTruthy();
    });
    expect(screen.getByText('CV taper · est. to full')).toBeTruthy();
  });

  it('renders full state cleanly', async () => {
    mockGetBatteryStatus.mockResolvedValue(
      makeStatus({
        state: BatteryState.FULL,
        cccvPhase: CCCVPhase.FULL,
        currentMa: 0,
        voltageV: 12.6,
        percentage: 100.0,
      })
    );

    render(<BatteryPower />);

    await waitFor(() => {
      expect(screen.getByText('Full / Terminated')).toBeTruthy();
    });
    expect(screen.getByText('External power connected')).toBeTruthy();
  });

  it('renders unavailable message when no monitor is detected', async () => {
    mockGetBatteryStatus.mockResolvedValue({ available: false, error: 'no i2c bus' });

    render(<BatteryPower />);

    await waitFor(() => {
      expect(screen.getByText(/No battery monitor detected/i)).toBeTruthy();
    });
  });

  it('renders error alert when RPC fails', async () => {
    mockGetBatteryStatus.mockRejectedValue(new Error('rpc timeout'));

    render(<BatteryPower />);

    await waitFor(() => {
      expect(screen.getByText(/Unable to load battery telemetry: rpc timeout/i)).toBeTruthy();
    });
  });
});
