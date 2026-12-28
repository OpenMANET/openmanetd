import { beforeEach, afterEach, describe, expect, it, vi } from 'vitest';
import { render, screen, fireEvent, waitFor, cleanup } from '@testing-library/react';
import { Code, ConnectError } from '@connectrpc/connect';
import SettingsBluetooth from '../../pages/SettingsBluetooth.jsx';
import { fetchBluetoothStatus, executeBluetoothAction, updateBluetoothPreferences, BluetoothAction as Action } from '../../services/bluetoothApi.js';

vi.mock('../../services/bluetoothApi.js', async () => {
  const { BluetoothAction } = await import('../../gen/openmanet/bluetooth/v1/bluetooth_service_pb.js');
  return { BluetoothAction, fetchBluetoothStatus: vi.fn(), executeBluetoothAction: vi.fn(), updateBluetoothPreferences: vi.fn() };
});

const offStatus = { available: true, enabled: false, autoEnable: false, controllers: [{ path: '/org/bluez/hci0', address: 'AA:BB', name: 'Node' }], accessories: [] };
const readyStatus = { ...offStatus, enabled: true, connectionAllowed: true, ready: true, audioReady: true, hfpReady: true, buttonsReady: true, savedDeviceAddress: '41:42:86:99:1D:61', savedDeviceName: 'BS-22' };

beforeEach(() => {
  vi.resetAllMocks();
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
  fetchBluetoothStatus.mockResolvedValue(offStatus);
  executeBluetoothAction.mockResolvedValue({});
  updateBluetoothPreferences.mockResolvedValue({});
});
afterEach(() => { cleanup(); vi.restoreAllMocks(); });

describe('SettingsBluetooth', () => {
  it('checks a timed-out pairing against the selected device before offering another attempt', async () => {
    const device = { path: '/org/bluez/hci0/dev_41_42_86_99_1D_61', controllerPath: '/org/bluez/hci0', name: 'BS-22', supported: true };
    const setup = { ...offStatus, enabled: true, connectionAllowed: true, accessories: [device] };
    fetchBluetoothStatus.mockResolvedValue(setup);
    executeBluetoothAction.mockRejectedValue(new ConnectError('operation timed out', Code.DeadlineExceeded));
    render(<SettingsBluetooth />);
    fireEvent.click(await screen.findByRole('button', { name: 'Pair and connect' }));
    await screen.findByText('The radio did not confirm that action.', { exact: false });
    fetchBluetoothStatus.mockResolvedValue({
      ...readyStatus, selectedDevicePath: device.path, accessories: [{ ...device, paired: true, connected: true }],
    });
    await screen.findByText('Ready to test', {}, { timeout: 3500 });
    expect(screen.queryByText(/did not confirm/)).toBeNull();
    expect(screen.queryByRole('button', { name: 'Connect', exact: true })).toBeNull();
    expect(screen.getByRole('button', { name: 'Play test tone' }).disabled).toBe(false);
    expect(executeBluetoothAction).toHaveBeenCalledTimes(1);
  });

  it('keeps a status timeout separate from the outcome of pairing', async () => {
    fetchBluetoothStatus.mockRejectedValueOnce(new ConnectError('operation timed out', Code.DeadlineExceeded));
    render(<SettingsBluetooth />);
    await screen.findByText(/Bluetooth status may be out of date/);
    expect(screen.queryByRole('alert')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    await screen.findByRole('button', { name: 'Start Bluetooth setup' });
    expect(screen.queryByText(/Bluetooth status may be out of date/)).toBeNull();
    expect(executeBluetoothAction).not.toHaveBeenCalled();
  });

  it('starts setup on the chosen adapter and reports a rejected setup without scanning', async () => {
    const second = { path: '/org/bluez/hci1', address: 'CC:DD' };
    fetchBluetoothStatus.mockResolvedValue({ ...offStatus, controllers: [...offStatus.controllers, second] });
    executeBluetoothAction.mockRejectedValue(new ConnectError('Permission denied', Code.PermissionDenied));
    render(<SettingsBluetooth />);
    fireEvent.change(await screen.findByLabelText('Bluetooth adapter'), { target: { value: second.path } });
    fireEvent.click(screen.getByRole('button', { name: 'Start Bluetooth setup' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Permission denied');
    expect(executeBluetoothAction).toHaveBeenCalledExactlyOnceWith(Action.BEGIN_SETUP, { controllerPath: second.path }, expect.any(AbortSignal));
  });

  it('shows a held PTT on an active headset and allows disconnect without playing a tone', async () => {
    fetchBluetoothStatus.mockResolvedValue({ ...readyStatus, active: true, buttonPressed: true, autoEnable: true });
    render(<SettingsBluetooth />);
    // The header chip and the last setup step share this label.
    expect((await screen.findAllByText('In use'))[0]).toBeVisible();
    expect(screen.getByText('In use', { selector: '.stepper-label' }).closest('li')).toHaveAttribute('aria-current', 'step');
    expect(screen.getByText('Pressed')).toBeVisible();
    expect(screen.getByRole('button', { name: 'Play test tone' })).toBeDisabled();
    expect(screen.queryByRole('button', { name: 'Use this PTT' })).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Disconnect' }));
    await waitFor(() => expect(executeBluetoothAction).toHaveBeenCalledExactlyOnceWith(Action.DISCONNECT, undefined, expect.any(AbortSignal)));
  });

  it('reads status without powering on or scanning', async () => {
    render(<SettingsBluetooth />);
    await screen.findByRole('button', { name: 'Start Bluetooth setup' });
    expect(executeBluetoothAction).not.toHaveBeenCalled();
    expect(screen.queryByRole('button', { name: 'Forget PTT' })).toBeNull();
    expect(screen.getByRole('switch').getAttribute('aria-checked')).toBe('false');
    expect(screen.getByRole('button', { name: 'Use this PTT' }).disabled).toBe(true);
  });

  it('offers Forget PTT for a saved pairing even while Bluetooth is off', async () => {
    fetchBluetoothStatus.mockResolvedValue({
      ...offStatus, savedDeviceName: 'BS-22', savedDeviceAddress: readyStatus.savedDeviceAddress,
    });
    executeBluetoothAction.mockImplementation(async () => {
      fetchBluetoothStatus.mockResolvedValue(offStatus);
      return {};
    });
    render(<SettingsBluetooth />);
    fireEvent.click(await screen.findByRole('button', { name: 'Forget PTT' }));
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Forget PTT' })).toBeNull());
    expect(executeBluetoothAction).toHaveBeenCalledExactlyOnceWith(Action.FORGET, undefined, expect.any(AbortSignal));
  });

  it('explains absent hardware without offering a power action', async () => {
    fetchBluetoothStatus.mockResolvedValue({ available: false, controllers: [], accessories: [] });
    render(<SettingsBluetooth />);
    await screen.findByText('No Bluetooth controller found');
    expect(screen.queryByRole('button', { name: 'Start Bluetooth setup' })).toBeNull();
    expect(executeBluetoothAction).not.toHaveBeenCalled();
  });

  it('cancels a running scan when Bluetooth off is selected', async () => {
    let scanSignal;
    executeBluetoothAction.mockImplementation((action, fields, signal) => {
      if (action === Action.BEGIN_SETUP) {
        fetchBluetoothStatus.mockResolvedValue({ ...offStatus, enabled: true, connectionAllowed: true });
      }
      if (action === Action.DISCOVER) {
        scanSignal = signal;
        return new Promise((resolve, reject) => signal.addEventListener('abort', () => reject(new Error('cancelled')), { once: true }));
      }
      return Promise.resolve({});
    });
    render(<SettingsBluetooth />);
    fireEvent.click(await screen.findByRole('button', { name: 'Start Bluetooth setup' }));
    await waitFor(() => expect(scanSignal).toBeDefined());
    fireEvent.click(screen.getByRole('button', { name: 'Bluetooth off' }));
    await waitFor(() => expect(executeBluetoothAction).toHaveBeenCalledWith(Action.OFF, undefined, expect.any(AbortSignal)));
    expect(scanSignal.aborted).toBe(true);
  });

  it('lets the user choose a PTT before the scan ends, then shows audio setup progress', async () => {
    const device = { path: '/org/bluez/hci0/dev_41_42_86_99_1D_61', controllerPath: '/org/bluez/hci0', name: 'BS-22', supported: true };
    const setup = { ...offStatus, enabled: true, connectionAllowed: true, accessories: [device] };
    fetchBluetoothStatus.mockResolvedValue(setup);
    executeBluetoothAction.mockImplementation((action, fields, signal) => {
      if (action === Action.DISCOVER) {
        return new Promise((resolve, reject) => signal.addEventListener('abort', () => reject(new Error('cancelled')), { once: true }));
      }
      fetchBluetoothStatus.mockResolvedValue({
        ...setup, selectedDevicePath: device.path, savedDeviceAddress: readyStatus.savedDeviceAddress,
        accessories: [{ ...device, paired: true, connected: true }],
      });
      return Promise.resolve({});
    });
    render(<SettingsBluetooth />);
    fireEvent.click(await screen.findByRole('button', { name: 'Scan again' }));
    await screen.findByText('PTT found. Choose it below to continue.');
    fireEvent.click(screen.getByRole('button', { name: 'Pair and connect' }));
    await screen.findByText('PTT connected. Getting audio and buttons ready…');
    expect(screen.getByRole('button', { name: 'Use this PTT' }).disabled).toBe(true);
  });

  it('tests audio without activating and requires an explicit activation click', async () => {
    fetchBluetoothStatus.mockResolvedValue(readyStatus);
    render(<SettingsBluetooth />);
    fireEvent.click(await screen.findByRole('button', { name: 'Play test tone' }));
    await screen.findByText('Listen for a tone from the PTT speaker.');
    expect(executeBluetoothAction).toHaveBeenCalledWith(Action.TEST_TONE, {}, expect.any(AbortSignal));
    expect(executeBluetoothAction.mock.calls.some(([action]) => action === Action.ACTIVATE)).toBe(false);
    await waitFor(() => expect(screen.getByRole('button', { name: 'Use this PTT' }).disabled).toBe(false));
    fireEvent.click(screen.getByRole('button', { name: 'Use this PTT' }));
    await waitFor(() => expect(executeBluetoothAction).toHaveBeenCalledWith(Action.ACTIVATE, undefined, expect.any(AbortSignal)));
  });

  it('marks the current setup step and lists the connected PTT once', async () => {
    const device = { path: '/org/bluez/hci0/dev_41_42_86_99_1D_61', controllerPath: '/org/bluez/hci0', name: 'BS-22', address: readyStatus.savedDeviceAddress, supported: true, paired: true, connected: true };
    const spare = { ...device, path: '/org/bluez/hci0/dev_spare', name: 'Spare PTT', address: '41:42:86:99:1D:62', connected: false };
    fetchBluetoothStatus.mockResolvedValue({ ...readyStatus, selectedDevicePath: device.path, accessories: [device, spare] });
    render(<SettingsBluetooth />);
    expect(await screen.findByText('Connected')).toBeVisible();
    expect(screen.getByText('Test', { selector: '.stepper-label' }).closest('li')).toHaveAttribute('aria-current', 'step');
    expect(screen.getAllByText('BS-22')).toHaveLength(1);
    expect(screen.getByText('Found · 1')).toBeVisible();
    expect(screen.getByText('Spare PTT')).toBeVisible();
    expect(screen.getByText('2 / 2 ready')).toBeVisible();
    expect(screen.getByText(/play a test tone, then choose Use this PTT/)).toBeVisible();
  });

  it('follows the adapter the node powered, not the first one, while Bluetooth is on', async () => {
    const second = { path: '/org/bluez/hci1', address: 'CC:DD', name: 'USB adapter', powered: true };
    const device = { path: '/org/bluez/hci1/dev_1', controllerPath: second.path, name: 'BS-22', address: '41:42:86:99:1D:61', supported: true };
    fetchBluetoothStatus.mockResolvedValue({ ...offStatus, enabled: true, connectionAllowed: true, controllers: [...offStatus.controllers, second], accessories: [device] });
    render(<SettingsBluetooth />);
    expect(await screen.findByRole('button', { name: 'Pair and connect' })).toBeVisible();
    expect(screen.getByText('Adapter').nextSibling).toHaveTextContent('USB adapter');
    expect(screen.getByLabelText('Bluetooth adapter')).toHaveValue(second.path);
  });

  it('keeps a connected saved PTT out of the found list while its audio is still coming up', async () => {
    const device = { path: '/org/bluez/hci0/dev_41_42_86_99_1D_61', controllerPath: '/org/bluez/hci0', name: 'BS-22', address: readyStatus.savedDeviceAddress, supported: true, paired: true, connected: true };
    fetchBluetoothStatus.mockResolvedValue({
      ...offStatus, enabled: true, connectionAllowed: true, selectedDevicePath: device.path,
      savedDeviceAddress: readyStatus.savedDeviceAddress, savedDeviceName: 'BS-22', accessories: [device],
    });
    render(<SettingsBluetooth />);
    expect(await screen.findByText('PTT connected. Getting audio and buttons ready…')).toBeVisible();
    expect(screen.getAllByText('BS-22')).toHaveLength(1);
    expect(screen.queryByRole('button', { name: 'Connect', exact: true })).toBeNull();
    expect(screen.queryByText(/^Found/)).toBeNull();
  });

  it('does not tell the operator to speak while the link of an authorized PTT is not ready', async () => {
    fetchBluetoothStatus.mockResolvedValue({ ...readyStatus, active: true, ready: false, audioReady: false, hfpReady: false, buttonsReady: false, autoEnable: true });
    render(<SettingsBluetooth />);
    expect(await screen.findByText('Link not ready')).toBeVisible();
    expect(screen.getByText(/Transmission is blocked until audio and buttons are ready/)).toBeVisible();
    expect(screen.queryByText(/Hold PTT to speak/)).toBeNull();
    expect(screen.getByText('In use', { selector: '.stepper-label' }).closest('li')).not.toHaveAttribute('aria-current');
    expect(screen.getAllByText('In use')).toHaveLength(1);
  });

  it('lets the operator disconnect during setup before any PTT is paired', async () => {
    fetchBluetoothStatus.mockResolvedValue({ ...offStatus, enabled: true, connectionAllowed: true });
    render(<SettingsBluetooth />);
    fireEvent.click(await screen.findByRole('button', { name: 'Disconnect' }));
    await waitFor(() => expect(executeBluetoothAction).toHaveBeenCalledExactlyOnceWith(Action.DISCONNECT, undefined, expect.any(AbortSignal)));
  });

  it('keeps the step names for phones and screen readers', async () => {
    const { container } = render(<SettingsBluetooth />);
    await screen.findByRole('button', { name: 'Start Bluetooth setup' });
    expect(container.querySelector('.stepper').classList.contains('stepper-labels')).toBe(true);
  });

  it('guides a first-time setup while Bluetooth is off', async () => {
    render(<SettingsBluetooth />);
    expect(await screen.findByText('Bluetooth is off. It stays off until you start setup.')).toBeVisible();
    expect(screen.getByText('Turn on', { selector: '.stepper-label' }).closest('li')).toHaveAttribute('aria-current', 'step');
    expect(screen.getByText('Waiting for PTT')).toBeVisible();
    expect(screen.getByText('Connect a PTT to run the checks.')).toBeVisible();
    expect(screen.queryByRole('button', { name: 'Bluetooth off' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Scan again' })).toBeNull();
  });

  it('saves the boot opt-in only after the user selects it', async () => {
    fetchBluetoothStatus.mockResolvedValue(readyStatus);
    render(<SettingsBluetooth />);
    const toggle = await screen.findByRole('switch');
    expect(updateBluetoothPreferences).not.toHaveBeenCalled();
    fireEvent.click(toggle);
    await waitFor(() => expect(updateBluetoothPreferences).toHaveBeenCalledWith(true, expect.any(AbortSignal)));
  });
});
