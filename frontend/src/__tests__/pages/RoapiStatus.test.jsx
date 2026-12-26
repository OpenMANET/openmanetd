// =============================================================================
// RoapiStatus.test.jsx — the radio device line under the Radio over API switch
// =============================================================================

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen, act } from '@testing-library/react';

const fetchRoapiStatus = vi.fn();

vi.mock('../../services/roapiApi.js', () => ({
  fetchRoapiStatus: (...a) => fetchRoapiStatus(...a),
}));

import RoapiStatus from '../../pages/RoapiStatus.jsx';

const device = (overrides = {}) => ({
  connected: true, name: 'uvpro-gateway', version: '0.13.0', connectedForSec: 8040, ...overrides,
});

const line = () => screen.getByRole('group', { name: 'Radio over API device' });
const value = () => line().querySelector('.v').textContent;
const advance = (ms) => act(() => vi.advanceTimersByTimeAsync(ms));

describe('RoapiStatus', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    fetchRoapiStatus.mockReset();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it.each([
    [device(), 'uvpro-gateway 0.13.0, connected 2 h 14 min'],
    [device({ connectedForSec: 0 }), 'uvpro-gateway 0.13.0, connected 0 s'],
    [device({ connectedForSec: 45 }), 'uvpro-gateway 0.13.0, connected 45 s'],
    [device({ connectedForSec: 59 }), 'uvpro-gateway 0.13.0, connected 59 s'],
    [device({ name: 'gw', version: '', connectedForSec: 60 }), 'gw, connected 1 min'],
    [device({ connectedForSec: 3599 }), 'uvpro-gateway 0.13.0, connected 59 min'],
    [device({ connectedForSec: 3600 }), 'uvpro-gateway 0.13.0, connected 1 h 0 min'],
    [{ connected: false, name: '', version: '', connectedForSec: 0 }, 'None connected'],
    [null, 'Status unavailable'],
  ])('shows %o as "%s"', async (status, text) => {
    fetchRoapiStatus.mockResolvedValue(status);
    render(<RoapiStatus />);
    await advance(0);

    expect(value()).toBe(text);
    expect(line()).toHaveTextContent('Radio over API');
  });

  it('claims nothing before the first answer', () => {
    fetchRoapiStatus.mockReturnValue(new Promise(() => {}));
    render(<RoapiStatus />);

    expect(value()).toBe('Checking…');
  });

  it('renders the name of the device as text only', async () => {
    fetchRoapiStatus.mockResolvedValue(device({ name: '<img src=x>', version: '<b>1</b>' }));
    const { container } = render(<RoapiStatus />);
    await advance(0);

    expect(value()).toBe('<img src=x> <b>1</b>, connected 2 h 14 min');
    expect(container.querySelector('img, b')).toBeNull();
  });

  it('asks again every 5 s and keeps the focus where it is', async () => {
    fetchRoapiStatus
      .mockResolvedValueOnce({ connected: false, name: '', version: '', connectedForSec: 0 })
      .mockResolvedValue(device({ connectedForSec: 3 }));
    render(<><input aria-label="elsewhere" /><RoapiStatus /></>);
    screen.getByLabelText('elsewhere').focus();
    await advance(0);

    await advance(4999);
    expect(fetchRoapiStatus).toHaveBeenCalledTimes(1);
    expect(value()).toBe('None connected');

    await advance(1);
    expect(fetchRoapiStatus).toHaveBeenCalledTimes(2);
    expect(value()).toBe('uvpro-gateway 0.13.0, connected 3 s');
    expect(document.activeElement).toBe(screen.getByLabelText('elsewhere'));
  });

  // The duration changes by itself, so only the device itself is announced.
  it('announces the device but not the running time', async () => {
    fetchRoapiStatus.mockResolvedValue(device());
    const { container } = render(<RoapiStatus />);
    await advance(0);

    expect(container.querySelector('[aria-live="polite"]').textContent).toBe('uvpro-gateway 0.13.0');
  });

  const setVisibility = (state) => {
    vi.spyOn(document, 'visibilityState', 'get').mockReturnValue(state);
    act(() => { document.dispatchEvent(new Event('visibilitychange')); });
  };

  it('does not ask while the tab is hidden, and asks at once when it is shown', async () => {
    fetchRoapiStatus.mockResolvedValue(device());
    render(<RoapiStatus />);
    await advance(0);

    setVisibility('hidden');
    await advance(20000);
    expect(fetchRoapiStatus).toHaveBeenCalledTimes(1);

    setVisibility('visible');
    expect(fetchRoapiStatus).toHaveBeenCalledTimes(2);
  });

  // Hiding and showing the tab asks again while a request may still be under way.
  it('takes only the answer to the latest request', async () => {
    const answers = [];
    fetchRoapiStatus.mockImplementation(() => new Promise((r) => { answers.push(r); }));
    render(<RoapiStatus />);
    setVisibility('hidden');
    setVisibility('visible');
    expect(answers).toHaveLength(2);

    answers[1](device({ name: 'new', version: '' }));
    await advance(0);
    answers[0](null);
    await advance(0);

    expect(value()).toBe('new, connected 2 h 14 min');
  });

  it('stops asking once it is gone', async () => {
    fetchRoapiStatus.mockResolvedValue(device());
    const { unmount } = render(<RoapiStatus />);
    await advance(0);
    unmount();
    await advance(20000);

    expect(fetchRoapiStatus).toHaveBeenCalledTimes(1);
  });
});
