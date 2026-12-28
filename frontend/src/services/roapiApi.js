// =============================================================================
// roapiApi.js — Radio over API device status via ConnectRPC
// =============================================================================
//
// Thin wrapper over RoapiService.GetRoapiStatus. It takes the normal login; the
// radio device's own access token never reaches the browser.

import { createClient } from '@connectrpc/connect';
import { transport } from './connectClient.js';
import { RoapiService } from '../gen/openmanet/roapi/v1/roapi_service_pb.js';

const roapiClient = createClient(RoapiService, transport);

// Shorter than the page's poll interval, so that polls never pile up.
const STATUS_TIMEOUT_MS = 4000;

// Returns { connected, name, version, connectedForSec }, or null on error.
// connectedForSec is 0 when nobody is connected. name and version come from the
// device, so render them as text only. A field the server leaves out arrives as
// its proto3 default, so only the message connected_for can be missing.
export async function fetchRoapiStatus() {
  try {
    const resp = await roapiClient.getRoapiStatus({}, { timeoutMs: STATUS_TIMEOUT_MS });
    return {
      connected: resp.connected === true,
      name: resp.name,
      version: resp.version,
      connectedForSec: Number(resp.connectedFor?.seconds ?? 0n),
    };
  } catch {
    return null;
  }
}
