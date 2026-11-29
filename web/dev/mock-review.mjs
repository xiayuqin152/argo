// Mock of the review bridge messages the web page sends to loomd
// (web/docs/review.md): {type:"review"}, {type:"pickedAgent"}, {type:"sendNoteResult"}.
// Bridge traffic lands in the mock's bridge log (GET /__mock/bridge/log).
import { reviewMessage, requestIdOk } from '../js/review-format.js';

// deps: {scopeRoots, bridgeLog: Map, windowOnline(wsId, ctx)}
export function createReviewMock(deps) {
  const { scopeRoots, bridgeLog, windowOnline } = deps;
  const log = (wsId, entry) => { if (!bridgeLog.has(wsId)) bridgeLog.set(wsId, []); bridgeLog.get(wsId).push({ ...entry, at: Date.now() }); };

  // page → loomd bridge messages of this feature; returns true when handled
  function bridge(w, conn, m) {
    if (m?.type === 'review') {
      let msg;
      try {
        msg = reviewMessage(m);
        if (msg.repo) scopeRoots(w, [msg.repo]);
      } catch (e) {
        log(w.id, { type: 'review', context: m.context, error: e.message, delivered: false });
        conn.sendJSON({ type: 'error', error: e.message });
        return true;
      }
      const online = windowOnline(w.id, msg.context);
      log(w.id, { ...msg, delivered: online, ...(online ? {} : { error: 'offline' }) });
      if (!online) conn.sendJSON({ type: 'error', error: '该上下文的 VS Code 还没打开' });
      return true;
    }
    if (m?.type === 'pickedAgent') {
      const ok = requestIdOk(m.requestId) && (m.target === null || (m.target && typeof m.target === 'object'));
      log(w.id, { type: 'pickedAgent', requestId: m.requestId, target: m.target, delivered: ok });
      if (!ok) conn.sendJSON({ type: 'error', error: '消息格式不对' });
      return true;
    }
    if (m?.type === 'sendNoteResult') {
      log(w.id, { type: 'sendNoteResult', id: m.id, result: m.result, error: m.error, delivered: true });
      return true;
    }
    return false;
  }
  return { bridge };
}
