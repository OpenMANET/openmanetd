import { afterEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import SettingsVideo from '../../pages/SettingsVideo.jsx';

import { videoClient } from '../../services/videoApi.js';

vi.mock('../../services/videoApi.js', () => ({
  videoClient: { getVideoSettings: vi.fn(), getVideoStatus: vi.fn(), updateVideoSettings: vi.fn(), executeVideoTransfer: vi.fn() },
}));
afterEach(() => { cleanup(); vi.resetAllMocks(); });

it('saves the local encoder choice and switches the playback URL to RTSP', async () => {
  const options = { transport: 'srt', hardwareAcceleration: true, latency: 0, push: false, destination: '', path: '' };
  videoClient.getVideoSettings.mockResolvedValue({ options, cameraPath: 'camera', srtPort: '8890', rtspPort: '554', softwareAvailable: true });
  videoClient.getVideoStatus.mockResolvedValue({ connections: [], adaptive: { kbps: 500, reason: 'clean', meshRoutes: { '10.41.0.1': { hardIfname: 'wlh0', neighAddress: 'aa:bb:cc:dd:ee:ff' } } } });
  videoClient.updateVideoSettings.mockImplementation(async req => req);
  render(<SettingsVideo />);
  const toggle = await screen.findByLabelText('Hardware acceleration');
  await screen.findByText('wlh0 via aa:bb:cc:dd:ee:ff');
  expect(toggle).toHaveAttribute('aria-checked', 'true');
  expect(screen.getByLabelText('Camera playback URL').value).toContain('?streamid=read:camera');
  const resolution = screen.getByLabelText('Resolution');
  expect(resolution.value).toBe('current');
  fireEvent.change(resolution, { target: { value: '720p' } });
  const advertise = screen.getByLabelText('Advertise camera via CoT');
  expect(advertise).toHaveAttribute('aria-checked', 'true');
  fireEvent.click(advertise);
  fireEvent.click(screen.getByLabelText('Push video to a remote SRT listener'));
  fireEvent.change(screen.getByLabelText('Remote publish URL'), { target: { value: 'srt://receiver:8890?streamid=publish:camera' } });
  fireEvent.click(screen.getByLabelText('GhostNet adaptive bitrate'));
  fireEvent.change(screen.getByLabelText('Maximum bitrate (kbit/s)'), { target: { value: '900' } });
  const highResolution = screen.getByRole('option', { name: /2560 × 1440/ });
  expect(highResolution).toBeDisabled();
  fireEvent.click(toggle);
  expect(highResolution).toBeEnabled();
  fireEvent.change(resolution, { target: { value: '1440p' } });
  expect(toggle).toBeDisabled();
  expect(screen.getByRole('radiogroup', { name: 'Preferred transport' })).toBeVisible();
  fireEvent.click(screen.getByRole('radio', { name: 'RTSP' }));
  expect(screen.getByRole('radio', { name: 'RTSP' })).toHaveAttribute('aria-checked', 'true');
  fireEvent.click(screen.getByRole('button', { name: 'Save video settings' }));
  await screen.findByText('Video settings saved.');
  const { options: saved } = videoClient.updateVideoSettings.mock.calls[0][0];
  expect(saved.cameraCotEnabled).toBe(false);
  expect(saved.adaptive).toEqual({ enabled: true, minKbps: 125, maxKbps: 900 });
  expect(saved.push).toBe(true);
  expect(saved.destination).toBe('srt://receiver:8890?streamid=publish:camera');
  expect(saved.resolution).toBe('1440p');
  expect(saved.hardwareAcceleration).toBe(false);
  expect(screen.getByLabelText('Camera playback URL').value).toMatch(/^rtsp:.*:554\/camera$/);
});

it('keeps edits made while a previous save is pending', async () => {
  const options = { transport: 'srt', resolution: '720p', hardwareAcceleration: true };
  videoClient.getVideoSettings.mockResolvedValue({ options });
  videoClient.getVideoStatus.mockResolvedValue({ connections: [] });
  let finishSave;
  videoClient.updateVideoSettings.mockImplementation(() => new Promise(resolve => { finishSave = resolve; }));
  render(<SettingsVideo />);
  const resolution = await screen.findByLabelText('Resolution');
  fireEvent.click(screen.getByRole('button', { name: 'Save video settings' }));
  fireEvent.change(resolution, { target: { value: '1080p' } });
  finishSave({ options });
  await screen.findByText('Video settings saved.');
  expect(resolution.value).toBe('1080p');
});

function loadCamera() {
  videoClient.getVideoSettings.mockResolvedValue({
    options: { transport: 'srt', latency: 120, hardwareAcceleration: true, push: false, path: '', destination: '' },
    cameraPath: 'camera', srtPort: '8890', rtspPort: '554', softwareAvailable: false,
  });
  videoClient.getVideoStatus.mockResolvedValue({ connections: [] });
}

it('opens and closes relay and ingest paths with the selected source', async () => {
  loadCamera();
  videoClient.executeVideoTransfer.mockResolvedValue({});
  render(<SettingsVideo />);
  const relay = await screen.findByRole('button', { name: 'Open relay' });
  expect(relay).toBeDisabled();
  expect(screen.getByLabelText('Hardware acceleration')).toBeDisabled();
  const publishURL = screen.getByLabelText('Encoder publish URL');
  expect(publishURL.value).toContain('?streamid=publish:srt-ingest&latency=120000');
  fireEvent.focus(publishURL);
  expect(publishURL.selectionEnd - publishURL.selectionStart).toBe(publishURL.value.length);
  expect(screen.getAllByText('Unknown')).toHaveLength(2);
  for (const [kind, source] of [['ingest', ''], ['relay', 'srt://upstream:8890?streamid=read:camera']]) {
    if (source) fireEvent.change(screen.getByLabelText('Remote source URL'), { target: { value: source } });
    for (const [action, message] of [['open', 'Transfer opened.'], ['close', 'Transfer closed.']]) {
      fireEvent.click(screen.getByRole('button', { name: new RegExp('^' + action + ' ' + kind + '$', 'i') }));
      expect(await screen.findByText(message)).toBeVisible();
      expect(videoClient.executeVideoTransfer).toHaveBeenLastCalledWith({ kind, action, source });
      const panel = within(screen.getByRole('button', { name: new RegExp('^open ' + kind + '$', 'i') }).closest('section'));
      expect(panel.getByText(action === 'open' ? 'Last: opened' : 'Last: closed')).toBeVisible();
    }
  }
  expect(screen.getAllByText('Last: closed')).toHaveLength(2);
  expect(screen.getByText(/chips show the last action taken here, not live state/)).toBeVisible();
  expect(screen.queryByText('Unknown')).toBeNull();
});

it('reports a failed transfer and leaves its state unknown', async () => {
  loadCamera();
  videoClient.executeVideoTransfer.mockRejectedValue(new Error('Path busy'));
  render(<SettingsVideo />);
  fireEvent.click(await screen.findByRole('button', { name: 'Open ingest' }));
  expect(await screen.findByRole('alert')).toHaveTextContent('Path busy');
  expect(screen.getAllByText('Unknown')).toHaveLength(2);
});

it('shows listener and outgoing push statistics including unavailable measurements', async () => {
  loadCamera();
  videoClient.getVideoStatus.mockResolvedValue({
    connections: [
      { id: 'a', state: 'read', path: 'camera', remoteAddr: '192.0.2.1', rttMillis: 7.23, sendBufferMillis: 9, bytesSent: '1200', bytesReceived: '42' },
      { id: 'b', state: 'publish', path: 'srt-ingest', remoteAddr: '192.0.2.2' },
    ],
    adaptive: { kbps: 450, reason: 'loss' },
    push: { state: 'Sending', remoteAddr: '192.0.2.3', rttMillis: 12.34, sendBufferMillis: 18, bytesSent: 400n, retransmissions: 3n },
  });
  render(<SettingsVideo />);
  // The connection list renders as a table and as a card list, so its values appear twice.
  for (const value of ['read', 'camera', '192.0.2.1', '7.2 ms', '9 ms', '1.2 KB', '42 B', 'publish', '—',
    '2 connected', '2 active', '450 kbit/s', '450', 'loss', 'Push Sending', 'Sending', '192.0.2.3', '12.3 / 18 ms', '400 B', '3 packets']) {
    expect((await screen.findAllByText(value))[0]).toBeVisible();
  }
  expect(screen.getByRole('table', { name: 'SRT connections' })).toBeVisible();
});

it('displays a settings load error', async () => {
  videoClient.getVideoSettings.mockRejectedValue(new Error('Camera settings unavailable'));
  videoClient.getVideoStatus.mockResolvedValue({});
  render(<SettingsVideo />);
  expect(await screen.findByText('Camera settings unavailable')).toBeVisible();
  expect(screen.queryByRole('button', { name: 'Save video settings' })).toBeNull();
});

it('keeps edits after a failed save and retries with the chosen bitrate, push path and latency', async () => {
  loadCamera();
  videoClient.getVideoStatus.mockRejectedValue(new Error('Listener unavailable'));
  videoClient.updateVideoSettings.mockRejectedValueOnce(new Error('Reload failed')).mockImplementation(async req => req);
  render(<SettingsVideo />);
  await screen.findByText('Listener unavailable');
  // A failed status read says nothing about whether these are running.
  expect(screen.getAllByText('Status unavailable.')).toHaveLength(2);
  expect(screen.queryByText('Adaptive bitrate not running.')).toBeNull();
  expect(screen.queryByText('No outgoing push.')).toBeNull();
  fireEvent.change(screen.getByLabelText('SRT caller latency (ms)'), { target: { value: '300' } });
  fireEvent.click(screen.getByLabelText('GhostNet adaptive bitrate'));
  fireEvent.change(screen.getByLabelText('Minimum bitrate (kbit/s)'), { target: { value: '200' } });
  fireEvent.click(screen.getByLabelText('Push video to a remote SRT listener'));
  fireEvent.change(screen.getByLabelText('Local camera path'), { target: { value: 'aux' } });
  fireEvent.change(screen.getByLabelText('Remote publish URL'), { target: { value: 'srt://receiver:8890' } });
  const save = screen.getByRole('button', { name: 'Save video settings' });
  fireEvent.click(save);
  expect(await screen.findByText('Reload failed')).toBeVisible();
  expect(screen.getByLabelText('Camera playback URL').value).toContain('latency=120000');
  fireEvent.click(save);
  await screen.findByText('Video settings saved.');
  expect(videoClient.updateVideoSettings).toHaveBeenLastCalledWith({ options: expect.objectContaining({
    latency: 300, path: 'aux', adaptive: { enabled: true, minKbps: 200, maxKbps: 1100 },
  }) });
  expect(screen.getByLabelText('Camera playback URL').value).toContain('latency=300000');
});

it('waits for the pending stats request before polling again', async () => {
  loadCamera();
  let finish;
  videoClient.getVideoStatus.mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }));
  render(<SettingsVideo />);
  expect(await screen.findByText('Loading statistics…')).toBeVisible();
  expect(screen.getAllByText('Loading…')).toHaveLength(2);
  expect(screen.queryByText('No outgoing push.')).toBeNull();
  const visibility = vi.spyOn(document, 'visibilityState', 'get');
  function resumeTab() {
    visibility.mockReturnValue('hidden');
    fireEvent(document, new Event('visibilitychange'));
    visibility.mockReturnValue('visible');
    fireEvent(document, new Event('visibilitychange'));
  }
  try {
    resumeTab();
    expect(videoClient.getVideoStatus).toHaveBeenCalledTimes(1);
    await act(async () => finish({ connections: [], push: { state: 'Sending', remoteAddr: 'receiver', sendBufferMillis: 0 } }));
    expect(screen.getByText('— / 0 ms')).toBeVisible();
    resumeTab();
    await screen.findByText('No active listener connections.');
    expect(screen.getByText('Adaptive bitrate not running.')).toBeVisible();
    expect(screen.getByText('No outgoing push.')).toBeVisible();
    expect(videoClient.getVideoStatus).toHaveBeenCalledTimes(2);
  } finally {
    visibility.mockRestore();
  }
});

it.each(['success', 'error'])('ignores a late settings %s after leaving the page', async outcome => {
  loadCamera();
  let settle;
  videoClient.getVideoSettings.mockImplementationOnce(() => new Promise((resolve, reject) => {
    settle = () => outcome === 'success' ? resolve({ options: {} }) : reject(new Error('Old request failed'));
  }));
  const first = render(<SettingsVideo />);
  expect(screen.getByText('Loading video settings…')).toBeVisible();
  first.unmount();
  render(<SettingsVideo />);
  await screen.findByLabelText('Preferred transport');
  await act(async () => settle());
  expect(screen.getByRole('radio', { name: 'SRT' })).toHaveAttribute('aria-checked', 'true');
  expect(screen.queryByText('Old request failed')).toBeNull();
});

it('requires both adaptive bitrate limits before saving', async () => {
  loadCamera();
  render(<SettingsVideo />);
  fireEvent.click(await screen.findByLabelText('GhostNet adaptive bitrate'));
  const min = screen.getByLabelText('Minimum bitrate (kbit/s)');
  const max = screen.getByLabelText('Maximum bitrate (kbit/s)');
  fireEvent.change(min, { target: { value: '' } });
  fireEvent.change(max, { target: { value: '' } });
  expect(min).toBeInvalid();
  expect(max).toBeInvalid();
  fireEvent.click(screen.getByRole('button', { name: 'Save video settings' }));
  expect(videoClient.updateVideoSettings).not.toHaveBeenCalled();
});

it('tracks unsaved changes and discards them', async () => {
  loadCamera();
  render(<SettingsVideo />);
  const resolution = await screen.findByLabelText('Resolution');
  const discard = screen.getByRole('button', { name: 'Discard' });
  expect(screen.getByText('No unsaved changes')).toBeVisible();
  expect(discard).toBeDisabled();
  fireEvent.change(resolution, { target: { value: '720p' } });
  expect(screen.getByText('Unsaved changes')).toBeVisible();
  fireEvent.click(discard);
  expect(resolution.value).toBe('current');
  expect(screen.getByText('No unsaved changes')).toBeVisible();
  expect(videoClient.updateVideoSettings).not.toHaveBeenCalled();
});

it('copies a URL to the clipboard and falls back to selecting it without the clipboard API', async () => {
  loadCamera();
  const writeText = vi.fn().mockResolvedValue();
  vi.stubGlobal('navigator', { clipboard: { writeText } });
  try {
    render(<SettingsVideo />);
    const copy = await screen.findByRole('button', { name: 'Copy Camera playback URL' });
    const url = screen.getByLabelText('Camera playback URL');
    fireEvent.click(copy);
    expect(await screen.findByText('Copied')).toBeVisible();
    expect(writeText).toHaveBeenCalledExactlyOnceWith(url.value);
    vi.stubGlobal('navigator', {});
    document.execCommand = vi.fn().mockReturnValue(true);
    const relay = screen.getByLabelText('Relay playback URL');
    fireEvent.click(screen.getByRole('button', { name: 'Copy Relay playback URL' }));
    await waitFor(() => expect(document.execCommand).toHaveBeenCalledWith('copy'));
    expect(relay.selectionEnd - relay.selectionStart).toBe(relay.value.length);
    expect(document.activeElement).toBe(relay);
  } finally {
    vi.unstubAllGlobals();
    delete document.execCommand;
  }
});

it('moves between transports with the arrow keys from a single tab stop', async () => {
  loadCamera();
  render(<SettingsVideo />);
  const srt = await screen.findByRole('radio', { name: 'SRT' });
  const rtsp = screen.getByRole('radio', { name: 'RTSP' });
  expect(srt).toHaveAttribute('tabindex', '0');
  expect(rtsp).toHaveAttribute('tabindex', '-1');
  srt.focus();
  fireEvent.keyDown(srt, { key: 'ArrowRight' });
  expect(rtsp).toHaveAttribute('aria-checked', 'true');
  expect(rtsp).toHaveAttribute('tabindex', '0');
  expect(srt).toHaveAttribute('tabindex', '-1');
  expect(document.activeElement).toBe(rtsp);
  fireEvent.keyDown(rtsp, { key: 'ArrowDown' });
  expect(srt).toHaveAttribute('aria-checked', 'true');
  expect(document.activeElement).toBe(srt);
  fireEvent.keyDown(srt, { key: 'ArrowLeft' });
  expect(rtsp).toHaveAttribute('aria-checked', 'true');
  fireEvent.keyDown(rtsp, { key: 'Enter' });
  expect(rtsp).toHaveAttribute('aria-checked', 'true');
});

it('treats settings as saved when the node stored them but could not reload the video services', async () => {
  loadCamera();
  const reloadFailed = 'settings saved. Could not reload the video services';
  videoClient.updateVideoSettings.mockRejectedValue(new Error(reloadFailed));
  render(<SettingsVideo />);
  const resolution = await screen.findByLabelText('Resolution');
  fireEvent.change(resolution, { target: { value: '720p' } });
  videoClient.getVideoSettings.mockResolvedValue({
    options: { transport: 'srt', latency: 120, hardwareAcceleration: true, push: false, path: '', destination: '', resolution: '720p', cameraCotEnabled: true },
    cameraPath: 'camera', srtPort: '8890', rtspPort: '554', softwareAvailable: false,
  });
  fireEvent.click(screen.getByRole('button', { name: 'Save video settings' }));
  expect(await screen.findByRole('alert')).toHaveTextContent(reloadFailed);
  expect(screen.getByText('Video settings saved.')).toBeVisible();
  expect(screen.queryByText('Unsaved changes')).toBeNull();
  expect(screen.getByRole('button', { name: 'Discard' })).toBeDisabled();
  expect(resolution.value).toBe('720p');
});

it('says a failed save could not be confirmed when the settings cannot be read back', async () => {
  loadCamera();
  videoClient.updateVideoSettings.mockRejectedValue(new Error('Reload failed.'));
  render(<SettingsVideo />);
  const resolution = await screen.findByLabelText('Resolution');
  fireEvent.change(resolution, { target: { value: '720p' } });
  videoClient.getVideoSettings.mockRejectedValue(new Error('offline'));
  fireEvent.click(screen.getByRole('button', { name: 'Save video settings' }));
  expect(await screen.findByRole('alert')).toHaveTextContent('Reload failed. Could not confirm whether the settings were saved.');
  expect(screen.getByText('Unsaved changes')).toBeVisible();
  expect(resolution.value).toBe('720p');
});
