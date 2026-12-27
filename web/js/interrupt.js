// 「打断」 (FT13-01): stop an Agent's running turn from the pane menus, the
// tab menu, an overview card, the palette (⌃⌘. / Ctrl+Alt+.), or several at
// once from 「打断多个 Agent…」. loomd writes the CLI's own interrupt key
// (POST /api/agents/{run}/interrupt). Afterwards the pane head says
// 「已打断 · 撤回这一轮的改动…」, which opens the restore plan of the
// automatic checkpoint taken when that turn started. No permanent panel: a
// head chip, a toast and on-demand dialogs.
import { h, icon, bus, cliLogo, cliLabel } from './util.js';
import { whenText } from './time-text.js';
import { apiFor } from './api.js';
import { activeHostID, normHostID, sameHostID } from './host-client.js';
import { app, focusRef, stillFocused, hostFocused } from './state.js';
import { catalogOf } from './hosts.js';
import { register } from './commands.js';
import { modal, toast } from './ui.js';
import { focusedPane, allPanes, visiblePane } from './terminals.js';
import { interruptBlock, resultText, batchText, turnCheckpoint, liveMark } from './interrupt-model.js';

// run → {ws, turnStartedAt, title}: the last interrupt this page sent. The key
// carries the host: two hosts may have a run with the same id.
const marks = new Map();
const markKey = (hostID, run) => `${normHostID(hostID || activeHostID())}\u0000${run}`;
const hostOf = (a) => a?.hostID || activeHostID();

export function cardOf(run, hostID = activeHostID()) {
  if (!run) return null;
  const target = hostID || activeHostID();
  if (typeof app.agentsByWs?.bound === 'function') {
    for (const list of app.agentsByWs.bound(target).values()) {
      const found = (list || []).find((a) => a.run === run);
      if (found) return found;
    }
  }
  if (typeof app.agents?.bound === 'function') {
    if (sameHostID(target, activeHostID())) {
      const direct = app.agents.bound(target).get(run);
      if (direct) return direct;
    }
    return null;
  }
  if (typeof hostFocused === 'function' && !hostFocused(target)) return null;
  return app.agents?.get?.(run) || [...(app.agentsByWs?.values?.() || [])].flat().find((a) => a.run === run) || null;
}
export const titleOf = (a) => a?.title || cliLabel(a?.profile);

function record(a, res, hostID = hostOf(a)) {
  if (!res?.sent) return;
  marks.set(markKey(hostID, a.run), { ws: res.ws || a.ws, turnStartedAt: res.turnStartedAt || a.stateStartedAt || '', title: titleOf(a) });
  bus.emit('agent-interrupted', a.run, hostID);
}

// interruptAgent stops one Agent; a is its card. Returns loomd's answer, or
// null when nothing was asked. The request goes to the card's own host.
export async function interruptAgent(a) {
  const block = interruptBlock(a);
  if (block) { toast(`${a ? `「${titleOf(a)}」` : ''}${block}`, 'warn'); return null; }
  const hostID = hostOf(a);
  let res;
  try { res = await apiFor(hostID).interruptAgent(a.run); }
  catch (e) { toast(`打断「${titleOf(a)}」失败：${e.message}`, 'err'); return null; }
  record(a, res, hostID);
  toast(resultText(res, titleOf(a)), res.sent && !res.stopped ? 'warn' : '');
  return res;
}

// interruptMany stops every card in list at once and reports one summary.
export async function interruptMany(list) {
  const outcomes = await Promise.all(list.map((a) => {
    const hostID = hostOf(a);
    return apiFor(hostID).interruptAgent(a.run).then(
      (res) => { record(a, res, hostID); return { res }; },
      (e) => ({ error: `「${titleOf(a)}」${e.message}` }));
  }));
  const { text, kind } = batchText(outcomes);
  toast(text, kind);
  return outcomes;
}

// interruptItem is the menu entry for card a (pane head, tab, sidebar row).
export function interruptItem(a) {
  if (!a) return null;
  const block = interruptBlock(a);
  return { label: '打断', icon: 'stop', disabled: !!block,
    title: block || '向这个 Agent 的终端发送 Esc，停下正在运行的这一轮（CLI 不退出）', onClick: () => interruptAgent(a) };
}

// ---------- pane head: 「已打断 · 撤回这一轮的改动…」 ----------
// interruptChip fills el (the pane head's chip) for run; hidden when the
// mark is gone or a newer turn started. The pane belongs to `hostID` (the
// focused host by default), so a mark left on another host never shows here.
export function interruptChip(el, run, hostID = activeHostID()) {
  const key = run ? markKey(hostID, run) : '';
  const mark = run ? liveMark(marks.get(key), cardOf(run, hostID)) : null;
  if (!mark && run) marks.delete(key);
  const nextHidden = !mark;
  if (el.hidden !== nextHidden) el.hidden = nextHidden;
  if (!mark) {
    el._mark = null;
    if (!el.childNodes || el.childNodes.length > 0) el.replaceChildren();
    return;
  }
  if (el._mark === mark) return; // same mark: keep focus on its buttons
  el._mark = mark;
  el.replaceChildren(h('span', '已打断 · '),
    h('button.pane-link', { type: 'button', title: '打开这一轮开始时的自动检查点，确认后恢复工作区文件', onclick: () => undoTurn(run, hostID) }, '撤回这一轮的改动…'),
    h('button.icon-btn', { type: 'button', title: '不再显示', 'aria-label': '不再显示「已打断」', onclick: () => { marks.delete(key); bus.emit('agent-interrupted', run, hostID); } }, icon('x')));
}

// A pane of another host must not react to an interrupt sent to this one.
bus.on('agent-interrupted', (run, hostID = activeHostID()) => {
  if (!sameHostID(hostID, activeHostID())) return;
  for (const p of allPanes()) if (p.agent?.run === run && p.stopChip) p.updateAgentInfo();
});

async function undoTurn(run, hostID = activeHostID()) {
  const targetHost = hostID || activeHostID();
  const clickFocus = focusRef();
  const mark = marks.get(markKey(targetHost, run));
  const wsList = hostFocused(targetHost) ? app.workspaces : (catalogOf(targetHost)?.workspaces || []);
  const foundWs = mark && wsList.find((w) => w.id === mark.ws);
  if (!foundWs) { toast('找不到这个 Agent 的工作区', 'warn'); return; }
  const targetWs = foundWs.hostID ? foundWs : { ...foundWs, hostID: targetHost };
  let list;
  try { list = await apiFor(targetHost).checkpoints(targetWs.id); }
  catch (e) { if (stillFocused(clickFocus)) toast('读取检查点失败：' + e.message, 'err'); return; }
  if (!stillFocused(clickFocus)) return;
  const { openPlan, openCheckpoints } = await import('./checkpoints.js');
  if (!stillFocused(clickFocus)) return;
  const pick = turnCheckpoint(list, run, mark.turnStartedAt);
  if (!pick) {
    const go = await modal({ title: '没有这一轮的自动检查点', center: true,
      body: h('p', `「${mark.title}」这一轮开始时没有自动检查点（自动检查点可能已关闭，或这个工作区没有 Git 仓库）。可以打开检查点列表，自己挑一个恢复。`),
      buttons: [{ label: '取消', value: false }, { label: '打开检查点…', value: true, primary: true }] });
    if (go && stillFocused(clickFocus)) openCheckpoints(targetWs);
    return;
  }
  const at = whenText(pick.cp.created, new Date(), { seconds: true });
  const note = pick.exact
    ? { text: `「${mark.title}」这一轮开始时（${at}）的自动检查点。恢复会撤回这之后工作区里的所有改动，包括其它 Agent 和你自己的。` }
    : { warn: true, text: `这个自动检查点（${at}）早于这一轮开始：同一个 Agent 2 分钟内只记一次，内容没变时也沿用上一个。它之后如果还有别的改动，恢复会一起撤回，请先看清下面的文件。` };
  openPlan(targetWs, pick.cp, { note });
}

// ---------- 「打断多个 Agent…」 / 「重启多个 Agent…」 ----------
// openAgentPicker lists GET /api/agents (every workspace) rows that pass
// `listed`; `block(a)` greys a row out with its reason, `checked(a)` is the
// default tick. `act(picked)` runs once on confirm.
export async function openAgentPicker({ title, hint, verb, empty, listed, block, checked = () => true, act }) {
  const hostID = activeHostID();
  let list;
  try { list = await apiFor(hostID).agents(); }
  catch (e) { if (hostFocused(hostID)) toast('读取 Agent 列表失败：' + e.message, 'err'); return false; }
  if (!hostFocused(hostID)) return false;
  const shown = (Array.isArray(list) ? list : [])
    .map((a) => (a?.hostID ? a : { ...a, hostID }))
    .filter(listed);
  if (!shown.length) { toast(empty); return false; }
  const wsName = (id) => app.workspaces.find((w) => w.id === id)?.name || '未知工作区';
  const boxes = [];
  const rows = shown.map((a) => {
    const why = block(a);
    const box = h('input', { type: 'checkbox', checked: !why && checked(a) ? 'checked' : undefined, disabled: why ? 'disabled' : undefined, dataset: { run: a.run } });
    if (!why) boxes.push({ box, a });
    return h('label.ia-row', { title: why || a.cwd || '' }, box, cliLogo(a.profile),
      h('span.ia-title', titleOf(a)), h('span.ia-where', why ? '不支持' : wsName(a.ws)));
  });
  const go = h('span');
  const count = () => { go.textContent = `${verb}所选（${boxes.filter((b) => b.box.checked).length}）`; };
  for (const b of boxes) b.box.addEventListener('change', count);
  count();
  await modal({
    title,
    body: h('div.ia-list', h('p.hint', hint), ...rows),
    buttons: [{ label: '取消', value: null }, { label: go, primary: true, onClick: () => {
      if (!hostFocused(hostID)) return null;
      const picked = boxes.filter((b) => b.box.checked).map((b) => b.a);
      if (!picked.length) { toast('没有选中 Agent', 'warn'); return false; }
      act(picked);
      return null;
    } }],
  });
  return true;
}

export const openInterruptPicker = () => openAgentPicker({
  title: '打断多个 Agent', verb: '打断', empty: '没有正在运行的 Agent',
  hint: '向每个选中的 Agent 发送 Esc，停下正在运行的这一轮；CLI 不退出。已排队的消息（和之后的自动回传）暂停送达，直到你再发消息或在终端里回车。',
  listed: (a) => a.state === 'working', block: interruptBlock, act: interruptMany,
});

// ---------- palette ----------
// The current Agent: the focused pane's, else the only Agent pane on screen.
const isCenterOccluded = () => typeof document !== 'undefined' && (
  !!document.getElementById?.('main')?.classList?.contains?.('settings-active')
  || !!(document.getElementById?.('overview') && !document.getElementById('overview').hidden)
);
export function currentCard() {
  const occluded = isCenterOccluded();
  const rawFp = focusedPane();
  const fp = occluded
    ? (rawFp?.floating && typeof document !== 'undefined' && document.activeElement?.closest?.('.floating-terminal') ? rawFp : null)
    : rawFp;
  const run = fp?.agent?.run;
  if (run) {
    const c = cardOf(run, fp.hostID) || fp.card?.() || null;
    return c ? (c.hostID ? c : { ...c, hostID: fp.hostID }) : null;
  }
  if (occluded) return null;
  const shown = allPanes().filter((p) => p.agent?.run && visiblePane(p.key));
  if (shown.length !== 1) return null;
  const c = cardOf(shown[0].agent.run, shown[0].hostID);
  return c ? (c.hostID ? c : { ...c, hostID: shown[0].hostID }) : null;
}
register('interruptAgent', { title: '打断当前 Agent', icon: 'stop', category: 'Agent', key: 'Mod+Ctrl+.',
  enabled: () => !!currentCard(), why: () => '先点一下要操作的 Agent 窗格（或只显示一个 Agent）', run: () => { interruptAgent(currentCard()); return true; } });
register('interruptAgents', { title: '打断多个 Agent…', icon: 'stop', category: 'Agent', run: () => { openInterruptPicker(); return true; } });
