// 「刚压缩过（第 N 次）· 回顾我的要求」 (FT36-01, FT48-03): when the page sees
// an Agent's Usage.Compactions grow (its card, Claude and Codex alike), the
// pane head shows the hint once, no popup and no notification. It opens a
// small list of what the user said to that Agent (the newest 20; a Leader's
// ledger items still open or doing); the ticked ones go into its composer as
// one reference chip (U158) for the user to send. Pinned items come ticked
// after every later compaction. Nothing is sent by itself.
import { h, icon, bus } from './util.js';
import { app, hostIdentity } from './state.js';
import { api } from './api.js';
import { modal, toast, toastError } from './ui.js';
import { paneChips, addPaneMenuItem, allPanes } from './terminals.js';
import { requirementsQuote } from './quote-model.js';
import { placeQuote } from './quote-to.js';
import { normalizeUserTurns } from './agentrail-model.js';
import { compactionsGrown, recallItems, chosenTexts, loadPins, setPin, recallHint } from './compact-recall-model.js';

const seen = new Map();    // run -> the compaction count last seen
const pending = new Map(); // run -> N of the hint still shown
const chips = new WeakMap(); // pane -> {box, text}

const storage = (() => { try { return window.localStorage; } catch { return null; } })();
let pinStore = { key: undefined, pins: new Map() };
function pinsNow() {
  const host = hostIdentity();
  const key = host ? `loom.recallPins:${encodeURIComponent(host)}` : null;
  if (key !== pinStore.key) pinStore = { key, pins: loadPins(storage, key) };
  return pinStore;
}

function paint(pane) {
  const c = chips.get(pane);
  if (!c) return;
  if (!pane.agent) { c.box.hidden = true; return; }
  const n = pending.get(pane.agent.run);
  c.box.hidden = !n;
  if (n) c.text.textContent = recallHint(n);
}

paneChips.push((pane) => {
  if (!pane.agent) return null;
  const text = h('span');
  const box = h('span.pane-recall', { hidden: true },
    h('button.pane-link', { type: 'button', title: '列出你对这个 Agent 说过的话，勾选几条作为引用重新发给它（不会自动发送）', onclick: () => openRecall(pane) }, text),
    h('button.icon-btn.pane-recall-x', { type: 'button', title: '不用了', 'aria-label': '关闭压缩提示', onclick: () => dismiss(pane.agent?.run) }, icon('x')));
  chips.set(pane, { box, text });
  pane.onHeadUpdate?.(() => paint(pane));
  paint(pane);
  return box;
});

// Conversation mode already marks each compaction in the transcript.
addPaneMenuItem(pane => {
  if (!pane.agent || !pane.chat?.active || app.settings.workspaceMode !== 'session') return null;
  return { label: '回顾我的要求…', onClick: () => openRecall(pane) };
});

function dismiss(run) {
  if (!run) return;
  pending.delete(run);
  for (const p of allPanes()) if (p.agent?.run === run) paint(p);
}

// Every card the page holds, all workspaces: a compaction while another
// workspace is shown is still noticed there.
bus.on('agents', () => {
  const cards = [...(app.agentsByWs?.values() || [])].flat();
  for (const { run, n } of compactionsGrown(seen, cards)) pending.set(run, n);
  for (const p of allPanes()) paint(p);
});
bus.on('terminals-changed', () => { for (const p of allPanes()) if (chips.has(p)) paint(p); });

export async function openRecall(pane) {
  const run = pane.agent?.run;
  if (!run) return;
  const card = app.agents.get(run);
  let turns = [], ledger = null;
  try {
    const v = await api.agent(run);
    turns = normalizeUserTurns(v?.userTurns);
    if (card?.leader) ledger = await api.ledger(run).catch(() => null);
  } catch (e) { toastError('读取你说过的话失败：', e); return; }
  const { pins } = pinsNow();
  const items = recallItems({ turns, ledger, leader: !!card?.leader, pins: pins.get(run) || new Set() });
  dismiss(run);
  if (!items.length) { toast('还没有你对这个 Agent 说过的话', 'warn'); return; }
  const checked = new Set(items.filter((i) => i.checked).map((i) => i.key));
  const rows = items.map((it) => {
    const box = h('input', { type: 'checkbox', checked: checked.has(it.key), 'aria-label': it.text.split('\n')[0],
      onchange: () => { if (box.checked) checked.add(it.key); else checked.delete(it.key); } });
    const pinned = () => pinsNow().pins.get(run)?.has(it.key) || false;
    const pin = h('button.icon-btn.recall-pin', { type: 'button', 'aria-pressed': String(pinned()), title: '钉住：以后每次压缩后默认勾上', 'aria-label': '钉住这条',
      onclick: () => { const s = pinsNow(); setPin(s.pins, storage, s.key, run, it.key, !pinned()); pin.setAttribute('aria-pressed', String(pinned())); } }, icon('pin'));
    const first = it.text.split('\n')[0];
    const body = it.text.includes('\n') || first.length > 80
      ? h('details.recall-text', h('summary', first), h('div.recall-full', it.text))
      : h('span.recall-text', it.text);
    return h('li.recall-row', { dataset: { key: it.key } }, h('label', box, body), pin);
  });
  const source = card?.leader && ledger ? '需求台账里还没做完的' : '你说过的话';
  const body = h('div.recall', h('p.hint', `勾选要重新发给它的几条（${source}，最新在上）；钉住的以后每次压缩后默认勾上。`), h('ol.recall-list', ...rows));
  const confirmed = await modal({ title: '回顾我的要求', body, init: (c) => c.box.classList.add('recall-dialog'), buttons: [
    { label: '取消', value: null },
    { label: '重新发给它', primary: true, onClick: () => {
      const q = requirementsQuote(chosenTexts(items, checked));
      if (q.error) { toast(q.error, 'warn'); return false; }
      return q.quote;
    } },
  ] });
  if (confirmed) await placeQuote(pane.id, confirmed);
}
