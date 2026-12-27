// 设置 › 键盘：Argo 全局快捷键的查看、改键、清除、恢复默认与冲突处理
// （feat/custom-shortcuts）。
//
// 一套配置同时驱动三个表面：
//   - 页面按键：commands.js setOverrides() 重建每个命令的有效 keys；
//   - 设置页与命令面板：读的是同一份有效 keys（shortcutOf/displayKeyOf）；
//   - Mac 原生菜单：bridge 发 shortcutOverrides，壳按同一映射重建菜单。
// 规则函数全部在 shortcuts-model.js（node 可测），这里只负责 DOM、持久化和壳同步。
import { h, isMac, bus, asset, ensureStylesheet } from './util.js';
import { app, saveSettings } from './state.js';
import { all as allCommands, setOverrides, defaultSpecOf, keyLabel, displayKeyOf, get as getCommand, setShortcutCapture } from './commands.js';
import { normalizeOverrides, validateSpec, specFromEvent, findConflicts, planReassign } from './shortcuts-model.js';
import { settingsCategories, settingsOpen } from './settings.js';
import { inNativeShell, shellHas, post, SHELL_CAP } from './bridge.js';
import { isImeOwned } from './ime.js';
import { toast, dialogOpen, menuOpen, registerDialog } from './ui.js';

const SETTING_KEY = 'customShortcuts';
// 只列有标题、当前不隐藏的命令；内部隐藏命令不开放改键。
const editableCommands = () => allCommands().filter((c) => c.title && !(typeof c.hidden === 'function' ? c.hidden() : c.hidden));
const knownIds = () => new Set(allCommands().map((c) => c.id));

function storedMap(known = knownIds()) {
  return normalizeOverrides(app.settings[SETTING_KEY] || {}, known);
}
// 仅清洗非法值；保留动态隐藏和尚未注册命令的合法覆盖，防止跨主机或启动时丢失配置。
function cleanStored(raw = app.settings[SETTING_KEY]) {
  const out = new Map();
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return out;
  for (const [id, spec] of Object.entries(raw)) {
    if (spec === null) { out.set(id, null); continue; }
    if (typeof spec === 'string' && validateSpec(spec).ok) out.set(id, spec);
  }
  return out;
}
function withPreserved(next, known = knownIds()) {
  const merged = new Map();
  for (const [id, spec] of cleanStored()) {
    if (!known.has(id)) merged.set(id, spec);
  }
  for (const [id, spec] of next) merged.set(id, spec);
  return merged;
}
// 有效键的展示文本（无键返回空串）。
const keyText = (c) => displayKeyOf(c);

// ---------- 持久化与壳同步 ----------
function persist(next) {
  // Map → 普通对象；null 保留（显式清除），空对象写 {} 而不是删除，这样
  // settings-sync 的 changedFields 能把「全部恢复默认」同步给其他窗口。
  app.settings[SETTING_KEY] = Object.fromEntries(next);
  saveSettings();
  setOverrides(cleanStored());
  syncShell();
}
// 把当前覆盖层发给 Mac 壳重建原生菜单；旧壳或普通浏览器静默跳过。
export function syncShell() {
  if (!inNativeShell() || !shellHas(SHELL_CAP.shortcutOverrides)) return;
  post({ type: 'shortcutOverrides', overrides: app.settings[SETTING_KEY] || {} });
}
// 启动或配置导入后，按存储值重建页面按键并同步壳。
export function applyStoredShortcuts() {
  closeConflict();
  const raw = app.settings[SETTING_KEY];
  const cleaned = cleanStored(raw);
  // 存储里有非法值时清洗后写回（只在真的发生变化时）；合法的未注册或动态隐藏命令保留。
  if (raw && typeof raw === 'object' && JSON.stringify(Object.fromEntries(cleaned)) !== JSON.stringify(raw)) {
    app.settings[SETTING_KEY] = Object.fromEntries(cleaned);
    saveSettings();
  }
  setOverrides(cleaned);
  syncShell();
}

// 另一个窗口改了快捷键：storage 事件经 settings-sync 落到 app.settings 后，
// 本窗口重建自己的按键表（state.js 会带 keys 发 settings-external 事件）。
bus.on('settings-external', ({ keys } = {}) => {
  if (Array.isArray(keys) && keys.includes(SETTING_KEY)) {
    closeConflict();
    setOverrides(cleanStored());
    syncShell();
  }
});
// 壳在另一处（暂无第二个入口，预留）推回覆盖层：与本地一致才接收，避免回声。
window.addEventListener('loom:native', (e) => {
  const d = e.detail;
  if (d?.type !== 'shortcutOverrides' || !d.overrides || typeof d.overrides !== 'object') return;
  const incoming = cleanStored(d.overrides);
  const current = cleanStored();
  const same = incoming.size === current.size && [...incoming].every(([id, spec]) => current.get(id) === spec);
  if (same) return;
  closeConflict();
  app.settings[SETTING_KEY] = Object.fromEntries(incoming);
  saveSettings();
  setOverrides(incoming);
  if (settingsOpen()) renderMounted();
});

// ---------- 改键捕获 ----------
let capturingId = null;
let captureAbort = null;
let repeatAbort = null;
let captureViewObserver = null;
// A conflict owns its window listeners only while its settings view owns it.
let conflictAbort = null;
let conflictDialog = null;
function closeConflict() { conflictAbort?.(); }
function endRepeat() {
  repeatAbort?.();
  repeatAbort = null;
  captureViewObserver?.disconnect();
  captureViewObserver = null;
  setShortcutCapture(false);
}
function cancelCapture() {
  closeConflict();
  captureAbort?.();
  captureAbort = null;
  capturingId = null;
  endRepeat();
  renderMounted();
}
// closeSettings() 只隐藏页面；捕获监听必须在视图隐藏时同步释放。
bus.on('settings-visibility', (open) => {
  if (!open && (capturingId || repeatAbort || conflictAbort)) cancelCapture();
});
// show() covers tab clicks, keyboard navigation, search and openSettings(cat).
bus.on('settings-category', (id) => {
  if (id !== 'shortcuts' && (capturingId || repeatAbort || conflictAbort)) cancelCapture();
});
bus.on('host', () => {
  if (capturingId || repeatAbort || conflictAbort) cancelCapture();
});
// 首个 keydown 完成录入后，同一物理按键的 repeat 仍属于这次手势；主键
// keyup 或窗口 blur 才结束它，普通快捷键自己的 repeat 不受影响。
function armRepeat(event) {
  const code = event.code;
  const metaHeld = !!event.metaKey;
  const onRepeat = (e) => {
    if ((conflictDialog ? !conflictDialog.isTop() : dialogOpen()) || menuOpen()) { endRepeat(); return; }
    if (isImeOwned(e)) return;
    if (!e.repeat) { endRepeat(); return; }
    if (e.code !== code) return;
    e.preventDefault();
    e.stopPropagation();
  };
  const onKeyUp = (e) => {
    if (e.code === code || (metaHeld && (e.key === 'Meta' || e.code === 'MetaLeft' || e.code === 'MetaRight'))) endRepeat();
  };
  const onBlur = () => endRepeat();
  repeatAbort = () => {
    window.removeEventListener('keydown', onRepeat, true);
    window.removeEventListener('keyup', onKeyUp, true);
    window.removeEventListener('blur', onBlur, true);
  };
  window.addEventListener('keydown', onRepeat, true);
  window.addEventListener('keyup', onKeyUp, true);
  window.addEventListener('blur', onBlur, true);
  setShortcutCapture(true, code);
}
function observeAncestors(root, options, callback) {
  const list = [];
  for (let p = root; p; p = p.parentNode || p.parent) {
    const obs = new MutationObserver(callback);
    const isDoc = p.nodeType === 9 || p === document;
    obs.observe(p, isDoc ? { childList: true } : options);
    list.push(obs);
  }
  return {
    disconnect() {
      for (const obs of list) obs.disconnect();
      list.length = 0;
    },
  };
}
function startCapture(id, anchor) {
  if (capturingId || repeatAbort || conflictAbort) cancelCapture();
  capturingId = id;
  setShortcutCapture(true);
  renderMounted();
  // Watch only the owning settings view and its ancestor chain while a capture
  // gesture owns the dispatcher, avoiding document-wide subtree callbacks.
  captureViewObserver = observeAncestors(mounted, { childList: true }, () => {
    if (!mounted?.isConnected && (capturingId || repeatAbort)) cancelCapture();
  });
  const onKey = (e) => {
    if (dialogOpen() || menuOpen()) { cancelCapture(); return; }
    if (isImeOwned(e)) return;
    e.preventDefault();
    e.stopPropagation();
    if (e.key === 'Escape') { cancelCapture(); return; }
    const spec = specFromEvent(e, isMac);
    if (!spec) { renderHint(id, '继续按住 ⌘/Ctrl、⌥/Alt 或 Control，再按要绑定的键'); return; }
    const bad = validateSpec(spec);
    if (!bad.ok) { renderHint(id, bad.reason); return; }
    finishCapture(id, spec, e);
  };
  const onPointer = (e) => {
    if (!e.target.closest?.('[data-capture="' + id + '"]')) cancelCapture();
  };
  const onBlur = () => cancelCapture();
  captureAbort = () => {
    window.removeEventListener('keydown', onKey, true);
    window.removeEventListener('pointerdown', onPointer, true);
    window.removeEventListener('blur', onBlur, true);
  };
  window.addEventListener('keydown', onKey, true);
  window.addEventListener('pointerdown', onPointer, true);
  window.addEventListener('blur', onBlur, true);
  const captureBtn = mountedState?.rows?.get?.(id)?.keyArea || mounted?.querySelector?.(`[data-capture="${id}"]`);
  (captureBtn?.isConnected ? captureBtn : anchor)?.focus?.();
}
function renderHint(id, text) {
  const chip = document.querySelector(`[data-capture="${id}"] .sc-hint`);
  if (chip) chip.textContent = text;
}
function finishCapture(id, spec, event) {
  const commands = allCommands();
  const known = new Set(commands.map((c) => c.id));
  const titles = new Map(commands.map((c) => [c.id, c.title || c.id]));
  const plan = planReassign(commands.map((c) => ({ id: c.id, defaultSpecs: defaultSpecOf(c.id) })), storedMap(known), id, spec, isMac, titles);
  captureAbort?.();
  captureAbort = null;
  capturingId = null;
  armRepeat(event);
  if (plan.reserved) {
    renderMounted();
    toast(`macOS 已把 ${keyLabel(spec)} 留给「${plan.reserved}」，不能绑定给 Argo 命令`, 'warn');
    return;
  }
  const next = withPreserved(plan.next, known);
  if (plan.conflicts.length) {
    renderMounted();
    askConflict(id, spec, { ...plan, next });
    return;
  }
  persist(next);
  renderMounted();
}
// 冲突选择用贴在行内的弹层（不是屏幕中央的模态框）：说清谁占着这个键，
// 用户确认后占用者让出，取消则什么都不改。
function askConflict(id, spec, plan) {
  closeConflict();
  const row = document.querySelector(`[data-cmd-row="${id}"]`);
  if (!row) { persist(plan.next); renderMounted(); return; }
  const pop = h('div.menu.sc-conflict-pop', { role: 'dialog', 'aria-label': '快捷键冲突' },
    ...plan.conflicts.map((c) => h('div.sc-conflict-line',
      h('strong', keyLabel(spec)),
      h('span', ` 当前由「${c.title}」使用`))),
    h('div.sc-conflict-btns',
      h('button.btn.sm.primary', { type: 'button', onclick: () => { if (conflictAbort !== close) return; close(); persist(plan.next); renderMounted(); } },
        `替换为「${getCommand(id)?.title || id}」`),
      h('button.btn.sm', { type: 'button', onclick: () => { if (conflictAbort !== close) return; close(); renderMounted(); } }, '取消')));
  let observer = null;
  let closed = false;
  let dialog = null;
  const close = () => {
    if (closed) return;
    closed = true;
    const d = dialog;
    dialog = null;
    if (conflictDialog === d) conflictDialog = null;
    d?.remove();
    observer?.disconnect();
    pop.remove();
    window.removeEventListener('pointerdown', outside, true);
    window.removeEventListener('keydown', escape, true);
    if (conflictAbort === close) conflictAbort = null;
  };
  const outside = (e) => {
    if ((dialog && !dialog.isTop()) || menuOpen()) return;
    if (!pop.contains(e.target)) close();
  };
  const escape = (e) => {
    if (e.key !== 'Escape' || e.defaultPrevented || isImeOwned(e) || (dialog ? !dialog.isTop() : dialogOpen()) || menuOpen()) return;
    e.preventDefault();
    e.stopPropagation();
    close();
  };
  conflictAbort = close;
  dialog = typeof registerDialog === 'function' ? registerDialog({
    close: () => close(),
    onShortcut: (cmdId) => { if (cmdId === 'closeTab') close(); },
  }) : null;
  conflictDialog = dialog;
  row.append(pop);
  window.addEventListener('pointerdown', outside, true);
  window.addEventListener('keydown', escape, true);
  observer = observeAncestors(pop, { childList: true, attributes: true, attributeFilter: ['class', 'hidden', 'style'] }, (records) => {
    if (!pop.isConnected) { close(); return; }
    if ((!records?.length || records.some((r) => r.type === 'attributes')) && pop.getClientRects && !pop.getClientRects().length) close();
  });
  pop.querySelector('button.primary')?.focus();
}

// ---------- 单行操作 ----------
function clearOne(id) {
  const next = cleanStored();
  next.set(id, null);
  persist(next);
  renderMounted();
}
function resetOne(id) {
  const next = cleanStored();
  next.delete(id);
  persist(next);
  renderMounted();
}
function resetAll() {
  persist(new Map());
  renderMounted();
  toast('已恢复全部默认快捷键');
}

// ---------- 设置页渲染 ----------
let mounted = null;
let mountedState = null;
function renderMounted() { if (mounted?.isConnected) fill(mounted); }

function rowSig(c, overridden, hasConflict) {
  return `${capturingId === c.id ? 1 : 0}\0${c.keys.length ? 1 : 0}\0${keyText(c)}\0${hasConflict ? 1 : 0}\0${overridden ? 1 : 0}`;
}

function renderKeyArea(c, overridden, hasConflict) {
  const id = c.id;
  return capturingId === id
    ? h('button.sc-capture', { type: 'button', dataset: { capture: id }, 'aria-label': `为「${c.title}」捕获新快捷键` },
        h('span.sc-capture-text', '按下新的快捷键…'),
        h('span.sc-hint', { role: 'status' }, 'Esc 取消'))
    : h('div.sc-key-cell', { dataset: { capture: id } },
        h('span.key', c.keys.length ? h('kbd', keyText(c)) : h('span.sc-empty', '无快捷键')),
        hasConflict ? h('span.sc-warn', { title: '与其他命令冲突' }, '冲突') : null,
        h('button.btn.sm', { type: 'button', 'aria-label': `修改「${c.title}」的快捷键`, onclick: (e) => startCapture(id, e.currentTarget) }, '改键'),
        c.keys.length ? h('button.btn.sm', { type: 'button', 'aria-label': `清除「${c.title}」的快捷键`, onclick: () => clearOne(id) }, '清除') : null,
        overridden ? h('button.btn.sm', { type: 'button', 'aria-label': `恢复「${c.title}」的默认快捷键`, onclick: () => resetOne(id) }, '恢复默认') : null);
}

function commandRow(c, stored, conflictIds) {
  const id = c.id;
  const overridden = stored.has(id);
  const hasConflict = conflictIds.has(id);
  const keyArea = renderKeyArea(c, overridden, hasConflict);
  const category = c.category || '其他';
  const row = h('div.set-row.sc-row', { dataset: { cmdRow: id, keywords: '快捷键 按键 绑定 冲突 shortcut keybinding ' + c.title } },
    h('div.lbl', h('span.sc-title', c.title), h('small', category)),
    keyArea);
  return { row, keyArea, title: c.title, category, sig: rowSig(c, overridden, hasConflict) };
}

function fill(box) {
  ensureStylesheet('custom-shortcuts', asset('/css/custom-shortcuts.css'));
  closeConflict();
  if (mounted && mounted !== box && (capturingId || repeatAbort)) cancelCapture();
  mounted = box;
  const commands = editableCommands();
  const all = allCommands();
  const known = new Set(all.map((c) => c.id));
  const stored = storedMap(known);
  const allStored = cleanStored();
  const conflicts = findConflicts(all.map((c) => ({ id: c.id, defaultSpecs: defaultSpecOf(c.id) })), stored, isMac);
  const conflictIds = new Set();
  for (const ids of conflicts.values()) for (const cid of ids) conflictIds.add(cid);
  const groups = new Map();
  for (const c of commands) {
    const cat = c.category || '其他';
    if (!groups.has(cat)) groups.set(cat, []);
    groups.get(cat).push(c);
  }
  const ordered = [];
  for (const list of groups.values()) for (const c of list) ordered.push(c);
  const shellNoteOn = inNativeShell() && !shellHas(SHELL_CAP.shortcutOverrides);
  const resetAllDisabled = allStored.size === 0;

  const canPatch = !!mountedState
    && mountedState.box === box
    && (mountedState.group.parentNode === box || mountedState.group.parent === box)
    && mountedState.shellNoteOn === shellNoteOn
    && mountedState.order.length === ordered.length
    && ordered.every((c, i) => {
      if (mountedState.order[i] !== c.id) return false;
      const entry = mountedState.rows.get(c.id);
      return !!entry && entry.title === c.title && entry.category === (c.category || '其他');
    });

  if (canPatch) {
    if (mountedState.resetAllDisabled !== resetAllDisabled) {
      mountedState.resetAllDisabled = resetAllDisabled;
      mountedState.resetAllBtn.disabled = resetAllDisabled;
      if (typeof mountedState.resetAllBtn.setAttribute === 'function') {
        if (resetAllDisabled) mountedState.resetAllBtn.setAttribute('disabled', '');
        else mountedState.resetAllBtn.removeAttribute('disabled');
      }
    }
    for (const c of ordered) {
      const entry = mountedState.rows.get(c.id);
      const overridden = stored.has(c.id);
      const hasConflict = conflictIds.has(c.id);
      const nextSig = rowSig(c, overridden, hasConflict);
      if (nextSig === entry.sig) continue;
      const nextKeyArea = renderKeyArea(c, overridden, hasConflict);
      entry.keyArea.remove();
      entry.row.append(nextKeyArea);
      entry.keyArea = nextKeyArea;
      entry.sig = nextSig;
    }
    return;
  }

  const shellNote = shellNoteOn
    ? h('p.settings-desc', '这台 Mac 上的 Argo 版本较旧：页面快捷键已生效，原生菜单要升级后才会同步。')
    : null;
  const resetAllBtn = h('button.btn.sm', { type: 'button', disabled: resetAllDisabled, onclick: resetAll }, '恢复全部默认');
  const rows = new Map();
  const order = [];
  const group = h('div.set-group',
    h('h3', '全部命令'),
    h('div.sc-toolbar',
      resetAllBtn,
      h('span.sc-toolbar-note', isMac ? '⌘ 是 Command 键；菜单与页面使用同一份配置' : 'Ctrl 是主修饰键；终端里纯 Ctrl 组合仍归 shell，页面自动补 Ctrl+Alt 别名')),
    ...[...groups.entries()].flatMap(([cat, list]) => [
      h('h4.sc-cat-head', cat),
      ...list.map((c) => {
        const entry = commandRow(c, stored, conflictIds);
        rows.set(c.id, entry);
        order.push(c.id);
        return entry.row;
      }),
    ]));
  box.replaceChildren(...[
    h('h2.settings-h', '键盘快捷键'),
    h('p.settings-desc', '可改键、清除或恢复默认快捷键。更改会自动保存，并同步到 Mac 菜单。'),
    shellNote,
    group,
  ].filter(Boolean));
  mountedState = { box, group, shellNoteOn, resetAllBtn, resetAllDisabled, order, rows };
}

settingsCategories.push({
  id: 'shortcuts', label: '键盘快捷键', icon: 'keyboard',
  render: (box) => fill(box),
});
