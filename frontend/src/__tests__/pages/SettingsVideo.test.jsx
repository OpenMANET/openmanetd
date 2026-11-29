import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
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
  fireEvent.click(toggle);
  fireEvent.change(screen.getByLabelText('Preferred transport'), { target: { value: 'rtsp' } });
  fireEvent.click(screen.getByRole('button', { name: 'Save video settings' }));
  await screen.findByText('Video settings saved.');
  const { options: saved } = videoClient.updateVideoSettings.mock.calls[0][0];
  expect(saved.cameraCotEnabled).toBe(false);
  expect(saved.adaptive).toEqual({ enabled: true, minKbps: 125, maxKbps: 900 });
  expect(saved.push).toBe(true);
  expect(saved.destination).toBe('srt://receiver:8890?streamid=publish:camera');
  expect(saved.resolution).toBe('720p');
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
