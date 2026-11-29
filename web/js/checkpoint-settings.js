// The page's mirror of loomd's checkpoint settings (docs/api.md v1.31): the
// automatic switch, the retention count, the last automatic failure and the
// answered one-time prompt. Kept apart from checkpoints.js so the settings
// page can use it without loading the checkpoint dialogs.
import { app } from './state.js';
import { activeHostID } from './host-client.js';
import { sourceOf, readHost, writeHost } from './host-settings.js';

// The automatic switch and retention count are loomd's. The page mirrors
// them in app.settings and marks when it has heard from loomd this session:
// until then the cached copy may be another host's or stale (UK-CK).
export function syncCheckpointSettings(ws = app.wsId, hostID = activeHostID()) {
  return readHost(sourceOf('checkpointAuto'), hostID, ws);
}
export function updateCheckpointSettings(body, hostID = activeHostID()) {
  return writeHost(sourceOf('checkpointAuto'), body, { hostID });
}
