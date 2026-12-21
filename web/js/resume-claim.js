// The one way the page asks for 「续跑」 (v1.22): a claim through loomd's
// POST /api/agents/{run}/resume, keyed by the error the card shows. loomd is
// the single decider and writer, so the drawer button, the self-heal card and
// loomd's own automatic resume (FT154-01) send at most once per error
// (BG222-02, BG234-02).
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { errorIdentity } from './usage.js';
import { errorLine } from './error-model.js';

export async function claimResume(a) {
  const hostID = a?.hostID || activeHostID();
  try {
    return (await apiFor(hostID).resume(a.run, { error: errorIdentity(a) })) || { sent: false, reason: 'failed', message: 'Argo 没有返回结果' };
  } catch (e) {
    // A run whose terminal is gone (404) cannot be continued.
    return { sent: false, reason: e.status === 404 ? 'exited' : 'failed', message: errorLine(e) };
  }
}
