// =============================================================================
// roapiApi.test.js — Tests for fetchRoapiStatus
// =============================================================================

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { createRouterTransport, ConnectError, Code } from '@connectrpc/connect';
import { RoapiService } from '../../gen/openmanet/roapi/v1/roapi_service_pb.js';

async function load(handlers) {
  const transport = createRouterTransport(({ service }) => {
    service(RoapiService, handlers);
  });
  vi.doMock('../../services/connectClient.js', () => ({ transport }));
  return import('../../services/roapiApi.js');
}

describe('TestFetchRoapiStatus', () => {
  beforeEach(() => {
    vi.resetModules();
  });

  afterEach(() => {
    vi.doUnmock('../../services/connectClient.js');
  });

  it('maps a connected device', async () => {
    const api = await load({
      getRoapiStatus() {
        return {
          connected: true,
          name: 'uvpro-gateway',
          version: '0.13.0',
          address: '10.0.0.2:5000',
          connectedFor: { seconds: 8040n, nanos: 900000000 },
        };
      },
    });

    expect(await api.fetchRoapiStatus()).toEqual({
      connected: true, name: 'uvpro-gateway', version: '0.13.0', connectedForSec: 8040,
    });
  });

  it('maps a missing connected_for to zero when nobody is connected', async () => {
    const api = await load({ getRoapiStatus: () => ({}) });

    expect(await api.fetchRoapiStatus()).toEqual({
      connected: false, name: '', version: '', connectedForSec: 0,
    });
  });

  it('returns null on an error', async () => {
    const api = await load({
      getRoapiStatus() {
        throw new ConnectError('boom', Code.Unavailable);
      },
    });

    expect(await api.fetchRoapiStatus()).toBeNull();
  });

  // A poll that never answers would otherwise pile up behind the next ones.
  it('bounds a poll to less than the poll interval', async () => {
    let timeoutMs;
    const api = await load({
      getRoapiStatus(req, context) {
        timeoutMs = context.timeoutMs();
        return {};
      },
    });

    await api.fetchRoapiStatus();

    expect(timeoutMs).toBeGreaterThan(0);
    expect(timeoutMs).toBeLessThan(5000);
  });
});
