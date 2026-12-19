// 「刚压缩过（第 N 次）· 回顾我的要求」 (FT36-01, FT48-03): when the page sees
// an Agent's Usage.Compactions grow (its card, Claude and Codex alike), the
// pane head shows the hint once, no popup and no notification. It opens a
// small list of what the user said to that Agent (the newest 20; a Leader's
// ledger items still open or doing); the ticked ones go into its composer as
// one reference chip (U158) for the user to send. Pinned items come ticked
// after every later compaction. Nothing is sent by itself.
import { h, icon, bus } from './util.js';
import { app, hostIdentity } from './state.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { modal, toast, toastError } from './ui.js';
import { paneChips, addPaneMenuItem, allPanes, paneOf } from './terminals.js';
import { requirementsQuote } from './quote-model.js';
import { placeQuote } from './quote-to.js';
import { normalizeUserTurns } from './agentrail-model.js';
import { compactionsGrown, recallItems, chosenTexts, loadPins, setPin, recallHint } from './compact-recall-model.js';

const sameHost = (a, b) => (a || 'self') === (b || 'self');
const seenByHost = new Map();    // hostID -> Map(run -> compaction count)
const pendingByHost = new Map(); // hostID -> Map(run -> N of hint still shown)
const chips = new WeakMap();     // pane -> {box, text}

const seenFor = (hostID = activeHostID()) => {
  const id = hostID || 'self';
  let m = seenByHost.get(id);
  if (!m) { m = new Map(); seenByHost.set(id, m); }
  return m;
};
const pendingFor = (hostID = activeHostID()) => {
  const id = hostID || 'self';
  let m = pendingByHost.get(id);
  if (!m) { m = new Map(); pendingByHost.set(id, m); }
  return m;
};

const storage = (() => { try { return window.localStorage; } catch { return null; } })();
const pinStores = new Map(); // storageKey -> { key, pins }
function pinHost(hostID) {
  const id = hostID || activeHostID();
  if (sameHost(id, activeHostID())) return hostIdentity();
  return id === 'self' ? (app.pageHostName || '') : id;
}
function pinsFor(hostID = activeHostID()) {
  const host = pinHost(hostID);
  const key = host ? `loom.recallPins:${encodeURIComponent(host)}` : null;
  if (!key) return { key: null, pins: new Map() };
  let hit = pinStores.get(key);
  if (!hit) { hit = { key, pins: loadPins(storage, key) }; pinStores.set(key, hit); }
  return hit;
}

bus.on('hosts-removed', (ids) => {
  for (const id of ids || []) {
    seenByHost.delete(id);
    pendingByHost.delete(id);
    pinStores.delete(`loom.recallPins:${encodeURIComponent(id)}`);
  }
});

function paint(pane) {
  const c = chips.get(pane);
  if (!c) return;
  if (!pane.agent) { c.box.hidden = true; return; }
  const n = pendingFor(pane.hostID || activeHostID()).get(pane.agent.run);
  c.box.hidden = !n;
  if (n) c.text.textContent = recallHint(n);
}

paneChips.push((pane) => {
  if (!pane.agent) return null;
  const text = h('span');
  const box = h('span.pane-recall', { hidden: true },
    h('button.pane-link', { type: 'button', title: '列出你对这个 Agent 说过的话，勾选几条作为引用重新发给它（不会自动发送）', onclick: () => openRecall(pane) }, text),
    h('button.icon-btn.pane-recall-x', { type: 'button', title: '不用了', 'aria-label': '关闭压缩提示', onclick: () => dismiss(pane.agent?.run, pane.hostID || activeHostID(), pane) }, icon('x')));
  chips.set(pane, { box, text });
  pane.onHeadUpdate?.(() => paint(pane));
  paint(pane);
  return box;
});

// Conversation mode already marks each compaction in the transcript.
addPaneMenuItem((pane) => {
  if (!pane.agent || !pane.chat?.active || app.settings.workspaceMode !== 'session') return null;
  return { label: '回顾我的要求…', onClick: () => openRecall(pane) };
});

function dismiss(run, hostID = activeHostID(), pane = null) {
  if (!run) return;
  pendingFor(hostID).delete(run);
  if (pane) paint(pane);
  for (const p of allPanes()) {
    if (p !== pane && p.agent?.run === run && sameHost(p.hostID || activeHostID(), hostID)) paint(p);
  }
  const byWs = typeof app.agentsByWs?.bound === 'function' ? app.agentsByWs.bound(hostID) : app.agentsByWs;
  for (const list of byWs?.values?.() || []) {
    for (const c of list || []) {
      if (c?.run === run && c.terminal) {
        const fp = paneOf(c.terminal, hostID);
        if (fp && fp !== pane) paint(fp);
      }
    }
  }
}

function observeAgents(d) {
  const hostID = d?.hostID || activeHostID();
  const byWs = typeof app.agentsByWs?.bound === 'function' ? app.agentsByWs.bound(hostID) : app.agentsByWs;
  const cards = [...(byWs?.values?.() || [])].flat();
  const pending = pendingFor(hostID);
  for (const { run, n } of compactionsGrown(seenFor(hostID), cards)) pending.set(run, n);
  for (const p of allPanes()) if (sameHost(p.hostID || activeHostID(), hostID)) paint(p);
  for (const c of cards) {
    if (c?.terminal) {
      const fp = paneOf(c.terminal, hostID);
      if (fp) paint(fp);
    }
  }
}

bus.on('agents', observeAgents);
bus.on('agents-host', observeAgents);
bus.on('terminals-changed', () => { for (const p of allPanes()) if (chips.has(p)) paint(p); });

const inFlightRecall = new WeakMap();
const isRecallOccluded = () => typeof document !== 'undefined' && (
  !!document.getElementById?.('main')?.classList?.contains?.('settings-active')
  || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)
);

export async function openRecall(pane) {
  const run = pane?.agent?.run;
  if (!run || inFlightRecall.has(pane)) return;
  inFlightRecall.set(pane, true);
  try {
    const hostID = pane.hostID || activeHostID();
    const startActiveHost = activeHostID();
    const startWs = app.wsId;
    const startCtx = app.ui?.ctx;
    const stillVisible = () => !pane.released
      && pane.agent?.run === run
      && (!pane.el || (pane.el.isConnected !== false && !pane.el.closest?.('[hidden]')))
      && sameHost(activeHostID(), startActiveHost)
      && (pane.floating ? true : (app.wsId === startWs && app.ui?.ctx === startCtx && !isRecallOccluded()));
    const hostApi = apiFor(hostID);
    const byWs = typeof app.agentsByWs?.bound === 'function' ? app.agentsByWs.bound(hostID) : app.agentsByWs;
    const card = pane.card?.()
      || byWs?.get?.(pane.ws)?.find((a) => a.run === run)
      || (sameHost(hostID, activeHostID()) ? app.agents?.get?.(run) : null);
    let turns = [], ledger = null, leader = false;
    try {
      const v = await hostApi.agent(run);
      if (!stillVisible()) return;
      turns = normalizeUserTurns(v?.userTurns);
      leader = !!(card?.leader || v?.leader || pane.agent?.leader);
      if (leader) ledger = await hostApi.ledger(run).catch(() => null);
    } catch (e) { if (stillVisible()) toastError('读取你说过的话失败：', e); return; }
    if (!stillVisible()) return;
    const { pins } = pinsFor(hostID);
    const items = recallItems({ turns, ledger, leader, pins: pins.get(run) || new Set() });
    dismiss(run, hostID, pane);
    if (!items.length) { toast('还没有你对这个 Agent 说过的话', 'warn'); return; }
    const checked = new Set(items.filter((i) => i.checked).map((i) => i.key));
    const rows = items.map((it) => {
      const box = h('input', { type: 'checkbox', checked: checked.has(it.key), 'aria-label': it.text.split('\n')[0],
        onchange: () => { if (box.checked) checked.add(it.key); else checked.delete(it.key); } });
      const pinned = () => pinsFor(hostID).pins.get(run)?.has(it.key) || false;
      const pin = h('button.icon-btn.recall-pin', { type: 'button', 'aria-pressed': String(pinned()), title: '钉住：以后每次压缩后默认勾上', 'aria-label': '钉住这条',
        onclick: () => { const s = pinsFor(hostID); setPin(s.pins, storage, s.key, run, it.key, !pinned()); pin.setAttribute('aria-pressed', String(pinned())); } }, icon('pin'));
      const first = it.text.split('\n')[0];
      const body = it.text.includes('\n') || first.length > 80
        ? h('details.recall-text', h('summary', first), h('div.recall-full', it.text))
        : h('span.recall-text', it.text);
      return h('li.recall-row', { dataset: { key: it.key } }, h('label', box, body), pin);
    });
    const source = leader && ledger ? '需求台账里还没做完的' : '你说过的话';
    const body = h('div.recall', h('p.hint', `勾选要重新发给它的几条（${source}，最新在上）；钉住的以后每次压缩后默认勾上。`), h('ol.recall-list', ...rows));
    const confirmed = await modal({ title: '回顾我的要求', body, init: (c) => c.box.classList.add('recall-dialog'), buttons: [
      { label: '取消', value: null },
      { label: '重新发给它', primary: true, onClick: () => {
        const q = requirementsQuote(chosenTexts(items, checked));
        if (q.error) { toast(q.error, 'warn'); return false; }
        return q.quote;
      } },
    ] });
    if (confirmed && !pane.released && pane.agent?.run === run) await placeQuote(pane.id, confirmed, hostID);
  } finally {
    inFlightRecall.delete(pane);
  }
}
