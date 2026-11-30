import { afterEach, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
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
  expect(toggle.checked).toBe(true);
  expect(screen.getByLabelText('Camera playback URL').value).toContain('?streamid=read:camera');
  const resolution = screen.getByLabelText('Resolution');
  expect(resolution.value).toBe('current');
  fireEvent.change(resolution, { target: { value: '720p' } });
  const advertise = screen.getByLabelText('Advertise camera via CoT');
  expect(advertise.checked).toBe(true);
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
  fireEvent.change(screen.getByLabelText('Preferred transport'), { target: { value: 'rtsp' } });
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
  for (const [kind, source] of [['ingest', ''], ['relay', 'srt://upstream:8890?streamid=read:camera']]) {
    if (source) fireEvent.change(screen.getByLabelText('Remote source URL'), { target: { value: source } });
    for (const [action, message] of [['open', 'Transfer opened.'], ['close', 'Transfer closed.']]) {
      fireEvent.click(screen.getByRole('button', { name: new RegExp('^' + action + ' ' + kind + '$', 'i') }));
      expect(await screen.findByText(message)).toBeVisible();
      expect(videoClient.executeVideoTransfer).toHaveBeenLastCalledWith({ kind, action, source });
    }
  }
});

it('shows listener and outgoing push statistics including unavailable measurements', async () => {
  loadCamera();
  videoClient.getVideoStatus.mockResolvedValue({
    connections: [
      { id: 'a', state: 'read', path: 'camera', remoteAddr: '192.0.2.1', rttMillis: 7.23, sendBufferMillis: 9, bytesSent: '1200', bytesReceived: '42' },
      { id: 'b', state: 'publish', path: 'srt-ingest', remoteAddr: '192.0.2.2' },
    ],
    adaptive: { kbps: 450, reason: 'loss' },
    push: { state: 'Sending', remoteAddr: '192.0.2.3', rttMillis: 12.34, sendBufferMillis: 18, bytesSent: '400', retransmissions: '3' },
  });
  render(<SettingsVideo />);
  for (const value of ['read · camera', '192.0.2.1', '7.2 / 9 ms', '1200 / 42 bytes', '— / — ms',
    '450 kbit/s', 'loss', 'Sending 192.0.2.3', '12.3 / 18 ms', '400 bytes / 3 packets']) {
    expect(await screen.findByText(value)).toBeVisible();
  }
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
  expect(screen.getByLabelText('Preferred transport')).toHaveValue('srt');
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
