// =============================================================================
// LinkAlertsPanel.test.jsx — mesh link alert settings panel
// =============================================================================

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen, fireEvent, waitFor, act } from '@testing-library/react';
import React from 'react';

const fetchLinkAlerts = vi.fn();
const updateLinkAlerts = vi.fn();

vi.mock('../../services/commsApi.js', () => ({
  fetchLinkAlerts: (...a) => fetchLinkAlerts(...a),
  updateLinkAlerts: (...a) => updateLinkAlerts(...a),
}));

import LinkAlertsPanel from '../../pages/LinkAlertsPanel.jsx';
import { LINK_CUE } from '../../constants.js';
import { ControlSource } from '../../gen/openmanet/comms/v1/config_pb.js';

const NOW = 1700000000000;

function state(overrides = {}) {
  return {
    noPeersBlock: true,
    restoredTone: true,
    restoredAfterSec: 180,
    alertsSuppressed: false,
    peerTimeoutSec: 10,
    link: { status: 'connected', reachableNodes: 3, isolatedSinceMs: null, isolatedForSec: null, lastOutageSec: null },
    ...overrides,
  };
}

function renderPanel() {
  const onPreview = vi.fn();
  return { onPreview, ...render(<LinkAlertsPanel onPreview={onPreview} />) };
}

describe('LinkAlertsPanel', () => {
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.setSystemTime(NOW);
    fetchLinkAlerts.mockReset();
    updateLinkAlerts.mockReset();
  });

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('renders connected status, both toggles on, and 3 MIN selected', async () => {
    fetchLinkAlerts.mockResolvedValue(state({ link: { status: 'connected', reachableNodes: 3, isolatedSinceMs: null, isolatedForSec: null, lastOutageSec: 252 } }));
    const { container } = renderPanel();

    await waitFor(() => expect(screen.getByText('● CONNECTED · 3 NODES')).toBeTruthy());
    expect(container.querySelector('.v.ok')).toBeTruthy();
    expect(screen.getByText('4m 12s')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Block PTT when isolated' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByRole('button', { name: 'Link restored tone' })).toHaveAttribute('aria-pressed', 'true');
    expect(screen.getByRole('radio', { name: '3 MIN' })).toHaveAttribute('aria-checked', 'true');
    expect(screen.getByRole('radio', { name: '5 MIN' })).toHaveAttribute('aria-checked', 'false');
  });

  it('shows None since boot when there was no outage', async () => {
    fetchLinkAlerts.mockResolvedValue(state());
    renderPanel();
    await waitFor(() => expect(screen.getByText('None since boot')).toBeTruthy());
  });

  it('renders isolated status with elapsed time in crit', async () => {
    fetchLinkAlerts.mockResolvedValue(state({
      link: { status: 'isolated', reachableNodes: 0, isolatedSinceMs: NOW - 134000, isolatedForSec: 134, lastOutageSec: null },
    }));
    const { container } = renderPanel();

    await waitFor(() => expect(screen.getByText('● ISOLATED · 2m 14s')).toBeTruthy());
    expect(container.querySelector('.v.crit')).toBeTruthy();
  });

  it.each([10, 15])('names the %i s peer timeout in the block hint', async (sec) => {
    fetchLinkAlerts.mockResolvedValue(state({ peerTimeoutSec: sec }));
    renderPanel();

    await waitFor(() => expect(screen.getByText(
      `When no mesh node has been heard for ${sec} s, PTT plays a low triple tone and sends nothing.`,
    )).toBeTruthy());
  });

  it('shows isolated elapsed time from the device, not the browser clock', async () => {
    // An RTC-less node whose wall clock is an hour behind the browser: the
    // elapsed time must come from isolatedForSec (device monotonic clock).
    fetchLinkAlerts.mockResolvedValue(state({
      link: { status: 'isolated', reachableNodes: 0, isolatedSinceMs: NOW - 3600000 - 45000, isolatedForSec: 45, lastOutageSec: null },
    }));
    renderPanel();

    await waitFor(() => expect(screen.getByText('● ISOLATED · 45s')).toBeTruthy());
  });

  it('renders unknown status as muted', async () => {
    fetchLinkAlerts.mockResolvedValue(state({
      link: { status: 'unknown', reachableNodes: 0, isolatedSinceMs: null, isolatedForSec: null, lastOutageSec: null },
    }));
    const { container } = renderPanel();

    await waitFor(() => expect(screen.getByText('UNKNOWN')).toBeTruthy());
    expect(container.querySelector('.v.muted')).toBeTruthy();
  });

  it('toggling block calls updateLinkAlerts({ noPeersBlock: false }) and shows it off immediately', async () => {
    fetchLinkAlerts.mockResolvedValue(state());
    updateLinkAlerts.mockReturnValue(new Promise(() => {})); // never resolves
    renderPanel();

    const toggle = await screen.findByRole('button', { name: 'Block PTT when isolated' });
    fireEvent.click(toggle);

    expect(updateLinkAlerts).toHaveBeenCalledWith({ noPeersBlock: false });
    expect(toggle).toHaveAttribute('aria-pressed', 'false');
  });

  it('selecting 5 MIN calls updateLinkAlerts({ restoredAfterSec: 300 })', async () => {
    fetchLinkAlerts.mockResolvedValue(state());
    updateLinkAlerts.mockResolvedValue({ noPeersBlock: true, restoredTone: true, restoredAfterSec: 300 });
    renderPanel();

    fireEvent.click(await screen.findByRole('radio', { name: '5 MIN' }));

    expect(updateLinkAlerts).toHaveBeenCalledWith({ restoredAfterSec: 300 });
    await waitFor(() =>
      expect(screen.getByRole('radio', { name: '5 MIN' })).toHaveAttribute('aria-checked', 'true'));
  });

  it('disables the threshold radios when the restored tone is off', async () => {
    fetchLinkAlerts.mockResolvedValue(state({ restoredTone: false }));
    renderPanel();

    const radio = await screen.findByRole('radio', { name: '5 MIN' });
    expect(radio).toBeDisabled();
  });

  it('shows the ROIP alert and disables toggles when suppressed', async () => {
    fetchLinkAlerts.mockResolvedValue(state({ alertsSuppressed: true, controlSource: ControlSource.ROIP }));
    const { container } = renderPanel();

    await waitFor(() => expect(container.querySelector('.lat-alert.warn')).toBeTruthy());
    expect(screen.getByText('ROIP bridge: link alerts are off because the speaker output feeds the radio.')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Block PTT when isolated' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Link restored tone' })).toBeDisabled();
  });

  it('says that a node without a headset has no link alerts', async () => {
    fetchLinkAlerts.mockResolvedValue(state({ alertsSuppressed: true, controlSource: ControlSource.NONE }));
    renderPanel();

    await waitFor(() => expect(screen.getByText('Link alerts are off because this node has no headset.')).toBeTruthy());
    expect(screen.queryByText(/ROIP bridge/)).toBeNull();
    expect(screen.getByRole('button', { name: 'Block PTT when isolated' })).toBeDisabled();
    expect(screen.getByRole('button', { name: 'Link restored tone' })).toBeDisabled();
  });

  it('shows the crit alert when fetch fails', async () => {
    fetchLinkAlerts.mockResolvedValue(null);
    const { container } = renderPanel();

    await waitFor(() => expect(container.querySelector('.lat-alert.crit')).toBeTruthy());
    expect(screen.getByText('Link alerts unavailable — request failed.')).toBeTruthy();
  });

  it('shows Loading before the first response', () => {
    fetchLinkAlerts.mockReturnValue(new Promise(() => {}));
    renderPanel();
    expect(screen.getByText('Loading…')).toBeTruthy();
  });

  it('Preview buttons call onPreview with NO_PEERS and RESTORED', async () => {
    fetchLinkAlerts.mockResolvedValue(state());
    const { onPreview } = renderPanel();

    const previews = await screen.findAllByRole('button', { name: /Preview/ });
    expect(previews).toHaveLength(2);
    fireEvent.click(previews[0]);
    fireEvent.click(previews[1]);

    expect(onPreview).toHaveBeenNthCalledWith(1, LINK_CUE.NO_PEERS);
    expect(onPreview).toHaveBeenNthCalledWith(2, LINK_CUE.RESTORED);
  });

  describe('threshold radiogroup keyboard', () => {
    const radios = () => screen.getAllByRole('radio');

    it('uses a roving tabindex on the checked preset', async () => {
      fetchLinkAlerts.mockResolvedValue(state());
      renderPanel();
      await screen.findByRole('radio', { name: '3 MIN' });

      expect(radios().map((r) => r.getAttribute('tabindex'))).toEqual(['-1', '-1', '0', '-1', '-1', '-1']);
    });

    it('ArrowRight and ArrowDown select the next preset and move focus', async () => {
      fetchLinkAlerts.mockResolvedValue(state());
      updateLinkAlerts.mockImplementation(async (fields) => state(fields));
      renderPanel();
      const three = await screen.findByRole('radio', { name: '3 MIN' });

      fireEvent.keyDown(three, { key: 'ArrowRight' });

      expect(updateLinkAlerts).toHaveBeenCalledWith({ restoredAfterSec: 300 });
      expect(screen.getByRole('radio', { name: '5 MIN' })).toHaveFocus();
      expect(screen.getByRole('radio', { name: '5 MIN' })).toHaveAttribute('tabindex', '0');

      await act(async () => {});
      fireEvent.keyDown(screen.getByRole('radio', { name: '5 MIN' }), { key: 'ArrowDown' });
      expect(updateLinkAlerts).toHaveBeenLastCalledWith({ restoredAfterSec: 600 });
    });

    it('ArrowLeft and ArrowUp select the previous preset', async () => {
      fetchLinkAlerts.mockResolvedValue(state());
      updateLinkAlerts.mockImplementation(async (fields) => state(fields));
      renderPanel();
      const three = await screen.findByRole('radio', { name: '3 MIN' });

      fireEvent.keyDown(three, { key: 'ArrowLeft' });
      expect(updateLinkAlerts).toHaveBeenCalledWith({ restoredAfterSec: 120 });
      expect(screen.getByRole('radio', { name: '2 MIN' })).toHaveFocus();

      await act(async () => {});
      fireEvent.keyDown(screen.getByRole('radio', { name: '2 MIN' }), { key: 'ArrowUp' });
      expect(updateLinkAlerts).toHaveBeenLastCalledWith({ restoredAfterSec: 60 });
    });

    it('wraps at both ends', async () => {
      fetchLinkAlerts.mockResolvedValue(state({ restoredAfterSec: 900 }));
      updateLinkAlerts.mockImplementation(async (fields) => state(fields));
      renderPanel();
      const last = await screen.findByRole('radio', { name: '15 MIN' });

      fireEvent.keyDown(last, { key: 'ArrowRight' });
      expect(updateLinkAlerts).toHaveBeenLastCalledWith({ restoredAfterSec: 60 });
      expect(screen.getByRole('radio', { name: '1 MIN' })).toHaveFocus();

      await act(async () => {});
      fireEvent.keyDown(screen.getByRole('radio', { name: '1 MIN' }), { key: 'ArrowLeft' });
      expect(updateLinkAlerts).toHaveBeenLastCalledWith({ restoredAfterSec: 900 });
    });

    it('steps from the focused radio, not the tab stop', async () => {
      fetchLinkAlerts.mockResolvedValue(state()); // 3 MIN is the tab stop
      updateLinkAlerts.mockImplementation(async (fields) => state(fields));
      renderPanel();
      const ten = await screen.findByRole('radio', { name: '10 MIN' });
      act(() => { ten.focus(); });

      fireEvent.keyDown(ten, { key: 'ArrowRight' });

      expect(updateLinkAlerts).toHaveBeenCalledWith({ restoredAfterSec: 900 });
      expect(screen.getByRole('radio', { name: '15 MIN' })).toHaveFocus();
    });

    it('falls back to the tab stop when the key does not come from a radio', async () => {
      fetchLinkAlerts.mockResolvedValue(state());
      updateLinkAlerts.mockImplementation(async (fields) => state(fields));
      renderPanel();
      await screen.findByRole('radio', { name: '3 MIN' });

      fireEvent.keyDown(screen.getByRole('radiogroup'), { key: 'ArrowRight' });

      expect(updateLinkAlerts).toHaveBeenCalledWith({ restoredAfterSec: 300 });
    });

    it('ignores other keys', async () => {
      fetchLinkAlerts.mockResolvedValue(state());
      renderPanel();
      fireEvent.keyDown(await screen.findByRole('radio', { name: '3 MIN' }), { key: 'a' });
      expect(updateLinkAlerts).not.toHaveBeenCalled();
    });

    it('is inert when the group is disabled', async () => {
      fetchLinkAlerts.mockResolvedValue(state({ restoredTone: false }));
      renderPanel();
      fireEvent.keyDown(await screen.findByRole('radio', { name: '3 MIN' }), { key: 'ArrowRight' });
      expect(updateLinkAlerts).not.toHaveBeenCalled();
    });
  });

  it('ticks the isolated elapsed time between polls from the browser monotonic clock', async () => {
    fetchLinkAlerts.mockResolvedValue(state({
      link: { status: 'isolated', reachableNodes: 0, isolatedSinceMs: null, isolatedForSec: 45, lastOutageSec: null },
    }));
    renderPanel();
    await waitFor(() => expect(screen.getByText('● ISOLATED · 45s')).toBeTruthy());

    await act(async () => { vi.advanceTimersByTime(3000); });

    expect(screen.getByText('● ISOLATED · 48s')).toBeTruthy();
  });

  // Update calls that stay pending until the test resolves them.
  function deferredWrites() {
    const writes = [];
    updateLinkAlerts.mockImplementation((fields) => new Promise((resolve) => writes.push({ fields, resolve })));
    return writes;
  }

  async function renderReady() {
    renderPanel();
    await waitFor(() => expect(screen.getByRole('radio', { name: '3 MIN' })).toHaveAttribute('aria-checked', 'true'));
  }

  const radio = (name) => screen.getByRole('radio', { name });
  const blockToggle = () => screen.getByRole('button', { name: 'Block PTT when isolated' });

  it('sends one write per setting at a time and then only the latest value', async () => {
    fetchLinkAlerts.mockResolvedValue(state());
    const writes = deferredWrites();
    await renderReady();

    fireEvent.click(radio('2 MIN'));
    fireEvent.click(radio('5 MIN'));
    fireEvent.click(radio('10 MIN'));
    expect(writes.map((w) => w.fields)).toEqual([{ restoredAfterSec: 120 }]);

    await act(async () => writes[0].resolve(state({ restoredAfterSec: 120 })));
    expect(writes.map((w) => w.fields)).toEqual([{ restoredAfterSec: 120 }, { restoredAfterSec: 600 }]);
    expect(radio('10 MIN')).toHaveAttribute('aria-checked', 'true');

    await act(async () => writes[1].resolve(state({ restoredAfterSec: 600 })));
    expect(radio('10 MIN')).toHaveAttribute('aria-checked', 'true');
    expect(writes).toHaveLength(2);
  });

  it('still sends a queued value after an earlier write fails', async () => {
    fetchLinkAlerts.mockResolvedValue(state());
    const writes = deferredWrites();
    await renderReady();

    fireEvent.click(radio('2 MIN'));
    fireEvent.click(radio('5 MIN'));
    await act(async () => writes[0].resolve(null));
    expect(writes[1].fields).toEqual({ restoredAfterSec: 300 });

    await act(async () => writes[1].resolve(state({ restoredAfterSec: 300 })));
    expect(radio('5 MIN')).toHaveAttribute('aria-checked', 'true');
    expect(screen.queryByText('Link alerts unavailable — request failed.')).toBeNull();
  });

  it('takes only the written setting from an update response', async () => {
    fetchLinkAlerts.mockResolvedValue(state());
    const writes = deferredWrites();
    await renderReady();

    fireEvent.click(blockToggle());
    fireEvent.click(radio('5 MIN'));
    await act(async () => writes[0].resolve(state({ noPeersBlock: false })));
    // The threshold response was produced before the toggle took effect.
    await act(async () => writes[1].resolve(state({ noPeersBlock: true, restoredAfterSec: 300 })));

    expect(blockToggle()).toHaveAttribute('aria-pressed', 'false');
    expect(radio('5 MIN')).toHaveAttribute('aria-checked', 'true');
  });

  it('ignores settings from a poll that started before a write', async () => {
    fetchLinkAlerts.mockResolvedValueOnce(state());
    await renderReady();

    let resolvePoll;
    fetchLinkAlerts.mockImplementationOnce(() => new Promise((resolve) => { resolvePoll = resolve; }));
    await act(async () => { vi.advanceTimersByTime(5000); });
    expect(resolvePoll).toBeTypeOf('function');

    updateLinkAlerts.mockResolvedValue(state({ restoredAfterSec: 300 }));
    await act(async () => { fireEvent.click(radio('5 MIN')); });
    await act(async () => resolvePoll(state({ restoredAfterSec: 180 })));

    expect(radio('5 MIN')).toHaveAttribute('aria-checked', 'true');
  });
});
