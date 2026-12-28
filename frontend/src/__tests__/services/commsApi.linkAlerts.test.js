// =============================================================================
// commsApi.linkAlerts.test.js — fetchLinkAlerts / updateLinkAlerts mapping
// =============================================================================

import { describe, it, expect, vi, beforeEach } from 'vitest';
import { createRouterTransport, ConnectError, Code } from '@connectrpc/connect';
import { CommsService } from '../../gen/openmanet/comms/v1/comms_service_pb.js';
import { LinkStatus } from '../../gen/openmanet/comms/v1/status_pb.js';

vi.mock('../../services/connectClient.js', () => ({ transport: {} }));

describe('TestLinkAlertsApi', () => {
  beforeEach(() => {
    vi.resetModules();
  });

  async function load(handlers) {
    const transport = createRouterTransport(({ service }) => {
      service(CommsService, handlers);
    });
    vi.doMock('../../services/connectClient.js', () => ({ transport }));
    return import('../../services/commsApi.js');
  }

  it('fetchLinkAlerts maps config, link and suppressed', async () => {
    const api = await load({
      getLinkAlertsConfig() {
        return {
          config: {
            noPeersBlockEnabled: true,
            restoredToneEnabled: false,
            restoredAfter: { seconds: 300n },
          },
          link: {
            status: LinkStatus.ISOLATED,
            reachableNodes: 0,
            isolatedSince: { seconds: 1700000000n },
            isolatedFor: { seconds: 134n },
            lastOutage: { seconds: 252n },
          },
          alertsSuppressed: true,
          peerTimeout: { seconds: 15n },
        };
      },
    });

    expect(await api.fetchLinkAlerts()).toEqual({
      noPeersBlock: true,
      restoredTone: false,
      restoredAfterSec: 300,
      alertsSuppressed: true,
      controlSource: 0,
      peerTimeoutSec: 15,
      link: {
        status: 'isolated',
        reachableNodes: 0,
        isolatedSinceMs: 1700000000000,
        isolatedForSec: 134,
        lastOutageSec: 252,
      },
    });
  });

  it('fetchLinkAlerts maps unset link fields to unknown and null', async () => {
    const api = await load({
      getLinkAlertsConfig() {
        return { config: { restoredAfter: { seconds: 180n } } };
      },
    });

    const res = await api.fetchLinkAlerts();
    expect(res.link).toEqual({
      status: 'unknown',
      reachableNodes: 0,
      isolatedSinceMs: null,
      isolatedForSec: null,
      lastOutageSec: null,
    });
    expect(res.alertsSuppressed).toBe(false);
    expect(res.controlSource).toBe(0);
    expect(res.peerTimeoutSec).toBe(10);
  });

  it('fetchLinkAlerts passes the control source on', async () => {
    const api = await load({
      getLinkAlertsConfig: () => ({ controlSource: 7, alertsSuppressed: true }),
    });

    expect((await api.fetchLinkAlerts()).controlSource).toBe(7);
  });

  it('fetchLinkAlerts returns null on ConnectError', async () => {
    const api = await load({
      getLinkAlertsConfig() {
        throw new ConnectError('boom', Code.Unavailable);
      },
    });
    expect(await api.fetchLinkAlerts()).toBeNull();
  });

  it('updateLinkAlerts sends only provided fields with bigint seconds', async () => {
    let seen;
    const api = await load({
      updateLinkAlertsConfig(req) {
        seen = req;
        return {
          config: {
            noPeersBlockEnabled: true,
            restoredToneEnabled: true,
            restoredAfter: { seconds: 600n },
          },
        };
      },
    });

    const res = await api.updateLinkAlerts({ restoredAfterSec: 600 });

    expect(seen.restoredAfter.seconds).toBe(600n);
    expect(seen.noPeersBlockEnabled).toBeUndefined();
    expect(seen.restoredToneEnabled).toBeUndefined();
    expect(res).toEqual({ noPeersBlock: true, restoredTone: true, restoredAfterSec: 600 });
  });

  it('updateLinkAlerts returns null on ConnectError', async () => {
    const api = await load({
      updateLinkAlertsConfig() {
        throw new ConnectError('bad', Code.InvalidArgument);
      },
    });
    expect(await api.updateLinkAlerts({ noPeersBlock: false })).toBeNull();
  });

  // A write that never answers would otherwise hold that setting's queue.
  it('bounds an update with a timeout', async () => {
    let timeoutMs;
    const api = await load({
      updateLinkAlertsConfig(req, context) {
        timeoutMs = context.timeoutMs();
        return { config: { noPeersBlockEnabled: true, restoredToneEnabled: true, restoredAfter: { seconds: 180n } } };
      },
    });

    await api.updateLinkAlerts({ noPeersBlock: true });

    expect(timeoutMs).toBeGreaterThan(0);
    expect(timeoutMs).toBeLessThanOrEqual(10000);
  });
});
