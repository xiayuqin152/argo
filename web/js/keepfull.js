// FT89-01 「保持满员」: the team header shows how full the task limits are
// (「cli-a 17/30 · cli-b 6/6」), and for a CLI the user keeps full, a
// reminder with 「提醒 LD 补满」 once the lead has sat at its prompt with free
// slots and nothing queued. Only that click sends anything: one sentence
// through the Agent delivery path. Argo never dispatches a task. The lead's
// sidebar row carries the same reminder as a chip; 设置 → 后台任务名额 holds
// the choice and the sentence (config.json tasks.keepFull / fillText).
import { h, icon, bus } from './util.js';
import { apiFor } from './api.js';
import { activeHostID, HostScopedSet } from './host-client.js';
import { app, hostFocused } from './state.js';
import { toast, modal, toastError } from './ui.js';
import { errorLine } from './error-model.js';
import { isDeliveryUnknown, nativeLabel, UNKNOWN_DELIVERY_MESSAGE } from './delivery-model.js';
import { addSettingsSection } from './settings.js';
import { teamHeaderExtras } from './agents.js';
import { addAgentRowExtra, render as renderSidebar } from './sidebar.js';
import { bgCapacity, refreshBgTasks } from './bgtasks.js';
import { capacityText, fillReminders, limitsForm, limitsBase, limitsEdit, limitsLiveText, limitsSavedText, limitsLdText } from './bgtasks-model.js';

// Page memory: a dismissed or sent reminder stays away until its CLI's
// running count changes (the key carries the count), scoped per host.
const dismissed = new HostScopedSet();
const sending = new HostScopedSet();

const remindersFor = (a, hostID = a?.hostID || activeHostID()) => fillReminders(bgCapacity(), a, Date.now(), dismissed.bound(hostID));

async function remind(a, r) {
  const hostID = a?.hostID || (typeof activeHostID === 'function' ? activeHostID() : 'self');
  const hostApi = typeof apiFor === 'function' ? apiFor(hostID) : api;
  const hostSending = typeof sending?.bound === 'function' ? sending.bound(hostID) : sending;
  const hostDismissed = typeof dismissed?.bound === 'function' ? dismissed.bound(hostID) : dismissed;
  const focused = () => (typeof hostFocused === 'function' ? hostFocused(hostID) : true);
  if (hostSending.has(r.dismissKey)) return;
  hostSending.add(r.dismissKey);
  if (focused()) repaint();
  try {
    const res = await hostApi.enqueue(a.run, { text: r.message, submit: true, source: 'keep-full', when: 'auto' });
    hostDismissed.add(r.dismissKey);
    toast(res.item?.native ? nativeLabel(res.item) : isDeliveryUnknown(res) ? UNKNOWN_DELIVERY_MESSAGE : res.delivered ? '已提醒 LD：' + r.message : 'LD 正忙，已排队：' + r.message);
  } catch (e) {
    if (isDeliveryUnknown(e)) { hostDismissed.add(r.dismissKey); toast(UNKNOWN_DELIVERY_MESSAGE, 'warn'); }
    else if (focused()) toastError('提醒 LD 失败：', e);
  } finally {
    hostSending.delete(r.dismissKey);
    if (focused()) repaint();
  }
}

function dismiss(r, hostID = activeHostID()) {
  dismissed.bound(hostID).add(r.dismissKey);
  if (hostFocused(hostID)) repaint();
}

// The header element is rebuilt with the team view and repainted in place
// on every task list or agent change; an unchanged look keeps its nodes, so
// a focused button stays focused.
function paint(el) {
  const hostID = el.dataset.host || activeHostID();
  if (!hostFocused(hostID)) return;
  const a = app.agents.get(el.dataset.run);
  const card = a ? (a.hostID ? a : { ...a, hostID }) : null;
  const text = capacityText(bgCapacity());
  const hostSending = sending.bound(hostID);
  const list = card ? remindersFor(card, hostID) : [];
  const sig = JSON.stringify([hostID, text, list.map((r) => [r.text, hostSending.has(r.dismissKey)])]);
  if (el.dataset.sig === sig) return;
  el.dataset.sig = sig;
  el.replaceChildren(
    text ? h('button.count-pill.kf-cap', { type: 'button', title: '后台任务名额（全机，tasks.limits）：点击修改上限、负载门槛和 CPU/内存派活上限', onclick: () => limitsDialog(card, hostID) }, text) : '',
    ...list.map((r) => h('div.kf-bar', { role: 'status' },
      h('span.kf-text', r.text),
      h('button.btn.sm', { type: 'button', disabled: hostSending.has(r.dismissKey) || undefined, title: '发给 LD：' + r.message, onclick: () => remind(card, r) }, icon('send'), '提醒 LD 补满'),
      h('button.icon-btn', { type: 'button', title: '这次空缺不再提醒（运行数变化后再出现）', 'aria-label': `关掉 ${r.key} 的补满提醒`, onclick: () => dismiss(r, hostID) }, icon('x')))));
}

const paintAll = () => { for (const el of document.querySelectorAll('.keep-full[data-run]')) paint(el); };
// After a click: the sidebar chip goes too.
function repaint() {
  paintAll();
  renderSidebar();
}

// ---------- FT176-01: edit the limits where they are shown ----------
async function limitsDialog(lead, hostID = lead?.hostID || activeHostID()) {
  const hostApi = apiFor(hostID);
  let cap;
  try { cap = await hostApi.taskCapacity(); } catch (e) { if (hostFocused(hostID)) toastError('读取后台任务名额失败：', e); return; }
  if (!hostFocused(hostID)) return;
  let base = limitsBase(cap), form = limitsForm(cap), busy = false;
  const err = h('div.error-text', { role: 'alert' });
  const list = h('div.limits-rows');
  const total = h('input.text', { id: 'limits-total', type: 'number', min: '1', step: '1', 'aria-label': '全局上限' });
  const load = h('input.text', { id: 'limits-load', type: 'number', min: '0', step: '1', placeholder: '不检查', 'aria-label': '负载门槛（百分比）' });
  const cpu = h('input.text', { id: 'limits-cpu', type: 'number', min: '1', max: '100', step: '1', 'aria-label': 'CPU 派活上限（百分比）' });
  const mem = h('input.text', { id: 'limits-mem', type: 'number', min: '1', max: '100', step: '1', 'aria-label': '内存派活上限（百分比）' });
  const upstream = h('input', { id: 'limits-upstream', type: 'checkbox', 'aria-label': '上游爆发时暂缓新任务' });
  const upstreamErrors = h('input.text', { id: 'limits-upstream-errors', type: 'number', min: '1', step: '1', 'aria-label': '上游错误次数阈值' });
  const upstreamSessions = h('input.text', { id: 'limits-upstream-sessions', type: 'number', min: '1', step: '1', 'aria-label': '上游会话数阈值' });
  const upstreamHold = h('input.text', { id: 'limits-upstream-hold', placeholder: '10m', 'aria-label': '上游暂缓与恢复时长' });
  const live = h('p.hint.limits-live', { role: 'status', 'aria-live': 'polite' }, '正在读取这台机器的占用…');
  let liveCap = cap, usage = null;
  let rows = []; // {el, key, limit}: the inputs of each row, in order
  const addRow = (r, isNew) => {
    const key = h('input.text.lr-key', { value: r.key, readonly: !isNew || undefined, placeholder: 'CLI 或引擎', 'aria-label': 'CLI 或引擎', spellcheck: 'false' });
    const limit = h('input.text.lr-limit', { type: 'number', min: '1', step: '1', value: r.limit, 'aria-label': `${r.key || '新增一行'} 的上限` });
    const item = { key, limit };
    item.el = h('div.limits-row', key, limit,
      h('button.icon-btn', { type: 'button', title: '去掉这个上限', 'aria-label': `去掉 ${r.key || '这一行'} 的上限`, onclick: () => { rows = rows.filter((x) => x !== item); item.el.remove(); } }, icon('x')));
    rows.push(item);
    list.append(item.el);
    return item;
  };
  const read = () => ({ rows: rows.map((r) => ({ key: r.key.value, limit: r.limit.value })), total: total.value, load: load.value, cpu: cpu.value, mem: mem.value,
    upstream: upstream.checked, upstreamErrors: upstreamErrors.value, upstreamSessions: upstreamSessions.value, upstreamHold: upstreamHold.value });
  const paintLive = () => { live.textContent = limitsLiveText(read(), usage, liveCap); };
  const fill = () => {
    rows = [];
    list.replaceChildren();
    for (const r of form.rows) addRow(r, false);
    total.value = form.total;
    load.value = form.load;
    cpu.value = form.cpu;
    mem.value = form.mem;
    upstream.checked = form.upstream;
    upstreamErrors.value = form.upstreamErrors;
    upstreamSessions.value = form.upstreamSessions;
    upstreamHold.value = form.upstreamHold;
    paintLive();
  };
  for (const el of [total, load, cpu, mem, upstream, upstreamErrors, upstreamSessions, upstreamHold]) el.addEventListener('input', paintLive);
  fill();
  let closed = false, polling = false, ctl = null;
  const poll = async () => {
    if (closed || polling || !hostFocused(hostID) || (typeof document !== 'undefined' && document.hidden)) return;
    polling = true;
    try {
      const [hr, c] = await Promise.all([hostApi.hostResources(), hostApi.taskCapacity()]);
      if (closed || !hostFocused(hostID)) return;
      usage = { cpu: hr?.cpu?.percent, mem: hr?.memory?.usedPercent };
      liveCap = c;
    } catch { /* keep the last reading; the next tick retries */ }
    finally { polling = false; }
    if (!closed && hostFocused(hostID)) paintLive();
  };
  const onVis = () => { if (!document.hidden) void poll(); };
  if (typeof document !== 'undefined') document.addEventListener('visibilitychange', onVis);
  const timer = setInterval(poll, 5000);
  const stopPolling = () => {
    closed = true;
    clearInterval(timer);
    if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', onVis);
  };
  const offHost = bus.on('host', () => {
    if (!hostFocused(hostID)) {
      stopPolling();
      ctl?.close?.(null);
    }
  });
  const dispose = () => {
    stopPolling();
    offHost?.();
  };
  poll();
  const res = await modal({
    title: '后台任务名额', center: true,
    body: h('div', h('p.hint', '全机所有后台任务共用。保存后写回 config.json 的 tasks（先备份），队列下一次准入就用新值，已在运行的任务不受影响。CPU 和内存按这台机器实际采样（不是负载），超过上限时新任务排队，降下来自动放行。'),
      live,
      list,
      h('button.btn.sm', { type: 'button', onclick: () => addRow({ key: '', limit: '' }, true).key.focus() }, icon('plus'), '添加 CLI 或引擎'),
      h('div.form-row', h('label', { for: 'limits-total' }, '全局上限'), total),
      h('div.form-row', h('label', { for: 'limits-load' }, '负载超过（%）时新任务排队'), load),
      h('div.form-row', h('label', { for: 'limits-cpu' }, 'CPU 超过（%）时新任务排队'), cpu),
      h('div.form-row', h('label', { for: 'limits-mem' }, '内存超过（%）时新任务排队'), mem),
      h('div.form-row', h('label', { for: 'limits-upstream' }, '上游爆发时暂缓新任务（默认关）'), upstream),
      h('div.form-row', h('label', { for: 'limits-upstream-errors' }, '错误次数阈值'), upstreamErrors),
      h('div.form-row', h('label', { for: 'limits-upstream-sessions' }, '会话数阈值'), upstreamSessions),
      h('div.form-row', h('label', { for: 'limits-upstream-hold' }, '暂缓与恢复时长'), upstreamHold),
      err),
    buttons: [{ label: '取消', value: null }, { label: '保存', primary: true, onClick: async () => {
      if (busy || !hostFocused(hostID)) return false;
      const edit = limitsEdit(base, read());
      if (edit.error) { err.textContent = edit.error; return false; }
      busy = true; err.textContent = '正在保存…';
      try { return await hostApi.setTaskLimits(base, edit.next); } catch (e) {
        busy = false;
        if (!hostFocused(hostID)) return false;
        // Changed since the form opened: show what holds now, ask again.
        if (e.status === 409 && e.body?.current) {
          const c = e.body.current;
          base = c;
          form = limitsForm({ total: c.limit, maxLoad: c.maxLoad, maxCPU: c.maxCPU, maxMem: c.maxMem,
            upstream: c.upstream, upstreamErrors: c.upstreamErrors, upstreamSessions: c.upstreamSessions, upstreamHold: c.upstreamHold,
            rows: Object.entries(c.limits || {}).sort((x, y) => y[1] - x[1] || x[0].localeCompare(y[0])).map(([key, limit]) => ({ key, limit })) });
          fill();
          err.textContent = errorLine(e) + '（已换成最新值）';
        } else err.textContent = errorLine(e);
        return false;
      }
    } }],
    init: (c) => { ctl = c; c.box.classList.add('limits-dialog'); },
    onDispose: dispose,
  }).finally(stopPolling);
  if (!res) return;
  if (hostFocused(hostID)) refreshBgTasks();
  const changes = res.changes || [];
  const tell = lead && changes.length ? { label: '告诉 LD', run: () => tellLead(lead, changes, hostID) } : undefined;
  toast(limitsSavedText(changes), '', tell ? { action: tell } : undefined);
  if (res.drainError) toast('已保存，但队列没能立即按新值准入：' + res.drainError + '（下一个任务结束时会再试）', 'warn');
}

async function tellLead(a, changes, hostID = a?.hostID || (typeof activeHostID === 'function' ? activeHostID() : 'self')) {
  const hostApi = typeof apiFor === 'function' ? apiFor(hostID) : api;
  const text = limitsLdText(changes);
  try {
    const res = await hostApi.enqueue(a.run, { text, submit: true, source: 'limits', when: 'auto' });
    toast(res.item?.native ? nativeLabel(res.item) : isDeliveryUnknown(res) ? UNKNOWN_DELIVERY_MESSAGE : res.delivered ? '已告诉 LD' : 'LD 正忙，已排队');
  } catch (e) { if (isDeliveryUnknown(e)) toast(UNKNOWN_DELIVERY_MESSAGE, 'warn'); else toastError('告诉 LD 失败：', e); }
}

teamHeaderExtras.push((p) => {
  const host = p.hostID || p.agent?.hostID || activeHostID();
  const el = h('div.keep-full', { dataset: { run: p.agent?.run || '', host } });
  paint(el);
  return el;
});

addAgentRowExtra((a) => {
  if (!a?.run) return null;
  const hostID = a.hostID || activeHostID();
  if (!hostFocused(hostID)) return null;
  const [r] = remindersFor(a, hostID);
  if (!r) return null;
  const card = a.hostID ? a : { ...a, hostID };
  const node = h('button.kf-chip', { type: 'button', tabIndex: -1, title: `${r.text}\n点击提醒 LD 补满：${r.message}`,
    onclick: (e) => { e.stopPropagation(); remind(card, r); }, onmousedown: (e) => e.stopPropagation() }, `${r.key} 空 ${r.free}`);
  return { node, label: r.text };
});

// The sidebar repaints on both by itself.
bus.on('bgtasks', paintAll);
bus.on('agents', paintAll);

// ---------- settings ----------
function keepFullSection() {
  const hostID = activeHostID(), hostApi = apiFor(hostID);
  const current = () => box.isConnected && hostFocused(hostID);
  const box = h('div.set-group', { role: 'group', 'aria-labelledby': 'keep-full-h' }, h('h3#keep-full-h', '后台任务名额'),
    h('p.team-note', '上限、负载门槛和 CPU/内存派活上限点团队头部的名额修改（写回 config.json 的 tasks）。勾选「保持满员」后，运行数低于上限、没有排队、且 LD 停在提示符超过 3 分钟时，团队头部和 LD 那一行会出现提醒；只有点「提醒 LD 补满」才会发出下面这句话，不会自动派任务。'));
  const body = h('div', h('div.team-msg', '正在读取…'));
  box.append(body);
  let cap = null, msg = null, saving = false;
  const save = async (keys, text) => {
    if (saving || !current()) return;
    saving = true;
    try {
      const next = await hostApi.setTaskCapacity({ keepFull: keys, fillText: text });
      if (hostFocused(hostID)) refreshBgTasks();
      if (current()) { cap = next; msg = { text: '已保存', cls: '' }; }
    } catch (e) {
      if (current()) msg = { text: '保存失败：' + errorLine(e), cls: 'err' };
    } finally {
      saving = false;
      if (current()) render();
    }
  };
  function render() {
    const status = msg ? h('div.team-msg' + (msg.cls ? '.' + msg.cls : ''), { role: 'status' }, msg.text) : null;
    if (!cap) { body.replaceChildren(status || h('div.team-msg', '正在读取…')); return; }
    const kept = () => cap.rows.filter((r) => r.keepFull).map((r) => r.key);
    const text = h('input.text', { value: cap.fillText, 'aria-label': '提醒 LD 补满时发的话', spellcheck: 'false', maxlength: 500,
      onchange: () => save(kept(), text.value) });
    body.replaceChildren(
      ...(cap.rows.length ? cap.rows.map((r) => h('label.set-row',
        h('span.lbl', `${r.key}（上限 ${r.limit}，运行 ${r.running}）`),
        h('input', { type: 'checkbox', checked: !!r.keepFull, disabled: saving || undefined, 'aria-label': `${r.key} 保持满员`,
          onchange: (e) => save(e.target.checked ? [...kept(), r.key] : kept().filter((k) => k !== r.key), cap.fillText) }),
        '保持满员'))
        : [h('div.team-msg', '没有配置 tasks.limits，没有可以保持满员的 CLI。')]),
      cap.rows.length ? h('div.set-row', h('span.lbl', '提醒的话'), text) : '',
      cap.rows.length ? h('p.team-note', '可用 {cli} {running} {limit} {free}；清空即恢复默认。') : '',
      status || '');
  }
  hostApi.taskCapacity().then(
    (c) => { if (!current()) return; cap = c; render(); },
    (e) => { if (!current()) return; msg = { text: '读取失败：' + errorLine(e), cls: 'err' }; render(); },
  );
  return box;
}
addSettingsSection('agent', keepFullSection);
