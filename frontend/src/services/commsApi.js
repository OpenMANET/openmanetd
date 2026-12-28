// =============================================================================
// commsApi.js — Comms service status via ConnectRPC
// =============================================================================
//
// Fetches comms status (active channel, codec, ptime, RTT) from the
// openmanetd ConnectRPC backend. Thin wrapper over CommsService.GetCommsStatus.

import { createClient } from '@connectrpc/connect';
import { transport } from './connectClient.js';
import { CommsService } from '../gen/openmanet/comms/v1/comms_service_pb.js';
import { LinkStatus } from '../gen/openmanet/comms/v1/status_pb.js';

const commsClient = createClient(CommsService, transport);
const UPDATE_TIMEOUT_MS = 10000;

// Fetches comms status. Returns a mapped object on success, or null on error
// (caller is expected to render placeholders when null).
//
// Shape:
//   {
//     activeChannel: number,    // 0 when no channel is active
//     availableChannels: number[],
//     codec: string,            // "OPUS 32K" or '' when disabled
//     ptimeMs: number,          // 20 or 0 when disabled
//     rttMs: number,            // 0 when no measurement available
//     callsign: string,
//   }
export async function fetchCommsStatus() {
  try {
    const resp = await commsClient.getCommsStatus({});
    return {
      activeChannel: resp.activeTalkgroup ?? 0,
      availableChannels: resp.availableTalkgroups ?? [],
      codec: resp.codec ?? '',
      ptimeMs: resp.ptimeMs ?? 0,
      rttMs: resp.roundTripMs ?? 0,
      callsign: resp.callsign ?? '',
    };
  } catch {
    return null;
  }
}

// Fetches the device's hardware mixer state (AudioMixerState message:
// { available, speakerVolume?, micVolume?, agcEnabled?, speakerControl,
// micControl, agcControl }). Returns null on transport error.
export async function fetchAudioMixer() {
  try {
    const resp = await commsClient.getAudioMixer({});
    return resp.state ?? null;
  } catch {
    return null;
  }
}

// Applies a partial device mixer update. fields: { speakerVolume?,
// micVolume?, agcEnabled? } — omit a field to leave it unchanged.
// Returns the resulting state, or null on error.
export async function updateAudioMixer(fields) {
  try {
    const resp = await commsClient.updateAudioMixer(fields);
    return resp.state ?? null;
  } catch {
    return null;
  }
}

// Matches the daemon's default when the response carries no peer timeout.
const DEFAULT_PEER_TIMEOUT_SEC = 10;

function mapLinkConfig(cfg) {
  return {
    noPeersBlock: cfg?.noPeersBlockEnabled === true,
    restoredTone: cfg?.restoredToneEnabled === true,
    restoredAfterSec: Number(cfg?.restoredAfter?.seconds ?? 0n),
  };
}

function mapLinkStatus(status) {
  if (status === LinkStatus.CONNECTED) return 'connected';
  if (status === LinkStatus.ISOLATED) return 'isolated';
  return 'unknown';
}

// Fetches the mesh link alert settings plus live link state. Returns
//   { noPeersBlock, restoredTone, restoredAfterSec, alertsSuppressed,
//     controlSource (ControlSource enum), peerTimeoutSec (10 when absent),
//     link: { status: 'unknown'|'connected'|'isolated', reachableNodes,
//             isolatedSinceMs: number|null, isolatedForSec: number|null,
//             lastOutageSec: number|null } }
// or null on error. isolatedSinceMs is the device's wall clock; show elapsed
// isolation from isolatedForSec (device monotonic clock), never by
// subtracting isolatedSinceMs from the browser's clock.
export async function fetchLinkAlerts() {
  try {
    const resp = await commsClient.getLinkAlertsConfig({});
    const link = resp.link;
    return {
      ...mapLinkConfig(resp.config),
      alertsSuppressed: resp.alertsSuppressed === true,
      controlSource: resp.controlSource,
      peerTimeoutSec: resp.peerTimeout ? Number(resp.peerTimeout.seconds) : DEFAULT_PEER_TIMEOUT_SEC,
      link: {
        status: mapLinkStatus(link?.status),
        reachableNodes: link?.reachableNodes ?? 0,
        isolatedSinceMs: link?.isolatedSince ? Number(link.isolatedSince.seconds) * 1000 : null,
        isolatedForSec: link?.isolatedFor ? Number(link.isolatedFor.seconds) : null,
        lastOutageSec: link?.lastOutage ? Number(link.lastOutage.seconds) : null,
      },
    };
  } catch {
    return null;
  }
}

// Applies a partial link alert update: { noPeersBlock?, restoredTone?,
// restoredAfterSec? }. Omitted fields are left unchanged. Returns the
// resulting config fields, or null on error.
export async function updateLinkAlerts(fields) {
  const req = {};
  if (fields.noPeersBlock !== undefined) req.noPeersBlockEnabled = fields.noPeersBlock;
  if (fields.restoredTone !== undefined) req.restoredToneEnabled = fields.restoredTone;
  if (fields.restoredAfterSec !== undefined) {
    req.restoredAfter = { seconds: BigInt(fields.restoredAfterSec) };
  }
  try {
    // A write that never answers would hold that setting's queue for good.
    const resp = await commsClient.updateLinkAlertsConfig(req, { timeoutMs: UPDATE_TIMEOUT_MS });
    return mapLinkConfig(resp.config);
  } catch {
    return null;
  }
}
