// =============================================================================
// Settings.test.jsx — Tests for device settings page
// =============================================================================

import { ControlSource } from '../../gen/openmanet/comms/v1/config_pb.js';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen, fireEvent, waitFor, cleanup } from '@testing-library/react';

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
const sourceList = () => screen.getByRole('button', { name: 'Control Source' });
const statusLine = () => screen.queryByRole('group', { name: 'Radio over API device' });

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
    await waitFor(() => expect(screen.getByText('Save Configuration')).toBeDisabled());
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

  it('hides the switch when the settings cannot be read after a save', async () => {
    await renderSaved();
    mockUpdateCommsConfig.mockImplementationOnce(() => {
      mockGetCommsConfig.mockRejectedValue(new Error('gone'));
      return Promise.resolve({});
    });
    fireEvent.click(roapiSwitch());

    await save();

    await waitFor(() => expect(screen.queryByRole('switch', { name: 'Radio over API' })).toBeNull());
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
