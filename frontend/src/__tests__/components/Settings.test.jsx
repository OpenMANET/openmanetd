// =============================================================================
// Settings.test.jsx — Tests for device settings page
// =============================================================================

import { ControlSource } from '../../gen/openmanet/comms/v1/config_pb.js';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen, fireEvent, waitFor, cleanup, within } from '@testing-library/react';

// Mock the ConnectRPC transport and dashboard client used by Settings.jsx
// for the restart button. vi.hoisted ensures the fn is available when
// vi.mock factories execute (they are hoisted above imports).
const { mockExecuteQuickAction, mockGetCommsConfig, mockUpdateCommsConfig, mockChangePassword, mockGetRoapiStatus, authEnabledRef } = vi.hoisted(() => ({
  mockExecuteQuickAction: vi.fn().mockResolvedValue({ success: true, message: '' }),
  mockGetCommsConfig: vi.fn().mockResolvedValue({ commsEnabled: true, controlSource: 3 }),
  mockUpdateCommsConfig: vi.fn().mockResolvedValue({}),
  mockChangePassword: vi.fn().mockResolvedValue(undefined),
  mockGetRoapiStatus: vi.fn().mockResolvedValue({ connected: false, name: '', version: '' }),
  authEnabledRef: { current: true },
}));
vi.mock('@connectrpc/connect', () => ({
  createClient: () => ({
    executeQuickAction: mockExecuteQuickAction,
    getCommsConfig: mockGetCommsConfig,
    updateCommsConfig: mockUpdateCommsConfig,
    getRoapiStatus: mockGetRoapiStatus,
  }),
}));
vi.mock('../../services/connectClient.js', () => ({ transport: {} }));
vi.mock('../../contexts/useAuth.js', () => ({
  useAuth: () => ({
    changePassword: mockChangePassword,
    authEnabled: authEnabledRef.current,
    user: 'root',
    isAuthenticated: true,
    logout: vi.fn(),
  }),
}));

import SettingsPage from '../../pages/Settings.jsx';

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  mockExecuteQuickAction.mockReset().mockResolvedValue({ success: true, message: '' });
  mockGetCommsConfig.mockReset().mockResolvedValue({ commsEnabled: true, controlSource: 3 });
  mockUpdateCommsConfig.mockReset().mockResolvedValue({});
  mockChangePassword.mockReset().mockResolvedValue(undefined);
  mockGetRoapiStatus.mockReset().mockResolvedValue({ connected: false, name: '', version: '' });
  authEnabledRef.current = true;
});

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

const HOSTNAME_RESPONSE = { hostname: 'my-device' };
const CONFIG_RESPONSE = {
  comms: {
    enable: true,
    controlSource: 'web',
    debug: false,
    talkgroups: 5,
  },
  network: { mesh: true },
};

function mockFetchSuccess(hostnameRes = HOSTNAME_RESPONSE, configRes = CONFIG_RESPONSE) {
  vi.stubGlobal('fetch', vi.fn((url, opts) => {
    if (opts?.method === 'POST') {
      return Promise.resolve({ ok: true, json: () => Promise.resolve({}) });
    }
    if (url === '/api/settings/hostname') {
      return Promise.resolve({ ok: true, json: () => Promise.resolve(hostnameRes) });
    }
    if (url === '/api/settings/config') {
      return Promise.resolve({ ok: true, json: () => Promise.resolve(configRes) });
    }
    return Promise.resolve({ ok: true, json: () => Promise.resolve({}) });
  }));
}

/** Click the first Lattice toggle switch (Comms Radio is rendered first). */
function clickCommsToggle(container) {
  const toggle = container.querySelector('.lat-toggle');
  fireEvent.click(toggle);
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

describe('TestSettingsLoading', () => {
  beforeEach(() => {
    vi.stubGlobal('fetch', vi.fn(() => new Promise(() => {})));
  });


  it('renders loading spinner', () => {
    render(<SettingsPage />);
    expect(screen.getByText('Loading settings...')).toBeTruthy();
  });
});

describe('TestSettingsFetchSuccess', () => {
  beforeEach(() => mockFetchSuccess());


  it('populates hostname and config after fetch', async () => {
    render(<SettingsPage />);
    await waitFor(() => {
      expect(screen.getByDisplayValue('my-device')).toBeTruthy();
    });
    expect(screen.getByText('OpenMANETd Configuration')).toBeTruthy();
    expect(screen.getByText('Enabled')).toBeTruthy();
  });
});

describe('TestSettingsPartialFetchFailure', () => {
  beforeEach(() => {
    vi.stubGlobal('fetch', vi.fn((url) => {
      if (url === '/api/settings/hostname') {
        return Promise.resolve({ ok: false, status: 404 });
      }
      if (url === '/api/settings/config') {
        return Promise.resolve({ ok: true, json: () => Promise.resolve(CONFIG_RESPONSE) });
      }
      return Promise.resolve({ ok: true, json: () => Promise.resolve({}) });
    }));
  });


  it('still renders config when hostname fails', async () => {
    render(<SettingsPage />);
    await waitFor(() => {
      expect(screen.getByText('OpenMANETd Configuration')).toBeTruthy();
    });
    // Hostname defaults to empty
    expect(screen.getByPlaceholderText('device-hostname').value).toBe('');
  });
});

describe('TestSettingsHostnameDirty', () => {
  beforeEach(() => mockFetchSuccess());


  it('enables save button when hostname changes', async () => {
    render(<SettingsPage />);
    await waitFor(() => screen.getByDisplayValue('my-device'));

    const saveBtn = screen.getAllByRole('button').find(b => b.textContent === 'Save');
    expect(saveBtn.disabled).toBe(true);

    fireEvent.change(screen.getByDisplayValue('my-device'), {
      target: { value: 'new-host' },
    });
    expect(saveBtn.disabled).toBe(false);
  });
});

describe('TestSettingsConfigDirty', () => {
  beforeEach(() => mockFetchSuccess());


  it('shows unsaved changes when config toggled', async () => {
    const { container } = render(<SettingsPage />);
    await waitFor(() => screen.getByText('Enabled'));

    const saveCfgBtn = screen.getByText('Save Configuration');
    expect(saveCfgBtn.disabled).toBe(true);

    // Click the toggle switch div
    clickCommsToggle(container);

    expect(screen.getByText('Unsaved changes')).toBeTruthy();
    expect(saveCfgBtn.disabled).toBe(false);
  });
});

describe('TestSettingsSaveHostname', () => {


  it('shows success message on save', async () => {
    mockFetchSuccess();
    render(<SettingsPage />);
    await waitFor(() => screen.getByDisplayValue('my-device'));

    fireEvent.change(screen.getByDisplayValue('my-device'), {
      target: { value: 'new-host' },
    });
    const saveBtn = screen.getAllByRole('button').find(b => b.textContent === 'Save');
    fireEvent.click(saveBtn);

    await waitFor(() => {
      expect(screen.getByText('Hostname saved.')).toBeTruthy();
    });
  });

  it('shows error on save failure', async () => {
    vi.stubGlobal('fetch', vi.fn((url, opts) => {
      if (opts?.method === 'POST') {
        return Promise.resolve({ ok: false, status: 500 });
      }
      if (url === '/api/settings/hostname') {
        return Promise.resolve({ ok: true, json: () => Promise.resolve(HOSTNAME_RESPONSE) });
      }
      if (url === '/api/settings/config') {
        return Promise.resolve({ ok: true, json: () => Promise.resolve(CONFIG_RESPONSE) });
      }
      return Promise.resolve({ ok: true, json: () => Promise.resolve({}) });
    }));

    render(<SettingsPage />);
    await waitFor(() => screen.getByDisplayValue('my-device'));

    fireEvent.change(screen.getByDisplayValue('my-device'), {
      target: { value: 'new-host' },
    });
    const saveBtn = screen.getAllByRole('button').find(b => b.textContent === 'Save');
    fireEvent.click(saveBtn);

    await waitFor(() => {
      expect(screen.getByText(/Failed to save hostname/)).toBeTruthy();
    });
  });
});

describe('TestSettingsSaveConfig', () => {


  it('shows success on config save', async () => {
    mockFetchSuccess();
    const { container } = render(<SettingsPage />);
    await waitFor(() => screen.getByText('Enabled'));

    clickCommsToggle(container);
    fireEvent.click(screen.getByText('Save Configuration'));

    await waitFor(() => {
      expect(screen.getByText('Configuration saved.')).toBeTruthy();
    });
  });

  it('shows error on config save failure', async () => {
    mockFetchSuccess();
    mockUpdateCommsConfig.mockRejectedValueOnce(new Error('rpc unavailable'));

    const { container } = render(<SettingsPage />);
    await waitFor(() => screen.getByText('Enabled'));

    clickCommsToggle(container);
    fireEvent.click(screen.getByText('Save Configuration'));

    await waitFor(() => {
      expect(screen.getByText(/Failed to save config/)).toBeTruthy();
    });
  });

  it('calls updateCommsConfig when control source changes', async () => {
    mockFetchSuccess();
    render(<SettingsPage />);
    await waitFor(() => screen.getByText('OpenMANETd Configuration'));

    const trigger = screen.getByRole('button', { name: 'Control Source' });
    fireEvent.click(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'OpenVLM (default)' }));
    fireEvent.click(screen.getByText('Save Configuration'));

    await waitFor(() => {
      expect(screen.getByText('Configuration saved.')).toBeTruthy();
    });
    expect(mockUpdateCommsConfig).toHaveBeenCalledTimes(1);
    const arg = mockUpdateCommsConfig.mock.calls[0][0];
    expect(arg.enableComms).toBe(true);
    // ControlSource.OPENVLM === 1
    expect(arg.controlSource).toBe(1);
  });
});

describe('TestSettingsRestart', () => {
  beforeEach(() => mockFetchSuccess());

  it('shows restarting text and success message after click', async () => {
    render(<SettingsPage />);
    await waitFor(() => screen.getByText('Restart openmanetd'));

    fireEvent.click(screen.getByText('Restart openmanetd'));

    await waitFor(() => {
      expect(screen.getByText('openmanetd restart requested.')).toBeTruthy();
    });
    // Button shows "Restarting..." while disabled
    expect(screen.getByText('Restarting...')).toBeTruthy();
    // Verify ConnectRPC was called
    expect(mockExecuteQuickAction).toHaveBeenCalledTimes(1);
  });

  it('shows error when restart fails', async () => {
    mockExecuteQuickAction.mockResolvedValueOnce({ success: false, message: 'service unavailable' });

    render(<SettingsPage />);
    await waitFor(() => screen.getByText('Restart openmanetd'));

    fireEvent.click(screen.getByText('Restart openmanetd'));

    await waitFor(() => {
      expect(screen.getByText(/Failed to restart/)).toBeTruthy();
    });
  });
});

describe('TestSettingsRawYaml', () => {
  beforeEach(() => mockFetchSuccess());


  it('toggles raw YAML display', async () => {
    const { container } = render(<SettingsPage />);
    await waitFor(() => screen.getByText('OpenMANETd Configuration'));

    expect(container.querySelector('pre')).toBeNull();

    fireEvent.click(screen.getByText('Raw Configuration (YAML)'));
    expect(container.querySelector('pre')).toBeTruthy();

    fireEvent.click(screen.getByText('Raw Configuration (YAML)'));
    expect(container.querySelector('pre')).toBeNull();
  });
});

describe('TestSettingsControlSource', () => {
  beforeEach(() => mockFetchSuccess());


  it.each([
    [ControlSource.BS22, 'BTECH BS-22 (native Bluetooth)', ControlSource.BLUEALSA_XEVENT, 'BlueALSA XEVENT (Bluetooth audio)'],
    [ControlSource.BLUEALSA_XEVENT, 'BlueALSA XEVENT (Bluetooth audio)', ControlSource.BS22, 'BTECH BS-22 (native Bluetooth)'],
  ])('loads and saves Bluetooth control sources (%s to %s)', async (original, label, next, nextLabel) => {
    mockGetCommsConfig.mockResolvedValue({ commsEnabled: true, controlSource: original });
    render(<SettingsPage />);
    const trigger = await screen.findByRole('button', { name: 'Control Source' });
    expect(trigger).toHaveTextContent(label);
    fireEvent.click(trigger);
    fireEvent.click(screen.getByRole('option', { name: nextLabel }));
    fireEvent.click(screen.getByText('Save Configuration'));
    await waitFor(() => expect(mockUpdateCommsConfig).toHaveBeenCalledWith(
      expect.objectContaining({ enableComms: true, controlSource: next }),
    ));
  });

  it('keeps a ROIP node on ROIP when comms is switched off', async () => {
    mockGetCommsConfig.mockResolvedValue({ commsEnabled: true, controlSource: ControlSource.ROIP });
    const { container } = render(<SettingsPage />);
    const trigger = await screen.findByRole('button', { name: 'Control Source' });
    expect(trigger).toHaveTextContent('ROIP (wired radio bridge)');

    clickCommsToggle(container);
    fireEvent.click(screen.getByText('Save Configuration'));

    await waitFor(() => expect(mockUpdateCommsConfig).toHaveBeenCalledWith(
      expect.objectContaining({ enableComms: false, controlSource: ControlSource.ROIP }),
    ));
  });

  it('changes control source dropdown', async () => {
    render(<SettingsPage />);
    await waitFor(() => screen.getByText('OpenMANETd Configuration'));

    const trigger = screen.getByRole('button', { name: 'Control Source' });
    expect(trigger.textContent).toContain('Web UI');

    fireEvent.click(trigger);
    fireEvent.click(screen.getByRole('option', { name: 'OpenVLM (default)' }));

    expect(trigger.textContent).toContain('OpenVLM (default)');
    expect(screen.getByText('Unsaved changes')).toBeTruthy();
  });
});

// ---------------------------------------------------------------------------
// Passphrase panel
// ---------------------------------------------------------------------------

describe('TestSettingsPassphrasePanel', () => {
  beforeEach(() => mockFetchSuccess());

  async function waitForPanel() {
    await waitFor(() => screen.getByText('Passphrase'));
  }

  it('renders the Passphrase panel when auth is enabled', async () => {
    render(<SettingsPage />);
    await waitForPanel();
    expect(screen.getByLabelText('Current Passphrase')).toBeTruthy();
    expect(screen.getByLabelText('New Passphrase')).toBeTruthy();
    expect(screen.getByLabelText('Confirm New Passphrase')).toBeTruthy();
    expect(screen.getByRole('button', { name: /Update Passphrase/i })).toBeTruthy();
  });

  it('hides the Passphrase panel when authEnabled is false', async () => {
    authEnabledRef.current = false;
    render(<SettingsPage />);
    await waitFor(() => screen.getByText('Hostname'));
    expect(screen.queryByText('Passphrase')).toBeNull();
  });

  it('submits current + new passphrase on success and clears fields', async () => {
    render(<SettingsPage />);
    await waitForPanel();

    fireEvent.change(screen.getByLabelText('Current Passphrase'), { target: { value: '' } });
    fireEvent.change(screen.getByLabelText('New Passphrase'), { target: { value: 'alpha123' } });
    fireEvent.change(screen.getByLabelText('Confirm New Passphrase'), { target: { value: 'alpha123' } });

    fireEvent.click(screen.getByRole('button', { name: /Update Passphrase/i }));

    await waitFor(() => {
      expect(mockChangePassword).toHaveBeenCalledWith('', 'alpha123');
    });
    await waitFor(() => {
      expect(screen.getByText('Passphrase updated.')).toBeTruthy();
    });
    expect(screen.getByLabelText('New Passphrase').value).toBe('');
    expect(screen.getByLabelText('Confirm New Passphrase').value).toBe('');
  });

  it('shows a mismatch error and does not call changePassword when confirm differs', async () => {
    render(<SettingsPage />);
    await waitForPanel();

    fireEvent.change(screen.getByLabelText('New Passphrase'), { target: { value: 'alpha123' } });
    fireEvent.change(screen.getByLabelText('Confirm New Passphrase'), { target: { value: 'alpha999' } });

    fireEvent.click(screen.getByRole('button', { name: /Update Passphrase/i }));

    await waitFor(() => {
      expect(screen.getByText('Passphrases do not match.')).toBeTruthy();
    });
    expect(mockChangePassword).not.toHaveBeenCalled();
  });

  it('disables the submit button when new or confirm is empty', async () => {
    render(<SettingsPage />);
    await waitForPanel();
    const button = screen.getByRole('button', { name: /Update Passphrase/i });
    expect(button.disabled).toBe(true);

    fireEvent.change(screen.getByLabelText('New Passphrase'), { target: { value: 'alpha' } });
    expect(button.disabled).toBe(true);

    fireEvent.change(screen.getByLabelText('Confirm New Passphrase'), { target: { value: 'alpha' } });
    expect(button.disabled).toBe(false);
  });

  it('renders a server error when the RPC rejects', async () => {
    mockChangePassword.mockRejectedValueOnce(new Error('invalid credentials'));
    render(<SettingsPage />);
    await waitForPanel();

    fireEvent.change(screen.getByLabelText('Current Passphrase'), { target: { value: 'wrong' } });
    fireEvent.change(screen.getByLabelText('New Passphrase'), { target: { value: 'alpha123' } });
    fireEvent.change(screen.getByLabelText('Confirm New Passphrase'), { target: { value: 'alpha123' } });

    fireEvent.click(screen.getByRole('button', { name: /Update Passphrase/i }));

    await waitFor(() => {
      expect(screen.getByText('invalid credentials')).toBeTruthy();
    });
    expect(mockChangePassword).toHaveBeenCalledTimes(1);
  });
});

// ---------------------------------------------------------------------------
// Radio over API
// ---------------------------------------------------------------------------

const LABELS = {
  openvlm: 'OpenVLM (default)',
  web: 'Web UI',
  nanoptt: 'nanoPTT',
  bs22: 'BTECH BS-22 (native Bluetooth)',
  bluealsa_xevent: 'BlueALSA XEVENT (Bluetooth audio)',
  roip: 'ROIP (wired radio bridge)',
  none: 'None (no headset)',
};
const UNAVAILABLE = 'Not available with this control source.';

/** The node's saved comms settings, as GetCommsConfig answers them. */
function saved(overrides = {}) {
  return {
    commsEnabled: true,
    controlSource: ControlSource.OPENVLM,
    roapiEnabled: false,
    roapiAvailable: true,
    roapiTokenRequired: false,
    ...overrides,
  };
}

async function renderSaved(overrides = {}) {
  mockFetchSuccess();
  mockGetCommsConfig.mockResolvedValue(saved(overrides));
  const view = render(<SettingsPage />);
  await screen.findByText('OpenMANETd Configuration');
  return view;
}

const roapiSwitch = () => screen.getByRole('switch', { name: 'Radio over API' });
const tokenSwitch = () => screen.queryByRole('switch', { name: 'Require access token' });
const sourceList = () => screen.getByRole('button', { name: 'Control Source' });
const statusLine = () => screen.queryByRole('group', { name: 'Radio over API device' });

// The device's line arrives late and wraps to the length of its name. Above the
// message it would push it under the tab bar of a phone. jsdom lays nothing out,
// so only the order can be seen here.
describe('TestSettingsDeviceLinePlace', () => {
  it('puts the device line after everything that a save shows', async () => {
    const name = 'N'.repeat(32);
    const version = 'V'.repeat(32);
    mockGetRoapiStatus.mockResolvedValue({ connected: true, name, version, connectedFor: { seconds: 60n } });
    await renderSaved({ roapiEnabled: true });
    await screen.findByText(`${name} ${version}`);

    const row = saveButton().parentElement;
    expect(row.compareDocumentPosition(statusLine())).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
    expect(row).toContainElement(within(row).getByRole('status'));
    // Read out as a whole, however long.
    expect(statusLine()).toHaveTextContent(`${name} ${version}`);
  });
});

function pickSource(name) {
  fireEvent.click(sourceList());
  fireEvent.click(screen.getByRole('option', { name: LABELS[name] }));
}

async function save() {
  fireEvent.click(screen.getByText('Save Configuration'));
  await screen.findByText('Configuration saved.');
  return mockUpdateCommsConfig.mock.calls.at(-1)[0];
}

describe('TestSettingsNoHeadset', () => {
  it('loads none and keeps it when another setting is saved', async () => {
    const { container } = await renderSaved({ controlSource: ControlSource.NONE });
    expect(sourceList()).toHaveTextContent('None (no headset)');

    clickCommsToggle(container);

    expect(await save()).toEqual({ enableComms: false, controlSource: ControlSource.NONE });
  });

  it('saves none when it is picked', async () => {
    await renderSaved();

    pickSource('none');

    expect(await save()).toEqual({ enableComms: true, controlSource: ControlSource.NONE });
  });
});

describe('TestSettingsRoapiSwitch', () => {
  it.each([[false], [true]])('loads roapiEnabled %s', async (roapiEnabled) => {
    await renderSaved({ roapiEnabled });

    expect(roapiSwitch()).toHaveAttribute('aria-checked', String(roapiEnabled));
    expect(roapiSwitch()).toBeEnabled();
    expect(screen.queryByText(UNAVAILABLE)).toBeNull();
    expect(screen.getByText('Save Configuration')).toBeDisabled();
  });

  it.each([[false, true], [true, false]])('saves a change from %s to %s', async (from, to) => {
    await renderSaved({ roapiEnabled: from, controlSource: ControlSource.NANOPTT });

    fireEvent.click(roapiSwitch());

    expect(await save()).toEqual({
      enableComms: true, controlSource: ControlSource.NANOPTT, roapiEnabled: to,
    });
  });

  it.each([[false], [true]])('leaves roapiEnabled %s out when it did not change', async (roapiEnabled) => {
    const { container } = await renderSaved({ roapiEnabled });

    clickCommsToggle(container);

    expect(await save()).not.toHaveProperty('roapiEnabled');
  });

  it('leaves roapiEnabled out after it was changed back', async () => {
    const { container } = await renderSaved();

    fireEvent.click(roapiSwitch());
    fireEvent.click(roapiSwitch());
    expect(screen.getByText('Save Configuration')).toBeDisabled();
    clickCommsToggle(container);

    expect(await save()).not.toHaveProperty('roapiEnabled');
  });

  // Another tab or the API may have changed a setting since this page loaded.
  it('sends the node\'s current value for every setting the user did not change', async () => {
    await renderSaved({ controlSource: ControlSource.WEB, commsEnabled: true });
    mockGetCommsConfig.mockResolvedValue(saved({
      controlSource: ControlSource.ROIP, commsEnabled: false, roapiEnabled: true,
    }));

    pickSource('openvlm');

    expect(await save()).toEqual({ enableComms: false, controlSource: ControlSource.OPENVLM });
  });

  it('keeps a control source changed elsewhere when only the switch is saved', async () => {
    await renderSaved();
    mockGetCommsConfig.mockResolvedValue(saved({ controlSource: ControlSource.NANOPTT }));

    fireEvent.click(roapiSwitch());

    expect(await save()).toEqual({
      enableComms: true, controlSource: ControlSource.NANOPTT, roapiEnabled: true,
    });
  });

  it('saves nothing when the node\'s settings cannot be read first', async () => {
    await renderSaved();
    mockGetCommsConfig.mockRejectedValue(new Error('rpc unavailable'));

    fireEvent.click(roapiSwitch());
    fireEvent.click(screen.getByText('Save Configuration'));

    await screen.findByText(/Failed to save config/);
    expect(mockUpdateCommsConfig).not.toHaveBeenCalled();
    expect(screen.getByText('Save Configuration')).toBeEnabled();
  });

  // The node keeps the settings even when comms then fails to start.
  it('can switch ROAPI off again after a save that was kept but failed', async () => {
    await renderSaved();
    mockUpdateCommsConfig.mockImplementationOnce(() => {
      mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: true }));
      return Promise.reject(new Error('failed to enable comms'));
    });

    fireEvent.click(roapiSwitch());
    fireEvent.click(screen.getByText('Save Configuration'));
    await screen.findByText(/Failed to save config/);
    await waitFor(() => expect(screen.queryByText('Unsaved changes')).toBeNull());
    expect(screen.getByText('Save Configuration')).toBeEnabled();
    expect(roapiSwitch()).toHaveAttribute('aria-checked', 'true');

    fireEvent.click(roapiSwitch());

    expect(await save()).toEqual({
      enableComms: true, controlSource: ControlSource.OPENVLM, roapiEnabled: false,
    });
  });

  it('is clean after a save that follows a failed load', async () => {
    mockFetchSuccess();
    mockGetCommsConfig.mockRejectedValueOnce(new Error('rpc unavailable'));
    mockGetCommsConfig.mockResolvedValue(saved({ commsEnabled: false }));
    const { container } = render(<SettingsPage />);
    await screen.findByText('OpenMANETd Configuration');

    clickCommsToggle(container);
    await save();

    await waitFor(() => expect(roapiSwitch()).toBeEnabled());
    expect(screen.getByText('Save Configuration')).toBeDisabled();
  });

  it('can switch ROAPI off again when only the debug write failed', async () => {
    await renderSaved();
    vi.stubGlobal('fetch', vi.fn(() => Promise.resolve({ ok: false, status: 500 })));
    mockUpdateCommsConfig.mockImplementationOnce(() => {
      mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: true }));
      return Promise.resolve({});
    });
    fireEvent.click(roapiSwitch());
    fireEvent.click(screen.getAllByRole('button', { name: 'Off' })[0]);
    fireEvent.click(screen.getByText('Save Configuration'));
    await screen.findByText(/Failed to save config/);

    fireEvent.click(roapiSwitch());
    fireEvent.click(screen.getByText('Save Configuration'));

    await waitFor(() => expect(mockUpdateCommsConfig).toHaveBeenCalledTimes(2));
    expect(mockUpdateCommsConfig.mock.calls[1][0].roapiEnabled).toBe(false);
  });

  it('hides the switch when the node\'s comms settings could not be read', async () => {
    mockFetchSuccess();
    mockGetCommsConfig.mockRejectedValue(new Error('rpc unavailable'));
    render(<SettingsPage />);
    await screen.findByText('OpenMANETd Configuration');

    expect(screen.queryByRole('switch', { name: 'Radio over API' })).toBeNull();
    expect(screen.queryByText('Radio over API')).toBeNull();
  });
});

const ANYBODY = 'Any device that can reach this node can connect and talk.';
const NEEDS_TOKEN = 'The device needs the token in roapi.token on the node.';

describe('TestSettingsRoapiToken', () => {
  it('comes with ROAPI, and is off until it is turned on', async () => {
    await renderSaved();
    expect(tokenSwitch()).toBeNull();
    expect(screen.queryByText(ANYBODY)).toBeNull();

    fireEvent.click(roapiSwitch());

    expect(tokenSwitch()).toHaveAttribute('aria-checked', 'false');
    expect(tokenSwitch()).toHaveAccessibleDescription(ANYBODY);
    // Below the switch that it belongs to.
    expect(roapiSwitch().compareDocumentPosition(tokenSwitch())).toBe(Node.DOCUMENT_POSITION_FOLLOWING);
  });

  it.each([
    ['any device', false, ANYBODY],
    ['the token', true, NEEDS_TOKEN],
  ])('says who can connect with %s', async (_, roapiTokenRequired, hint) => {
    await renderSaved({ roapiEnabled: true, roapiTokenRequired });

    expect(tokenSwitch()).toHaveAttribute('aria-checked', String(roapiTokenRequired));
    expect(tokenSwitch()).toHaveAccessibleDescription(hint);
    expect(saveButton()).toBeDisabled();

    fireEvent.click(tokenSwitch());

    expect(tokenSwitch()).toHaveAccessibleDescription(roapiTokenRequired ? ANYBODY : NEEDS_TOKEN);
    expect(screen.getByText('Unsaved changes')).toBeTruthy();
  });

  it.each([
    ['ROAPI is off', { roapiEnabled: false, roapiTokenRequired: true }],
    ['ROAPI is not available', { roapiEnabled: true, roapiAvailable: false, roapiTokenRequired: true }],
    ['the node does not know the setting', { roapiEnabled: true, roapiTokenRequired: undefined }],
  ])('is hidden while %s', async (_, held) => {
    await renderSaved(held);

    expect(roapiSwitch()).toBeTruthy();
    expect(tokenSwitch()).toBeNull();
    expect(screen.queryByText(ANYBODY)).toBeNull();
    expect(screen.queryByText(NEEDS_TOKEN)).toBeNull();
  });

  it('is hidden while a source without ROAPI is picked', async () => {
    mockGetRoapiStatus.mockReturnValue(new Promise(() => {})); // not what this is about
    await renderSaved({ roapiEnabled: true });

    pickSource('web');
    expect(tokenSwitch()).toBeNull();

    pickSource('nanoptt');
    expect(tokenSwitch()).toBeTruthy();
  });

  // The node then asks for no token, whatever the setting says.
  it('is hidden while the login is off', async () => {
    authEnabledRef.current = false;
    await renderSaved({ roapiEnabled: true, roapiTokenRequired: true });

    expect(roapiSwitch()).toBeTruthy();
    expect(tokenSwitch()).toBeNull();
    expect(screen.queryByText(NEEDS_TOKEN)).toBeNull();
  });

  it.each([[false, true], [true, false]])('saves a change from %s to %s alone', async (from, to) => {
    await renderSaved({ roapiEnabled: true, roapiTokenRequired: from });

    fireEvent.click(tokenSwitch());

    expect(await save()).toEqual({
      enableComms: true, controlSource: ControlSource.OPENVLM, roapiTokenRequired: to,
    });
  });

  it('is saved together with ROAPI', async () => {
    await renderSaved();

    fireEvent.click(roapiSwitch());
    fireEvent.click(tokenSwitch());

    expect(await save()).toEqual({
      enableComms: true, controlSource: ControlSource.OPENVLM, roapiEnabled: true, roapiTokenRequired: true,
    });
  });

  it.each([[false], [true]])('leaves %s out when only ROAPI changed', async (roapiTokenRequired) => {
    await renderSaved({ roapiTokenRequired });

    fireEvent.click(roapiSwitch());

    expect(await save()).toEqual({ enableComms: true, controlSource: ControlSource.OPENVLM, roapiEnabled: true });
  });

  it('is left out after it was changed back', async () => {
    await renderSaved({ roapiEnabled: true });

    fireEvent.click(tokenSwitch());
    fireEvent.click(tokenSwitch());
    expect(saveButton()).toBeDisabled();
    fireEvent.click(commsToggle());

    expect(await save()).not.toHaveProperty('roapiTokenRequired');
  });

  it('takes the node\'s value into the form after a save', async () => {
    await renderSaved({ roapiEnabled: true });
    // The token was required elsewhere after this page loaded.
    mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: true, roapiTokenRequired: true }));
    fireEvent.click(commsToggle());

    expect(await save()).not.toHaveProperty('roapiTokenRequired');

    await waitFor(() => expect(tokenSwitch()).toHaveAttribute('aria-checked', 'true'));
    expect(saveButton()).toBeDisabled();
  });

  it('previews the setting once it is on, or in the file', async () => {
    const { container } = await renderSaved({ roapiEnabled: true });
    fireEvent.click(screen.getByText('Raw Configuration (YAML)'));
    const yaml = () => container.querySelector('pre').textContent;
    expect(yaml()).toContain('  roapi:\n    enable: true\n');
    expect(yaml()).not.toContain('requireToken');

    fireEvent.click(tokenSwitch());

    expect(yaml()).toContain('  roapi:\n    enable: true\n    requireToken: true\n');
  });

  it('previews the setting that was turned off over a file that has it', async () => {
    mockFetchSuccess(HOSTNAME_RESPONSE, { comms: { roapi: { requireToken: true, enable: true, talkgroup: 3 } } });
    mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: true, roapiTokenRequired: true }));
    const { container } = render(<SettingsPage />);
    await screen.findByText('OpenMANETd Configuration');
    fireEvent.click(screen.getByText('Raw Configuration (YAML)'));

    fireEvent.click(tokenSwitch());

    expect(container.querySelector('pre').textContent)
      .toContain('  roapi:\n    requireToken: false\n    enable: true\n    talkgroup: 3\n');
  });
});

// Whoever turned the lock on must not read that it is saved while the node is open.
describe('TestSettingsRoapiTokenFailedSave', () => {
  async function failOn(held) {
    await renderSaved({ roapiEnabled: true });
    fireEvent.click(tokenSwitch());
    failUpdate(held);
    await saveAndFail();
    expect(tokenSwitch()).toHaveAttribute('aria-checked', 'true');
  }

  it('is saved again when the node kept it but comms did not start', async () => {
    await failOn({ roapiEnabled: true, roapiTokenRequired: true });

    expect(screen.queryByText('Unsaved changes')).toBeNull();
    expect(await saveAgain()).toEqual({ enableComms: true, controlSource: ControlSource.OPENVLM });
    await waitFor(() => expect(saveButton()).toBeDisabled());
  });

  it('stays unsaved when the node did not take it', async () => {
    await failOn({ roapiEnabled: true });

    expect(screen.getByText('Unsaved changes')).toBeTruthy();
    expect(await saveAgain()).toHaveProperty('roapiTokenRequired', true);
  });

  it('leaves nothing to send when the node did not take it and it is turned back', async () => {
    await failOn({ roapiEnabled: true });

    fireEvent.click(tokenSwitch());

    expect(saveButton()).toBeDisabled();
  });

  it.each([[true], [false]])('is sent as %s when nothing could be read back', async (roapiTokenRequired) => {
    await failOn(null);

    expect(screen.getByText('Unsaved changes')).toBeTruthy();
    if (!roapiTokenRequired) fireEvent.click(tokenSwitch());

    expect(await saveAgain({ roapiEnabled: true })).toHaveProperty('roapiTokenRequired', roapiTokenRequired);
  });

  it('follows the node when something else could not be saved nor read back', async () => {
    await renderSaved({ roapiEnabled: true });
    mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: true, roapiTokenRequired: true }));
    pickSource('nanoptt');
    failUpdate(null);
    await saveAndFail();

    expect(tokenSwitch()).toHaveAttribute('aria-checked', 'true');
    expect(await saveAgain({ roapiEnabled: true, roapiTokenRequired: true })).not.toHaveProperty('roapiTokenRequired');
  });

  it('keeps what was sent when a save cannot be read back', async () => {
    await renderSaved({ roapiEnabled: true });
    fireEvent.click(tokenSwitch());
    mockUpdateCommsConfig.mockImplementationOnce(() => {
      mockGetCommsConfig.mockRejectedValue(new Error('gone'));
      return Promise.resolve({});
    });
    fireEvent.click(saveButton());
    await screen.findByText(READ_BACK);

    expect(tokenSwitch()).toHaveAttribute('aria-checked', 'true');
    expect(saveButton()).toBeDisabled();
  });
});

describe('TestSettingsRoapiAvailability', () => {
  const expectUnavailable = () => {
    expect(roapiSwitch()).toBeDisabled();
    expect(roapiSwitch()).toHaveAccessibleDescription(UNAVAILABLE);
    expect(screen.getByText(UNAVAILABLE)).toBeTruthy();
  };
  const expectAvailable = () => {
    expect(roapiSwitch()).toBeEnabled();
    expect(screen.queryByText(UNAVAILABLE)).toBeNull();
  };

  it('is disabled when the saved settings say it is not available', async () => {
    await renderSaved({ roapiAvailable: false, roapiEnabled: true });

    expectUnavailable();
    expect(statusLine()).toBeNull();
  });

  it.each(['web', 'roip', 'bs22', 'bluealsa_xevent'])('is disabled when %s is picked', async (source) => {
    await renderSaved({ roapiEnabled: true });

    pickSource(source);

    expectUnavailable();
    expect(statusLine()).toBeNull();
  });

  it.each(['openvlm', 'nanoptt', 'none'])('is enabled when %s is picked over a saved roip', async (source) => {
    await renderSaved({ controlSource: ControlSource.ROIP, roapiAvailable: false });
    expectUnavailable();

    pickSource(source);

    expectAvailable();
  });

  // Bluetooth PTT is on: the node says no although the source would allow it.
  it.each(['nanoptt', 'none'])('stays disabled when %s is picked over a saved openvlm', async (source) => {
    await renderSaved({ roapiAvailable: false });

    pickSource(source);

    expectUnavailable();
  });

  it('asks the node again after a save', async () => {
    await renderSaved({ controlSource: ControlSource.ROIP, roapiAvailable: false, roapiEnabled: true });
    pickSource('openvlm');
    mockUpdateCommsConfig.mockImplementationOnce(() => {
      // Bluetooth PTT is on, which the page could not know before.
      mockGetCommsConfig.mockResolvedValue(saved({ roapiAvailable: false, roapiEnabled: true }));
      return Promise.resolve({});
    });

    await save();

    await waitFor(expectUnavailable);
  });

  it('shows the device after a save made it available', async () => {
    await renderSaved();
    mockUpdateCommsConfig.mockImplementationOnce(() => {
      mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: true }));
      return Promise.resolve({});
    });
    fireEvent.click(roapiSwitch());

    await save();

    await waitFor(() => expect(statusLine()).toBeTruthy());
    expect(screen.getByText('Save Configuration')).toBeDisabled();
  });
});

describe('TestSettingsRoapiStatusLine', () => {
  it('shows the device when ROAPI is on, saved, available and comms is on', async () => {
    mockGetRoapiStatus.mockResolvedValue({
      connected: true, name: 'gw', version: '', connectedFor: { seconds: 60n },
    });
    await renderSaved({ roapiEnabled: true });

    await waitFor(() => expect(statusLine()).toHaveTextContent('gw, connected 1 min'));
  });

  it.each([
    ['ROAPI is off', { roapiEnabled: false }],
    ['ROAPI is not available', { roapiEnabled: true, roapiAvailable: false }],
    ['comms is off', { roapiEnabled: true, commsEnabled: false }],
  ])('is not shown when %s', async (_, overrides) => {
    await renderSaved(overrides);

    expect(statusLine()).toBeNull();
    expect(mockGetRoapiStatus).not.toHaveBeenCalled();
  });

  // The pick makes the switch usable, but the node has not said it is available.
  it('is not shown for a pick that is not saved yet', async () => {
    await renderSaved({ controlSource: ControlSource.ROIP, roapiEnabled: true, roapiAvailable: false });

    pickSource('openvlm');

    expect(roapiSwitch()).toBeEnabled();
    expect(statusLine()).toBeNull();
  });

  it('follows the saved settings, not the unsaved ones', async () => {
    await renderSaved();
    fireEvent.click(roapiSwitch());
    expect(statusLine()).toBeNull();
    cleanup();

    await renderSaved({ roapiEnabled: true });
    fireEvent.click(roapiSwitch());
    expect(statusLine()).toBeTruthy();
    cleanup();

    const off = await renderSaved({ roapiEnabled: true, commsEnabled: false });
    clickCommsToggle(off.container);
    expect(statusLine()).toBeNull();
  });
});

describe('TestSettingsRoapiYaml', () => {
  it('previews a changed switch', async () => {
    const { container } = await renderSaved();
    fireEvent.click(screen.getByText('Raw Configuration (YAML)'));
    expect(container.querySelector('pre').textContent).not.toContain('roapi');

    fireEvent.click(roapiSwitch());

    expect(container.querySelector('pre').textContent).toContain('  roapi:\n    enable: true\n');
  });
});

// ---------------------------------------------------------------------------
// Saves that fail, cannot be read back, or are still running
// ---------------------------------------------------------------------------

const READ_BACK = 'Configuration saved, but the settings could not be read back. '
  + 'Reload the page to see what the node holds.';

// The hostname button says Saving... too, so go by the row.
const saveButton = () => document.querySelector('.settings-save-row button');
const debugToggle = () => screen.getByText('Debug Mode').parentElement.querySelector('button');
const commsToggle = () => screen.getByText('Comms Radio').parentElement.querySelector('button');
const sent = () => mockUpdateCommsConfig.mock.calls.at(-1)[0];

/** The update fails; afterwards the node answers reads with `held`, or not at all. */
function failUpdate(held) {
  mockUpdateCommsConfig.mockImplementationOnce(() => {
    if (held) mockGetCommsConfig.mockResolvedValue(saved(held));
    else mockGetCommsConfig.mockRejectedValue(new Error('gone'));
    return Promise.reject(new Error('failed to enable comms'));
  });
}

async function saveAndFail() {
  fireEvent.click(saveButton());
  await screen.findByText(/Failed to save config/);
  await waitFor(() => expect(saveButton()).toHaveTextContent('Save Configuration'));
}

/** Saves after a failure; the node answers again. Returns what was sent. */
async function saveAgain(held) {
  const before = mockUpdateCommsConfig.mock.calls.length;
  if (held) mockGetCommsConfig.mockResolvedValue(saved(held));
  expect(saveButton()).toBeEnabled();
  await save();
  expect(mockUpdateCommsConfig).toHaveBeenCalledTimes(before + 1);
  return sent();
}

const WEB_KEPT = { controlSource: ControlSource.WEB, roapiAvailable: false };

describe('TestSettingsFailedSave', () => {
  async function failOnWeb(held) {
    const view = await renderSaved();
    pickSource('web');
    failUpdate(held);
    await saveAndFail();
    return view;
  }

  it('keeps a choice the node holds visible and lets it be saved again', async () => {
    await failOnWeb(WEB_KEPT);

    expect(sourceList()).toHaveTextContent('Web UI');
    expect(screen.queryByText('Unsaved changes')).toBeNull();
    expect(await saveAgain()).toEqual({ enableComms: true, controlSource: ControlSource.WEB });
    await waitFor(() => expect(saveButton()).toBeDisabled());
  });

  it('judges the next pick by the source the node holds', async () => {
    await failOnWeb(WEB_KEPT);

    pickSource('nanoptt');

    expect(roapiSwitch()).toBeEnabled();
  });

  it('can go back to the old source after the node kept the new one', async () => {
    await failOnWeb(WEB_KEPT);

    pickSource('openvlm');

    expect(screen.getByText('Unsaved changes')).toBeTruthy();
    expect(await saveAgain()).toEqual({ enableComms: true, controlSource: ControlSource.OPENVLM });
  });

  it('keeps a choice the node did not take as unsaved', async () => {
    await failOnWeb({});

    expect(sourceList()).toHaveTextContent('Web UI');
    expect(screen.getByText('Unsaved changes')).toBeTruthy();
    expect(await saveAgain()).toEqual({ enableComms: true, controlSource: ControlSource.WEB });
  });

  it('keeps the choice and lets it be saved when nothing can be read back', async () => {
    await failOnWeb(null);

    expect(sourceList()).toHaveTextContent('Web UI');
    expect(screen.getByText('Unsaved changes')).toBeTruthy();
    expect(await saveAgain(WEB_KEPT)).toEqual({ enableComms: true, controlSource: ControlSource.WEB });
  });

  // The node may hold either source, so the form is what has to be sent.
  it('can go back to the old source when nothing can be read back', async () => {
    await failOnWeb(null);

    pickSource('openvlm');

    expect(await saveAgain(WEB_KEPT)).toEqual({ enableComms: true, controlSource: ControlSource.OPENVLM });
  });

  it('can turn comms back on when nothing can be read back', async () => {
    await renderSaved();
    fireEvent.click(commsToggle());
    failUpdate(null);
    await saveAndFail();

    fireEvent.click(commsToggle());

    expect(await saveAgain({ commsEnabled: false })).toEqual({ enableComms: true, controlSource: ControlSource.OPENVLM });
  });

  it.each([
    ['read back', { controlSource: ControlSource.WEB, commsEnabled: false }],
    ['not read back', null],
  ])('shows the node\'s newer value for an untouched setting, %s', async (_, held) => {
    await renderSaved();
    // Comms was switched off elsewhere after this page loaded.
    mockGetCommsConfig.mockResolvedValue(saved({ commsEnabled: false }));
    pickSource('web');
    failUpdate(held);
    await saveAndFail();

    expect(commsToggle()).toHaveTextContent('Disabled');
    expect(await saveAgain(held ? undefined : { ...WEB_KEPT, commsEnabled: false }))
      .toEqual({ enableComms: false, controlSource: ControlSource.WEB });
  });

  it('keeps an edit made while the failing save was running', async () => {
    await renderSaved();
    let reject;
    mockUpdateCommsConfig.mockImplementationOnce(() => new Promise((_, r) => { reject = r; }));
    fireEvent.click(roapiSwitch());
    fireEvent.click(saveButton());
    await waitFor(() => expect(reject).toBeDefined());

    pickSource('nanoptt');
    reject(new Error('failed to enable comms'));
    await screen.findByText(/Failed to save config/);

    expect(sourceList()).toHaveTextContent('nanoPTT');
    expect(screen.getByText('Unsaved changes')).toBeTruthy();
  });
});

describe('TestSettingsReadBackFailure', () => {
  /** The update succeeds and every read after it fails. */
  async function saveUnread() {
    mockUpdateCommsConfig.mockImplementationOnce(() => {
      mockGetCommsConfig.mockRejectedValue(new Error('gone'));
      return Promise.resolve({});
    });
    fireEvent.click(saveButton());
    await screen.findByText(READ_BACK);
  }

  it('says so and keeps what was sent', async () => {
    await renderSaved();
    mockGetCommsConfig.mockResolvedValue(saved({ commsEnabled: false }));
    fireEvent.click(roapiSwitch());

    await saveUnread();

    expect(screen.queryByText('Configuration saved.')).toBeNull();
    expect(commsToggle()).toHaveTextContent('Disabled');
    expect(roapiSwitch()).toHaveAttribute('aria-checked', 'true');
    expect(saveButton()).toBeDisabled();
  });

  it('keeps the node\'s value of the switch when it was not sent', async () => {
    const { container } = await renderSaved();
    mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: true }));
    clickCommsToggle(container);

    await saveUnread();

    expect(roapiSwitch()).toHaveAttribute('aria-checked', 'true');
  });

  it('goes by the picked source when availability is unknown', async () => {
    await renderSaved({ controlSource: ControlSource.ROIP, roapiAvailable: false, roapiEnabled: true });
    pickSource('openvlm');

    await saveUnread();

    expect(roapiSwitch()).toBeEnabled();
    expect(statusLine()).toBeNull();
  });

  it('keeps the known availability when the source did not change', async () => {
    const { container } = await renderSaved({ roapiAvailable: false });
    clickCommsToggle(container);

    await saveUnread();

    expect(roapiSwitch()).toBeDisabled();
  });

  it('drops the warning at the next save', async () => {
    const { container } = await renderSaved();
    clickCommsToggle(container);
    await saveUnread();
    mockGetCommsConfig.mockResolvedValue(saved({ commsEnabled: false }));

    clickCommsToggle(container);
    await save();

    expect(screen.queryByText(READ_BACK)).toBeNull();
  });
});

describe('TestSettingsSaveRunning', () => {
  async function startSave() {
    await renderSaved();
    let resolve;
    mockUpdateCommsConfig.mockImplementationOnce(() => new Promise((r) => { resolve = r; }));
    fireEvent.click(roapiSwitch());
    fireEvent.click(saveButton());
    await waitFor(() => expect(resolve).toBeDefined());
    return () => resolve({});
  }

  it('blocks the save button until the save is over', async () => {
    const finish = await startSave();

    expect(saveButton()).toBeDisabled();

    mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: true }));
    finish();
    await screen.findByText('Configuration saved.');
  });

  it('keeps an edit made while the save was running', async () => {
    const finish = await startSave();

    pickSource('nanoptt');
    fireEvent.click(debugToggle());
    mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: true }));
    finish();
    await screen.findByText('Configuration saved.');

    expect(sourceList()).toHaveTextContent('nanoPTT');
    expect(debugToggle()).toHaveTextContent('On');
    expect(screen.getByText('Unsaved changes')).toBeTruthy();
    expect(saveButton()).toBeEnabled();
  });

  it('leaves a failed debug write unsaved', async () => {
    await renderSaved();
    vi.stubGlobal('fetch', vi.fn(() => Promise.resolve({ ok: false, status: 500 })));
    mockUpdateCommsConfig.mockImplementationOnce(() => {
      mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: true }));
      return Promise.resolve({});
    });
    fireEvent.click(roapiSwitch());
    fireEvent.click(debugToggle());

    await saveAndFail();

    expect(screen.getByText('Unsaved changes')).toBeTruthy();
    expect(saveButton()).toBeEnabled();
  });
});

// ---------------------------------------------------------------------------
// When a failed save may be sent again
// ---------------------------------------------------------------------------

describe('TestSettingsRetryOnlyWhenKept', () => {
  async function failWith(source, held) {
    await renderSaved();
    pickSource(source);
    failUpdate(held);
    await saveAndFail();
  }

  // Nothing changed on the node, so there is nothing to send again.
  it('leaves nothing to send once the form is back on what the node holds', async () => {
    await failWith('web', {});

    pickSource('openvlm');

    expect(saveButton()).toBeDisabled();
  });

  it('saves Debug Mode alone without restarting comms', async () => {
    await failWith('web', {});
    pickSource('openvlm');

    fireEvent.click(debugToggle());
    await save().catch(() => {});

    expect(mockUpdateCommsConfig).toHaveBeenCalledTimes(1);
  });

  it.each([
    ['the source', { controlSource: ControlSource.OPENVLM, roapiEnabled: true }],
    ['the switch', { controlSource: ControlSource.NANOPTT, roapiEnabled: false }],
    ['comms', { controlSource: ControlSource.NANOPTT, roapiEnabled: true, commsEnabled: false }],
  ])('does not count the request as kept when the node differs in %s', async (_, held) => {
    await renderSaved();
    pickSource('nanoptt');
    fireEvent.click(roapiSwitch());
    failUpdate(held);
    // The node's own values differ from the request in one setting only.
    await saveAndFail();
    pickSource(held.controlSource === ControlSource.OPENVLM ? 'openvlm' : 'nanoptt');
    if (roapiSwitch().getAttribute('aria-checked') !== String(held.roapiEnabled)) {
      fireEvent.click(roapiSwitch());
    }
    if ((commsToggle().textContent === 'Enabled') !== (held.commsEnabled ?? true)) {
      fireEvent.click(commsToggle());
    }

    expect(screen.queryByText('Unsaved changes')).toBeNull();
    expect(saveButton()).toBeDisabled();
  });

  // The node could not be asked, so it may have kept the request.
  it('still sends it again when a later read shows that the node had kept it', async () => {
    await failWith('web', null);
    mockGetCommsConfig.mockResolvedValue(saved(WEB_KEPT));
    pickSource('nanoptt');
    failUpdate(WEB_KEPT);
    await saveAndFail();

    pickSource('web');

    expect(screen.queryByText('Unsaved changes')).toBeNull();
    expect(await saveAgain()).toEqual({ enableComms: true, controlSource: ControlSource.WEB });
  });

  // The first failed save left comms stopped; a later one that the node did not
  // take changes nothing about that.
  it('still sends an earlier kept request again after a later one was not kept', async () => {
    await renderSaved();
    pickSource('web');
    failUpdate(WEB_KEPT);
    await saveAndFail();
    pickSource('nanoptt');
    failUpdate(WEB_KEPT);
    await saveAndFail();

    pickSource('web');

    expect(screen.queryByText('Unsaved changes')).toBeNull();
    expect(await saveAgain()).toEqual({ enableComms: true, controlSource: ControlSource.WEB });
  });
});

describe('TestSettingsUntouchedSettings', () => {
  // Only the switch is changed here; another operator changes something else.
  it.each([
    ['comms turned off', { commsEnabled: false }, { enableComms: false, controlSource: ControlSource.OPENVLM }],
    ['another source picked', { controlSource: ControlSource.NANOPTT },
      { enableComms: true, controlSource: ControlSource.NANOPTT }],
  ])('keeps %s elsewhere after a failure that cannot be read back', async (_, elsewhere, expected) => {
    await renderSaved();
    fireEvent.click(roapiSwitch());
    failUpdate(null);
    await saveAndFail();

    expect(await saveAgain({ roapiEnabled: true, ...elsewhere })).toEqual({ ...expected, roapiEnabled: true });
  });
});

describe('TestSettingsUntouchedSwitch', () => {
  it('is sent, whichever way it is turned, after it was sent and could not be read back', async () => {
    await renderSaved();
    fireEvent.click(roapiSwitch());
    failUpdate(null);
    await saveAndFail();

    fireEvent.click(roapiSwitch());

    expect(await saveAgain({})).toHaveProperty('roapiEnabled', false);
  });

  it.each([
    ['as the page loaded it', false],
    ['changed elsewhere since', true],
  ])('is not sent after a failure that cannot be read back, %s', async (_, onNode) => {
    await renderSaved();
    mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: onNode }));
    pickSource('nanoptt');
    failUpdate(null);
    await saveAndFail();

    expect(roapiSwitch()).toHaveAttribute('aria-checked', String(onNode));
    expect(await saveAgain({ roapiEnabled: onNode })).not.toHaveProperty('roapiEnabled');
  });
});

// ---------------------------------------------------------------------------
// Uncovered paths
// ---------------------------------------------------------------------------

describe('TestSettingsSaveRequests', () => {
  it('sends ROIP when it is picked', async () => {
    await renderSaved();

    pickSource('roip');

    expect(await save()).toEqual({ enableComms: true, controlSource: ControlSource.ROIP });
  });

  it('writes Debug Mode alone without a comms update', async () => {
    await renderSaved();

    fireEvent.click(debugToggle());
    fireEvent.click(saveButton());
    await screen.findByText('Configuration saved.');

    expect(mockUpdateCommsConfig).not.toHaveBeenCalled();
  });

  it('previews a switch that was turned off over an enabled file', async () => {
    mockFetchSuccess(HOSTNAME_RESPONSE, { comms: { roapi: { enable: true, talkgroup: 3 } } });
    mockGetCommsConfig.mockResolvedValue(saved({ roapiEnabled: true }));
    const { container } = render(<SettingsPage />);
    await screen.findByText('OpenMANETd Configuration');
    fireEvent.click(screen.getByText('Raw Configuration (YAML)'));

    fireEvent.click(roapiSwitch());

    expect(container.querySelector('pre').textContent)
      .toContain('  roapi:\n    enable: false\n    talkgroup: 3\n');
  });
});

// ---------------------------------------------------------------------------
// Messages beside the form that they belong to
// ---------------------------------------------------------------------------

describe('TestSettingsMessages', () => {
  const panel = (title) => screen.getByRole('heading', { name: title }).closest('.lat-panel');
  const region = (title) => within(panel(title)).getByRole('status');

  /** The one place the message shows: the live region of that panel. */
  function expectOnlyIn(title, text) {
    expect(screen.getAllByText(text)).toHaveLength(1);
    expect(region(title)).toContainElement(screen.getByText(text));
    // A live role inside the region would make it be read twice.
    expect(region(title).querySelector('[role], [aria-live]')).toBeNull();
  }

  const failPosts = () => vi.stubGlobal('fetch', vi.fn(() => Promise.resolve({ ok: false, status: 500 })));
  const PANELS = ['Hostname', 'Service Control', 'OpenMANETd Configuration'];

  // A region that appears together with its text is often not announced.
  it('has an empty live region in each form before there is a message', async () => {
    await renderSaved();

    PANELS.forEach((title) => expect(region(title)).toBeEmptyDOMElement());
  });

  it.each([
    ['Configuration saved.', 'ok', () => {}],
    ['Failed to save config: rpc unavailable', 'crit',
      () => mockUpdateCommsConfig.mockRejectedValueOnce(new Error('rpc unavailable'))],
    [READ_BACK, 'warn', () => mockUpdateCommsConfig.mockImplementationOnce(() => {
      mockGetCommsConfig.mockRejectedValue(new Error('gone'));
      return Promise.resolve({});
    })],
  ])('shows "%s" beside Save Configuration', async (text, tone, arrange) => {
    await renderSaved();
    arrange();

    fireEvent.click(roapiSwitch());
    fireEvent.click(saveButton());
    await screen.findByText(text);

    expectOnlyIn('OpenMANETd Configuration', text);
    expect(screen.getByText(text)).toHaveClass('lat-alert', tone);
    expect(saveButton().parentElement).toContainElement(region('OpenMANETd Configuration'));
  });

  async function saveHostname() {
    fireEvent.change(screen.getByDisplayValue('my-device'), { target: { value: 'new-host' } });
    fireEvent.click(within(panel('Hostname')).getByRole('button', { name: 'Save' }));
  }

  it('shows the hostname messages beside its Save', async () => {
    await renderSaved();
    await saveHostname();
    await screen.findByText('Hostname saved.');
    expectOnlyIn('Hostname', 'Hostname saved.');
    cleanup();

    await renderSaved();
    failPosts();
    await saveHostname();
    await screen.findByText('Failed to save hostname: HTTP 500');
    expectOnlyIn('Hostname', 'Failed to save hostname: HTTP 500');
  });

  it.each([
    ['openmanetd restart requested.', { success: true, message: '' }],
    ['Failed to restart: busy', { success: false, message: 'busy' }],
  ])('shows "%s" beside the restart button', async (text, response) => {
    await renderSaved();
    mockExecuteQuickAction.mockResolvedValueOnce(response);

    fireEvent.click(screen.getByText('Restart openmanetd'));
    await screen.findByText(text);

    expectOnlyIn('Service Control', text);
  });

  const never = () => new Promise(() => {});

  it.each([
    ['another configuration save', 'OpenMANETd Configuration', async () => {
      fireEvent.click(roapiSwitch());
      await save();
    }, () => {
      mockUpdateCommsConfig.mockImplementationOnce(never);
      fireEvent.click(roapiSwitch());
      fireEvent.click(saveButton());
    }],
    ['another hostname save', 'Hostname', async () => {
      await saveHostname();
      await screen.findByText('Hostname saved.');
    }, () => {
      vi.stubGlobal('fetch', vi.fn(never));
      fireEvent.change(screen.getByDisplayValue('new-host'), { target: { value: 'third-host' } });
      fireEvent.click(within(panel('Hostname')).getByRole('button', { name: 'Save' }));
    }],
    // The restart button stays off for a while after a click, so another form's
    // message is the one in view.
    ['a restart', 'Hostname', async () => {
      await saveHostname();
      await screen.findByText('Hostname saved.');
    }, () => {
      mockExecuteQuickAction.mockImplementationOnce(never);
      fireEvent.click(screen.getByText('Restart openmanetd'));
    }],
  ])('drops the message while %s runs', async (_, title, first, second) => {
    await renderSaved();
    await first();
    expect(region(title)).not.toBeEmptyDOMElement();

    second();

    await waitFor(() => expect(region(title)).toBeEmptyDOMElement());
  });

  it('keeps one message at a time across the forms', async () => {
    await renderSaved();
    await saveHostname();
    await screen.findByText('Hostname saved.');

    fireEvent.click(roapiSwitch());
    await save();

    expect(region('Hostname')).toBeEmptyDOMElement();
  });

  // The button may be at the bottom edge of a phone's screen.
  it('scrolls a new message into view without taking the focus', async () => {
    const scrolled = [];
    Element.prototype.scrollIntoView = function scrollIntoView(options) {
      scrolled.push([this.textContent, options]);
    };
    try {
      await renderSaved();
      expect(scrolled).toEqual([]);
      const hostname = screen.getByDisplayValue('my-device');
      hostname.focus();

      fireEvent.click(roapiSwitch());
      await save();

      await waitFor(() => expect(scrolled).toEqual([['Configuration saved.', { block: 'nearest' }]]));
      expect(document.activeElement).toBe(hostname);
    } finally {
      delete Element.prototype.scrollIntoView;
    }
  });
});
