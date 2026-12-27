// Agent write-global/destructive requests arrive on the window event socket.
// They use persistent notification cards, never a centred confirmation modal.
import { h, bus } from './util.js';
import { apiFor } from './api.js';
import { activeClient, clientFor } from './host-client.js';
import { subscribeFeed, unsubscribeFeed } from './events.js';
import { toast, toastError } from './ui.js';

const APPROVAL_TTL_MS = 30 * 60 * 1000;
function normalizeApproval(item) {
  if (!item || item.status !== 'pending') return item;
  const now = Date.now();
  const expMs = item.expiresAt ? Date.parse(item.expiresAt)
    : item.createdAt ? Date.parse(item.createdAt) + APPROVAL_TTL_MS : NaN;
  return Number.isFinite(expMs) && expMs <= now ? { ...item, status: 'expired' } : item;
}

const cards = new Map();
const states = new Map(); // hostID -> pending cache and snapshot/event ordering
const keyOf = (hostID, item) => `${hostID}:${item.id}`;
function stateOf(hostID) {
  let state = states.get(hostID);
  if (!state) { state = { items: new Map(), decisions: new Map(), versions: new Map(), seq: 0, request: 0, applied: 0, readySnapshot: 0 }; states.set(hostID, state); }
  return state;
}
export function approvalSnapshotVersion(hostID) { return stateOf(hostID).request; }

// Read-only view of the host-wide approval cache once an authoritative list
// refresh has both completed and published its full item set. Returns null
// before that point, while a newer refresh is in flight, or after a failed
// refresh so callers fall back to their own request.
export function getCachedApprovalItems(hostID) {
  const state = states.get(hostID);
  if (!state || !(state.readySnapshot > 0) || state.readySnapshot !== state.request) return null;
  const items = new Map(state.items);
  for (const [id, decision] of state.decisions) items.set(id, decision.item);
  return { items: [...items.values()], snapshot: state.readySnapshot };
}

function sessionUndo(hostApi, result) {
  if (!result?.trash) return;
  toast('会话已移入 Argo 回收站（7 天内可撤销）', '', { action: { label: '撤销', run: async () => {
    try { await hostApi.restoreSession(result.trash); toast('已恢复本地会话'); }
    catch (e) { toastError('撤销失败：', e); }
  } } });
}

// Shared by notifications and Chat: one in-flight decision per host/request.
// A transport failure is settled by reading that request, never by replaying it.
async function decideAgentApproval(hostID, item, approve, valid) {
  if (!valid()) return;
  const client = clientFor(hostID), hostApi = apiFor(client), state = stateOf(hostID);
  let decision = state.decisions.get(item.id);
  if (!decision) { decision = { item }; state.decisions.set(item.id, decision); }
  if (decision.busy || approve !== null && (decision.uncertain || decision.item.status !== 'pending')) return;
  decision.busy = true; decision.reading = approve === null; decision.error = '';
  show(client, decision.item, true);
  const version = state.versions.get(item.id);
  try {
    const result = approve === null ? await hostApi.agentApproval(item.id)
      : approve ? await hostApi.approveAgentRequest(item.id) : await hostApi.rejectAgentRequest(item.id);
    decision.uncertain = false;
    show(client, result, true);
  } catch (e) {
    if (state.versions.get(item.id) !== version && decision.item.status !== 'pending') return;
    decision.error = `${approve === null ? '核实失败' : approve ? '确认失败' : '拒绝失败'}：${e.message}`;
    if (approve !== null) {
      decision.reading = true;
      show(client, decision.item, true);
      const readVersion = state.versions.get(item.id);
      try {
        const result = await hostApi.agentApproval(item.id);
        decision.uncertain = false;
        show(client, result, true);
        if (decision.item.status !== 'pending') decision.error = '';
      } catch (readError) {
        if (state.versions.get(item.id) !== readVersion) return;
        decision.uncertain = true;
        decision.error += `；状态读取失败：${readError.message}`;
      }
    } else decision.uncertain = true;
  } finally {
    decision.busy = false; decision.reading = false;
    show(client, decision.item, true);
    if (valid() && decision.item.status === 'executed' && !decision.undoShown && decision.item.result?.trash) {
      decision.undoShown = true;
      sessionUndo(hostApi, decision.item.result);
    }
  }
}

// Keep the same controls mounted while their status changes, including errors.
// The caller owns whether this host/session/card is still an actionable view.
export function agentApprovalCard(hostID, item, valid) {
  let current = item;
  const status = h('div.agent-approval-status', { role: 'status' });
  const error = h('div.agent-approval-error', { role: 'alert', hidden: true });
  const feedback = h('div.hint', { hidden: true });
  const decide = (approve) => decideAgentApproval(hostID, current, approve, valid);
  const accept = h('button.btn.sm', { type: 'button', onclick: () => decide(true) }, item.capability === 'destructive' ? '确认删除' : '确认执行');
  const reject = h('button.btn.sm', { type: 'button', onclick: () => decide(false) }, '拒绝');
  const verify = h('button.btn.sm', { type: 'button', hidden: true, onclick: () => decide(null) }, '核实状态');
  const body = h('div.agent-approval-body', { dataset: { approval: item.id } },
    h('strong', 'Agent 请求用户确认'), h('div.agent-approval-summary', item.summary),
    h('div.hint', `审批 ${item.id} · 工作区 ${item.workspace} · ${item.run ? `会话 ${item.run}` : `终端 ${item.terminal}`}`),
    h('details.agent-approval-params', h('summary', '请求参数（已脱敏）'), h('pre', item.details)),
    status, error, feedback, h('div.agent-approval-actions', accept, reject, verify));
  body.updateApproval = (next) => {
    const decision = stateOf(hostID).decisions.get(next.id) || {};
    if (decision.item && decision.item.status !== 'pending') next = decision.item;
    current = next;
    if (body.dataset.status !== next.status) body.dataset.status = next.status;
    const busyStr = String(!!decision.busy);
    if (body.getAttribute?.('aria-busy') !== busyStr) body.setAttribute('aria-busy', busyStr);
    const nextStatusText = decision.busy && next.status === 'pending'
      ? decision.reading ? '正在核实状态…' : '正在提交决定…'
      : decision.uncertain ? '状态待核实' : { pending: '待确认', approved: '已确认 · 执行中', executed: '已执行', rejected: '已拒绝', failed: '执行失败', expired: '已过期' }[next.status];
    if (status.textContent !== nextStatusText) status.textContent = nextStatusText;
    const nextErrorText = decision.error || (next.status === 'failed' ? next.error || next.result?.error || `HTTP ${next.httpStatus}` : '');
    if (error.textContent !== nextErrorText) error.textContent = nextErrorText;
    const errHidden = !nextErrorText;
    if (error.hidden !== errHidden) error.hidden = errHidden;
    const fbText = next.feedbackError || '';
    if (feedback.textContent !== fbText) feedback.textContent = fbText;
    const fbHidden = !fbText;
    if (feedback.hidden !== fbHidden) feedback.hidden = fbHidden;
    const actHidden = next.status !== 'pending';
    if (accept.hidden !== actHidden) accept.hidden = actHidden;
    if (reject.hidden !== actHidden) reject.hidden = actHidden;
    const actDisabled = !!decision.busy || !!decision.uncertain || next.status !== 'pending';
    if (accept.disabled !== actDisabled) accept.disabled = actDisabled;
    if (reject.disabled !== actDisabled) reject.disabled = actDisabled;
    const verHidden = !decision.uncertain && next.status !== 'approved';
    if (verify.hidden !== verHidden) verify.hidden = verHidden;
    const verDisabled = !!decision.busy;
    if (verify.disabled !== verDisabled) verify.disabled = verDisabled;
  };
  body.updateApproval(item);
  return body;
}

function show(client, item, live = false, snapshot = 0) {
  item = normalizeApproval(item);
  const hostID = client.hostID, key = keyOf(hostID, item), state = stateOf(hostID);
  let decision = state.decisions.get(item.id);
  if (!decision && item.status !== 'pending') { decision = { item }; state.decisions.set(item.id, decision); }
  if (decision) {
    // Once accepted, a request cannot become pending again. A delayed read or
    // reconnect snapshot must also not replace a final result with "approved".
    const previous = decision.item;
    if (previous.status !== 'pending' && (item.status === 'pending' || previous.status !== 'approved' && item.status === 'approved')) item = previous;
    if (previous.feedbackError && !item.feedbackError) item = { ...item, feedbackError: previous.feedbackError };
    decision.item = item;
    if (item.status !== 'pending' && item.status !== 'approved') { decision.uncertain = false; decision.error = ''; }
  }
  // List applications are ordered by refresh request number. Live events,
  // decisions and exact readbacks take priority over an older pending list.
  if (live) state.versions.set(item.id, ++state.seq);
  if (item.status === 'pending') state.items.set(item.id, item); else state.items.delete(item.id);
  if (state.decisions.size > 64) {
    for (const [id, d] of state.decisions) {
      if (state.decisions.size <= 64) break;
      if (!d.busy && !d.uncertain && d.item?.status !== 'pending' && d.item?.status !== 'approved') {
        state.decisions.delete(id);
        state.versions.delete(id);
      }
    }
  }
  if (!snapshot) bus.emit('agent-approval', { hostID, item, live });
  if (activeClient().hostID !== hostID) return;
  const shown = cards.get(key);
  if (shown?.isConnected) {
    const old = shown._approvalBody.dataset.status;
    shown._approvalBody.updateApproval(item);
    // Successful decisions stay in the conversation. A notification can
    // retire once the user has finished reading it. Keep errors actionable.
    if (item.feedbackError) shown._restart(60 * 60 * 1000);
    else if (item.status !== old && (item.status === 'executed' || item.status === 'rejected' || item.status === 'expired')) shown._restart(5000);
    return;
  }
  cards.delete(key);
  if (item.status !== 'pending') return;
  let card;
  const body = agentApprovalCard(hostID, item, () => activeClient().hostID === hostID && card?.isConnected && cards.get(key) === card);
  card = toast(body, 'warn', { ms: 60 * 60 * 1000, onClose: () => {
    if (cards.get(key) === card) cards.delete(key);
  } });
  card.classList.add('agent-approval');
  card.dataset.approval = item.id;
  card._approvalBody = body;
  cards.set(key, card);
}

// The feed opens with each pending item, but an empty snapshot has no frames.
// Read the same UI-only list on every (re)subscription and resolve missing
// requests by ID. Events that arrived after the list began keep priority.
let floatingApprovalHost = null;
let floatingApprovalFeed = null;

async function refresh(client) {
  const hostID = client.hostID;
  if (activeClient().hostID !== hostID && floatingApprovalHost !== hostID) return;
  const state = stateOf(hostID), seq = state.seq, request = ++state.request;
  try {
    const response = await apiFor(client).agentApprovals();
    if (request < state.applied) return;
    state.applied = request;
    const pending = new Map((response.items || []).map(normalizeApproval).filter((item) => item.status === 'pending').map((item) => [item.id, item]));
    const missing = new Map([...state.items].filter(([id]) => !pending.has(id)));
    for (const [id, decision] of state.decisions) if (decision.item.status === 'approved' || decision.uncertain) missing.set(id, decision.item);
    await Promise.all([...missing].map(async ([id, item]) => {
      if ((state.versions.get(id) || 0) > seq || state.decisions.get(id)?.busy) return;
      try {
        const result = await apiFor(client).agentApproval(id);
        if (request < state.applied || (state.versions.get(id) || 0) > seq) return;
        const decision = state.decisions.get(id);
        if (decision) { decision.uncertain = false; decision.error = ''; }
        show(client, result, true);
      } catch (e) {
        if (request < state.applied || (state.versions.get(id) || 0) > seq) return;
        const decision = state.decisions.get(id) || { item };
        decision.uncertain = true; decision.error = `状态读取失败：${e.message}`;
        state.decisions.set(id, decision);
        show(client, decision.item, true);
      }
    }));
    if (request < state.applied) return;
    for (const [id, item] of pending) if ((state.versions.get(id) || 0) <= seq) show(client, item, false, request);
    // A complete echo includes empty snapshots and updates every open chat in
    // request order; per-item feed events remain on the live path above.
    const items = new Map(state.items);
    for (const [id, decision] of state.decisions) items.set(id, decision.item);
    // Only publish this snapshot as cache-ready at the same synchronous point
    // as the bus echo, after every pending and resolved-missing item landed.
    state.readySnapshot = request;
    bus.emit('agent-approval', { hostID, live: false, snapshot: request, items: [...items.values()] });
  } catch (e) {
    if (request < state.applied) return;
    state.readySnapshot = 0;
    if (activeClient().hostID === hostID) toastError('读取审批卡失败：', e);
  }
}

function subscribeApprovalClient(client, { core = false } = {}) {
  return subscribeFeed('agent-approvals', '', {}, {
    client,
    core,
    onState: (state) => { if (state === 'open') void refresh(client); },
    onData: (item) => {
      const decision = stateOf(client.hostID).decisions.get(item.id);
      if (decision) {
        if (decision.uncertain || item.status !== 'pending') decision.error = '';
        decision.uncertain = false;
      }
      show(client, item, true);
    },
  });
}

function syncFloatingApprovals() {
  const activeID = activeClient().hostID;
  const wantHost = floatingApprovalHost && floatingApprovalHost !== activeID ? floatingApprovalHost : null;
  if (floatingApprovalFeed && (floatingApprovalFeed.retired || floatingApprovalFeed.client?.hostID !== wantHost)) {
    if (!floatingApprovalFeed.retired && floatingApprovalFeed.client?.hostID !== activeID) {
      unsubscribeFeed('agent-approvals', floatingApprovalFeed);
    }
    floatingApprovalFeed = null;
  }
  if (wantHost && !floatingApprovalFeed) {
    floatingApprovalFeed = subscribeApprovalClient(clientFor(wantHost), { core: false });
  }
}

function connect() {
  for (const card of cards.values()) card.remove();
  cards.clear();
  const client = activeClient();
  if (floatingApprovalFeed?.client?.hostID === client.hostID) floatingApprovalFeed = null;
  subscribeApprovalClient(client);
  syncFloatingApprovals();
}

connect();
bus.on('host', connect);
bus.on('floating-terminal', (st) => {
  floatingApprovalHost = st?.hostID || null;
  syncFloatingApprovals();
});
bus.on('hosts-removed', (ids = []) => {
  if (!Array.isArray(ids)) return;
  for (const id of ids) {
    states.delete(id);
    const prefix = `${id}:`;
    for (const [k, card] of cards) {
      if (k.startsWith(prefix)) { card.remove(); cards.delete(k); }
    }
  }
  if (ids.includes(floatingApprovalHost)) {
    floatingApprovalHost = null;
    syncFloatingApprovals();
  }
});
