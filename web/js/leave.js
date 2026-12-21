// FT23-01 「我先走了…」 (⌘K, the status bar's connection item, the Mac menu
// bar): one confirm, three remembered choices, then the status bar says
// 「离开中 · 回来」 until the user clicks it or presses a key/clicks anywhere.
//   ① away for outbound notifications now ({type:"leave"} on the presence
//     socket), presence resumes on return;
//   ② Mac shell only: keep this Mac out of idle sleep until its local Agents
//     stop (the FT5-03 hold, shell `away`); the shell also puts the other
//     hosts' windows into the same state;
//   ③ queue one note for the chosen Agents (POST queue, when "queue"): the
//     existing queue delivers it after their turn and never into a question
//     or a permission prompt.
// Coming back opens the away summary from the departure (away.js). The pure
// parts are in leave-model.js.
import { whenText } from './time-text.js';
import { h, bus, store, cliLabel } from './util.js';
import { apiFor } from './api.js';
import { app, hostIdentity, hostFocused } from './state.js';
import { activeHostID, hostDirectory } from './host-client.js';
import { modal, toast } from './ui.js';
import { inNativeShell, post, shellHas, SHELL_CAP } from './bridge.js';
import { reportLeave, reportBack, syncLeaveState } from './uievents.js';
import { holdAway, showSince } from './away.js';
import { leavePrefs, defaultTargets, noteResult, isReturn, restoreLeave, leaveKey, NOTE_MAX } from './leave-model.js';
import { isDeliveryUnknown } from './delivery-model.js';

const PREFS = 'loom.leave.prefs';
const ACTIVE = 'loom.leave.active';
// Per host (BG41-01): null while the host is not known yet.
const keyFor = (base, hostID = activeHostID()) => leaveKey(base, hostIdentity(hostID));
const read = (base, hostID = activeHostID()) => { const k = keyFor(base, hostID); return k ? store.get(k, null) : null; };

let leftAt = 0;
let leftKey = null; // where this departure is kept, fixed when it started
let leftHostID = null;
let notified = false; // ① was chosen: presence is held

export const leaving = () => !!leftAt;

export async function openLeave() {
  if (leftAt) return; // already away; any key or click here is the return
  const hostID = activeHostID();
  const prefs = leavePrefs(read(PREFS, hostID));
  const cards = [...app.agentsByWs.values()].flat();
  const wsName = (id) => app.workspaces.find((w) => w.id === id)?.name || '';
  const chosen = new Set(defaultTargets(cards));
  const box = (checked, label, hint) => {
    const input = h('input', { type: 'checkbox', checked });
    return { input, row: h('label.leave-opt', input, h('span', h('b', label), hint ? h('small', hint) : null)) };
  };
  const notify = box(prefs.notify, '立即按「离开」处理外发通知', '不等 2 分钟无操作；回来后恢复');
  const awake = shellHas(SHELL_CAP.away) && inNativeShell()
    ? box(prefs.awake, '本地 Agent 跑完前，这台 Mac 不进入空闲睡眠', '只在接电源时；本地 Agent 都停下后自动结束')
    : null;
  const note = box(prefs.note, '给 Agent 留一句交代', '排在它的队列里，这一轮结束后发送；不会落到提问或权限框上');
  const text = h('textarea.text.leave-text', { rows: 2, maxlength: NOTE_MAX, 'aria-label': '交代的内容', spellcheck: 'false' }, prefs.text);
  const picks = cards.filter((a) => a.run).map((a) => {
    const input = h('input', { type: 'checkbox', checked: chosen.has(a.run), value: a.run });
    return h('label.leave-agent', input, h('span', a.title || cliLabel(a.profile)),
      h('small', [wsName(a.ws), a.stateText].filter(Boolean).join(' · ')));
  });
  const list = h('div.leave-agents', { role: 'group', 'aria-label': '收到交代的 Agent' },
    ...(picks.length ? picks : [h('p.leave-none', '这台远程上还没有 Agent')]));
  const sync = () => { text.disabled = !note.input.checked; for (const i of list.querySelectorAll('input')) i.disabled = !note.input.checked; };
  note.input.addEventListener('change', sync);
  sync();
  const v = await modal({
    title: '我先走了', center: true,
    body: h('div.leave-form', notify.row, awake?.row || null, note.row, text, list),
    buttons: [{ label: '取消', value: null }, { label: '我先走了', primary: true, onClick: () => ({
      notify: notify.input.checked, awake: !!awake?.input.checked, note: note.input.checked,
      text: text.value.trim(), runs: [...list.querySelectorAll('input:checked')].map((i) => i.value),
    }) }],
    init: () => setTimeout(() => notify.input.focus(), 0),
  });
  if (!v || !hostFocused(hostID) || !hostDirectory().has(hostID)) return;
  const saved = leavePrefs(v);
  const prefsKey = keyFor(PREFS, hostID);
  if (prefsKey) store.set(prefsKey, { notify: v.notify, awake: awake ? v.awake : prefs.awake, note: v.note, text: saved.text });
  const at = Date.now();
  enter(at, v.notify, hostID);
  if (inNativeShell()) post({ type: 'away', hostID, on: true, notify: v.notify, keepAwake: v.awake });
  if (v.note && v.runs.length) {
    // The cards may have changed while the dialog was open: a run that is gone
    // fails here and is reported, nothing is retried behind the user's back.
    const hostApi = apiFor(hostID);
    const results = await Promise.all(v.runs.map((run) => hostApi.enqueue(run, { text: saved.text, submit: true, source: 'away', when: 'queue' })
      .then((receipt) => ({ ok: true, unknown: isDeliveryUnknown(receipt) || !!receipt.item?.native && receipt.item.native.state !== 'accepted' }), (e) => ({ ok: false, error: e?.message }))));
    toast(noteResult(results), results.every((r) => r.ok) ? '' : 'warn');
  }
}

function enter(at, notify, hostID = activeHostID(), { persist = true } = {}) {
  if (leftAt) return;
  leftAt = at;
  leftHostID = hostID;
  notified = notify;
  leftKey = keyFor(ACTIVE, hostID);
  if (persist && leftKey) store.set(leftKey, { at, notify });
  if (notify) reportLeave();
  holdAway(true);
  bus.emit('leave');
}

function reconcileHostLeave() {
  const hostID = activeHostID();
  const key = keyFor(ACTIVE, hostID);
  const raw = key ? store.get(key, null) : null;
  const saved = raw ? restoreLeave(raw, Date.now()) : null;
  if (saved) {
    leftAt = saved.at;
    leftHostID = hostID;
    leftKey = key;
    notified = raw.notify !== false;
    syncLeaveState(notified);
    holdAway(true);
  } else {
    leftAt = 0;
    leftHostID = null;
    leftKey = null;
    notified = false;
    syncLeaveState(false);
    holdAway(false);
  }
  bus.emit('leave');
}

// fromShell: another window ended it; the shell already knows.
export function comeBack({ fromShell = false } = {}) {
  if (!leftAt) return;
  const at = leftAt;
  const hostID = leftHostID || activeHostID();
  leftAt = 0;
  if (leftKey) store.remove(leftKey);
  leftKey = null;
  leftHostID = null;
  if (notified) reportBack();
  notified = false;
  holdAway(false);
  if (!fromShell && inNativeShell()) post({ type: 'away', on: false });
  bus.emit('leave');
  // After the input that ended it has been dispatched, so that key or click
  // is not taken as the next Agent operation that closes the summary.
  setTimeout(() => { if (hostFocused(hostID)) showSince(at); }, 0);
}

export function leaveItem() {
  if (!leftAt) return null;
  return h('button.sb-item.leave', { type: 'button', dataset: { key: 'leave' }, title: `${whenText(leftAt)} 离开；点这里或按任意键回来`, onclick: () => comeBack() }, '离开中 · 回来');
}

export function initLeave() {
  const back = (e) => { if (isReturn(leftAt, Date.now(), e.type)) comeBack(); };
  window.addEventListener('keydown', back, true);
  window.addEventListener('pointerdown', back, true);
  window.addEventListener('loom:native', (e) => {
    const d = e.detail;
    if (d?.type !== 'away') return;
    if (d.on) enter(Date.now(), d.notify !== false, activeHostID());
    else comeBack({ fromShell: true });
  });
  bus.on('host', () => reconcileHostLeave());
  bus.on('hosts-removed', (ids = []) => {
    if (!Array.isArray(ids) || !leftHostID || !ids.includes(leftHostID)) return;
    const wasNotified = notified;
    leftAt = 0;
    leftKey = null;
    leftHostID = null;
    notified = false;
    if (wasNotified) syncLeaveState(false);
    holdAway(false);
    const now = Date.now();
    const anyRemainingAway = hostDirectory().list().some((h) => {
      const k = keyFor(ACTIVE, h.id);
      const raw = k ? store.get(k, null) : null;
      return !!restoreLeave(raw, now);
    });
    if (inNativeShell() && !anyRemainingAway) post({ type: 'away', on: false });
    bus.emit('leave');
  });
  // A reload while away (reconnect, upgrade) keeps the departure. Outside
  // the shell the host is known once /api/health answered (caps follow it).
  const restore = () => {
    const hostID = activeHostID();
    if (leftAt || !keyFor(ACTIVE, hostID)) return false;
    const raw = read(ACTIVE, hostID);
    const saved = restoreLeave(raw, Date.now());
    if (saved) enter(saved.at, raw.notify !== false, hostID, { persist: false });
    return true;
  };
  if (!restore()) {
    const off = bus.on('caps', () => { if (restore()) off(); });
  }
}
