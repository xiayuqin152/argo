// 「工作区详情」 (WN): one Markdown note and a set of titled requirement / MR /
// document links for a workspace, in a popover anchored to the entry that
// opened it (sidebar workspace menu, overview group/card) — no centered
// dialog. The note renders through file-markdown.js; an internal MR link
// shows the sidebar's state badge and opens the existing MR detail. Reads
// happen once per open; MR states are cached per page (no polling).
import { h, icon, bus, morph } from './util.js';
import { apiFor } from './api.js';
import { activeHostID } from './host-client.js';
import { app } from './state.js';
import { toastError, registerDialog, menuOpen } from './ui.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { renderFileMarkdown } from './file-markdown.js';
import { openSystem } from './link-actions.js';
import { LINK_KINDS, LINK_KIND_LABELS, LINK_MAX, NOTE_MAX, TITLE_MAX, linkKindLabel, cleanLinkDraft, normalizeDetails, createLinkFactsCache } from './workspace-notes-model.js';
import { WORKSPACE_STATUSES, normalizeWorkspaceStatus } from './workspace-status-model.js';
import { setWorkspaceStatus } from './workspace-status.js';
import { workspaceLineageDetails } from './workspace-lineage.js';

let pop = null;   // the one open popover
let st = null;    // its state
let nodes = null; // its stable nodes
let wsDialog = null;
let wsIme = null, unbindWsIme = null;
let outside = null, onKey = null;
// The internal adapter (MR link state and the existing MR detail), injected
// by main.js the way the overview receives its MR source: core files never
// name the adapter module.
let mrSource = null;
const factsCache = createLinkFactsCache();

export function initWorkspaceNotes({ mr } = {}) {
  mrSource = mr || null;
  if (pop) void loadFacts();
}

const validLink = (l) => !!l && typeof l.id === 'string' && typeof l.kind === 'string' && typeof l.title === 'string' && typeof l.url === 'string';
function sameLinks(a, b) {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    const x = a[i], y = b[i];
    if (x.id !== y.id || x.kind !== y.kind || x.title !== y.title || x.url !== y.url) return false;
  }
  return true;
}
function setLinks(mine, raw) {
  const next = Array.isArray(raw) ? raw.filter(validLink) : [];
  if (sameLinks(mine.links, next)) return;
  mine.links = next;
  mine.linksVersion++;
}
const focusedHost = (hostID) => hostID === activeHostID();

// openWorkspaceDetails shows ws's details. {x, y} is where the opening menu
// was; {anchor} is a button to sit beside (the overview's group header).
export function openWorkspaceDetails(ws, { x = 0, y = 0, anchor = null } = {}) {
  if (!ws?.id) return false;
  closeWorkspaceDetails();
  st = {
    ws, hostID: ws.hostID || activeHostID(), wsId: ws.id, name: ws.name || '',
    x, y, anchor, returnFocus: document.activeElement,
    text: '', links: [], revision: '', loading: true, error: '',
    editing: false, draft: '', saving: false, noteErrorEl: null, conflict: null,
    statusBusy: false,
    adding: false, addKind: LINK_KINDS[0], addTitle: '', addUrl: '', addError: '', addingBusy: false,
    removing: '', facts: new Map(), dead: false,
    renderedNotes: null, linksVersion: 0, renderedLinksVersion: 0, placed: false,
  };
  build();
  return true;
}

export function closeWorkspaceDetails(restoreFocus = true) {
  if (st) { st.dead = true; st.releaseSaveFocus?.(); }
  const d = wsDialog;
  wsDialog = null;
  d?.remove();
  if (!pop) return;
  const focusInside = pop.contains(document.activeElement);
  const keep = st?.anchor?.isConnected ? st.anchor : st?.returnFocus?.isConnected ? st.returnFocus : null;
  // A save repaints the sidebar row; the captured button may be gone. The
  // row's own menu button is the same entry the popover came from.
  const back = keep || (st?.wsId ? document.querySelector(`.t-row[data-id$="${CSS.escape(st.wsId)}"] .row-more`) : null);
  unbindWsIme?.();
  unbindWsIme = null;
  wsIme = null;
  pop.remove();
  pop = null;
  document.removeEventListener('mousedown', outside, true);
  document.removeEventListener('keydown', onKey, true);
  window.removeEventListener('resize', place);
  st = null; nodes = null; outside = null; onKey = null;
  if (restoreFocus !== false && focusInside && back) back.focus({ preventScroll: true });
}

export const workspaceDetailsOpen = () => !!pop;

// A response belongs to the state object captured when its request started,
// not to whichever popover happens to be open when it arrives.
const stale = (mine) => !mine || mine.dead || st !== mine || !pop;

function build() {
  nodes = {};
  nodes.title = h('b.ws-details-title');
  nodes.close = h('button.icon-btn.ws-details-close', { type: 'button', title: '关闭（Esc）', 'aria-label': '关闭工作区详情', onclick: closeWorkspaceDetails }, icon('x'));
  nodes.conflict = h('div.ws-details-error.ws-details-conflict', { hidden: true, role: 'alert' });

  // 人工状态：原生 select 是拖拽看板之外的键盘等价入口。
  nodes.status = h('select.text.ws-status-select', { 'aria-label': '工作区人工状态', onchange: changeStatus },
    ...WORKSPACE_STATUSES.map(({ key, label }) => h('option', { value: key }, label)));
  nodes.statusSection = h('section.ws-details-section.ws-status-section',
    h('div.ws-details-head', h('h3', '人工状态')), nodes.status,
    h('p.ws-details-hint', '由你显式设置；Agent 完成或 MR 合并只提示，不会自动修改。'));
  nodes.lineage = workspaceLineageDetails(st.ws, { onNavigate: closeWorkspaceDetails });

  // 备注
  nodes.notesView = h('div.ws-notes-view');
  nodes.editBtn = h('button.btn.sm.ws-notes-edit-btn', { type: 'button', onclick: beginEdit }, icon('edit'), '编辑');
  nodes.textarea = h('textarea.text.ws-notes-input', {
    'aria-label': '工作区备注（Markdown）', rows: '10', spellcheck: 'false', maxlength: String(NOTE_MAX),
    'aria-describedby': 'ws-notes-save-hint',
    placeholder: '写清楚为什么建这个工作区、对应哪个需求、现在卡在哪。支持 Markdown。',
    oninput: (e) => { if (st) st.draft = e.target.value; },
  });
  nodes.saveBtn = h('button.btn.sm.primary', { type: 'button', onclick: () => saveNotes() }, '保存');
  nodes.cancelBtn = h('button.btn.sm', { type: 'button', onclick: cancelEdit }, '取消');
  nodes.noteStatus = h('p.ws-details-status', { role: 'status', 'aria-live': 'polite' });
  nodes.notesEdit = h('div.ws-notes-edit', { hidden: true }, nodes.textarea,
    h('p.ws-details-hint#ws-notes-save-hint', 'Ctrl/Cmd+Enter 保存 · Enter 换行'),
    h('div.ws-details-actions', nodes.cancelBtn, nodes.saveBtn), nodes.noteStatus);
  nodes.notes = h('section.ws-details-section.ws-notes',
    h('div.ws-details-head', h('h3', '备注'), h('span.fill'), nodes.editBtn), nodes.notesView, nodes.notesEdit);

  // 链接
  nodes.linkList = h('ul.ws-links', { 'aria-label': '工作区链接' });
  nodes.linksEmpty = h('p.ws-details-hint.ws-links-empty', '还没有链接。把需求、MR 和设计文档放在这里，回来就不用翻聊天记录。');
  nodes.addToggle = h('button.btn.sm.ws-link-add-toggle', { type: 'button', onclick: toggleAdd }, icon('plus'), '添加链接');
  nodes.addKind = h('select.text', { 'aria-label': '链接类型' }, ...LINK_KINDS.map((k) => h('option', { value: k }, LINK_KIND_LABELS[k])));
  nodes.addTitle = h('input.text', { 'aria-label': '链接标题', placeholder: '例如：账单改版 PRD', maxlength: String(TITLE_MAX), oninput: (e) => { if (st) st.addTitle = e.target.value; } });
  nodes.addUrl = h('input.text.code', { 'aria-label': '链接地址', placeholder: 'https://…', spellcheck: 'false', oninput: (e) => { if (st) st.addUrl = e.target.value; } });
  nodes.addError = h('p.error-text', { role: 'alert' });
  nodes.addCancel = h('button.btn.sm', { type: 'button', onclick: toggleAdd }, '取消');
  nodes.addSubmit = h('button.btn.sm.primary', { type: 'submit' }, '添加');
  nodes.addForm = h('form.ws-link-form', { hidden: true, onsubmit: submitLink },
    h('div.form-row', h('label', '类型'), nodes.addKind),
    h('div.form-row', h('label', '标题'), nodes.addTitle),
    h('div.form-row', h('label', '链接'), nodes.addUrl),
    nodes.addError,
    h('div.ws-details-actions', nodes.addCancel, nodes.addSubmit));
  nodes.links = h('section.ws-details-section.ws-links-section',
    h('div.ws-details-head', h('h3', '链接'), h('span.fill'), nodes.addToggle), nodes.linkList, nodes.linksEmpty, nodes.addForm);

  wsIme = createImeGuard();
  const hasNativeEvents = typeof document?.body?.addEventListener === 'function';
  pop = h('div.ws-details-pop', { 'data-native-overlay': true,
    role: 'dialog', 'aria-label': `工作区详情：${st.name}`, tabindex: '-1',
    oncontextmenu: (e) => { if (!e.target.closest('input, textarea')) e.preventDefault(); },
    ...(!hasNativeEvents ? {
      oncompositionstart: () => wsIme?.start(),
      oncompositionend: () => wsIme?.end(),
      onkeyup: (e) => wsIme?.onKeyUp(e),
      onfocusout: () => wsIme?.reset(),
    } : {}),
  },
    h('div.ws-details-top', nodes.title, nodes.close),
    h('div.ws-details-body', nodes.conflict, nodes.lineage, nodes.statusSection, nodes.notes, nodes.links));
  (document.getElementById('overlays') || document.body).append(pop);
  unbindWsIme = typeof pop.addEventListener === 'function' ? bindImeGuard(pop, wsIme) : null;
  wsDialog = typeof registerDialog === 'function' ? registerDialog({
    close: () => closeWorkspaceDetails(false),
    onShortcut: (id) => { if (id === 'closeTab') closeWorkspaceDetails(true); },
  }) : null;

  outside = (e) => {
    if (!pop || (wsDialog && !wsDialog.isTop()) || (typeof menuOpen === 'function' && menuOpen())) return;
    if (document.querySelector('.menu') || document.querySelector('.dialog')) return;
    if (!pop.contains(e.target)) closeWorkspaceDetails(false);
  };
  onKey = (e) => {
    if (!pop) return;
    // A menu or dialog opened from here owns its own keyboard and IME events.
    const nestedOpen = (wsDialog && !wsDialog.isTop()) || (typeof menuOpen === 'function' && menuOpen()) || !!document.querySelector('.menu') || !!document.querySelector('.dialog');
    if (nestedOpen) return;
    if (pop.contains(e.target) && wsIme?.ownsKeyDown(e)) {
      return;
    }
    if (e.isComposing || e.keyCode === 229) return;
    if (st?.editing && e.target === nodes.textarea && e.key === 'Enter' && (e.ctrlKey || e.metaKey)) {
      e.preventDefault(); e.stopPropagation();
      void saveNotes();
      return;
    }
    if (e.key === 'Escape' && !e.defaultPrevented) {
      e.preventDefault(); e.stopPropagation();
      if (st?.editing) cancelEdit();
      else closeWorkspaceDetails(true);
      return;
    }
    if (e.key === 'Tab' && pop.contains(document.activeElement)) {
      const controls = focusables();
      if (!controls.length) { e.preventDefault(); return; }
      const i = controls.indexOf(document.activeElement);
      const next = i < 0 ? (e.shiftKey ? controls.length - 1 : 0) : (i + (e.shiftKey ? -1 : 1) + controls.length) % controls.length;
      e.preventDefault(); controls[next].focus();
    }
  };
  document.addEventListener('mousedown', outside, true);
  document.addEventListener('keydown', onKey, true);
  window.addEventListener('resize', place);

  void load();
  pop.focus({ preventScroll: true });
}

function focusables() {
  if (!pop) return [];
  return [...pop.querySelectorAll('button:not(:disabled), input:not(:disabled), select:not(:disabled), textarea:not(:disabled), [tabindex]:not([tabindex="-1"])')]
    .filter((el) => el.getClientRects().length > 0);
}

function place() {
  if (!pop) return;
  const box = pop.getBoundingClientRect();
  let left = st.x, top = st.y;
  if (st.anchor?.isConnected) {
    const r = st.anchor.getBoundingClientRect();
    left = r.right + 8;
    top = r.top;
    if (left + box.width > innerWidth - 8) left = Math.max(8, r.left - box.width - 8);
  }
  pop.style.left = Math.max(8, Math.min(left, innerWidth - box.width - 8)) + 'px';
  pop.style.top = Math.max(8, Math.min(top, innerHeight - box.height - 8)) + 'px';
}

async function load() {
  const mine = st;
  if (stale(mine)) return;
  mine.loading = true; mine.error = '';
  mine.conflict = null;
  paint();
  try {
    const api = apiFor(mine.hostID);
    const [note, links] = await Promise.all([api.workspaceNote(mine.wsId), api.workspaceLinks(mine.wsId)]);
    if (stale(mine)) return;
    if (note?.revision && links?.revision && note.revision !== links.revision) {
      throw new Error('读取期间备注或链接有更新，请重试');
    }
    mine.text = typeof note?.text === 'string' ? note.text : '';
    setLinks(mine, links?.links);
    mine.revision = typeof note?.revision === 'string' ? note.revision : '';
    mine.loading = false;
  } catch (e) {
    if (stale(mine)) return;
    mine.loading = false;
    mine.error = e.message || '读取失败';
  }
  paint();
  if (!mine.error) void loadFacts();
}

// One read per MR link, shared through the page cache: the badge is the same
// state the sidebar shows, and staying open never polls.
async function loadFacts() {
  const mine = st;
  if (stale(mine) || !mrSource?.facts) return;
  const todo = mine.links.filter((l) => l.kind === 'mr' && !mine.facts.has(l.id)).map((l) => ({ id: l.id, url: l.url }));
  if (!todo.length) return;
  let changed = false;
  await Promise.all(todo.map(async ({ id, url }) => {
    const facts = await factsCache.get(url, (u) => mrSource.facts(u));
    if (stale(mine)) return;
    const prev = mine.facts.get(id) || null;
    mine.facts.set(id, facts);
    if (prev !== (facts || null)) changed = true;
  }));
  if (!stale(mine) && changed) { mine.linksVersion++; paintLinks(); }
}

function paint() {
  if (!pop || !st) return;
  const nextTitle = st.name ? `工作区详情 · ${st.name}` : '工作区详情';
  if (nodes.title.textContent !== nextTitle) nodes.title.textContent = nextTitle;
  const nextLabel = `工作区详情：${st.name}`;
  if (pop.getAttribute('aria-label') !== nextLabel) pop.setAttribute('aria-label', nextLabel);
  const conflictChanged = paintConflict();
  paintStatus();
  const notesChanged = paintNotes();
  const linksChanged = paintLinks();
  if (!st.placed || conflictChanged || notesChanged || linksChanged) {
    st.placed = true;
    place();
  }
}

function paintStatus() {
  if (!nodes || !st) return;
  nodes.status.value = normalizeWorkspaceStatus(st.ws?.status);
  nodes.status.disabled = st.statusBusy;
}

async function changeStatus() {
  const mine = st;
  if (stale(mine) || mine.statusBusy) return;
  const next = nodes.status.value;
  mine.statusBusy = true;
  paintStatus();
  await setWorkspaceStatus(mine.ws, next, mine.hostID);
  if (stale(mine)) return;
  mine.statusBusy = false;
  paintStatus();
}

function paintNotes() {
  const viewHidden = st.editing;
  const editHidden = !st.editing;
  const geomChanged = nodes.notesView.hidden !== viewHidden || nodes.notesEdit.hidden !== editHidden;
  nodes.notesView.hidden = viewHidden;
  nodes.notesEdit.hidden = editHidden;
  nodes.editBtn.hidden = st.editing || st.loading || !!st.error;
  nodes.saveBtn.disabled = st.saving;
  nodes.cancelBtn.disabled = st.saving;
  if (st.editing) return geomChanged;
  const mode = st.loading ? 'loading' : st.error ? 'error' : !st.text.trim() ? 'empty' : 'md';
  const value = mode === 'error' ? st.error : mode === 'md' ? st.text : '';
  if (st.renderedNotes && st.renderedNotes.mode === mode && st.renderedNotes.value === value) return geomChanged;
  st.renderedNotes = { mode, value };
  if (mode === 'loading') {
    nodes.notesView.replaceChildren(h('p.ws-details-hint', '正在读取…'));
    return true;
  }
  if (mode === 'error') {
    nodes.notesView.replaceChildren(h('div.ws-details-error', { role: 'alert' }, `读取失败：${st.error}`,
      h('button.btn.sm', { type: 'button', onclick: () => load() }, '重试')));
    return true;
  }
  if (mode === 'empty') {
    nodes.notesView.replaceChildren(h('p.ws-details-hint', '还没有备注。写清楚为什么建这个工作区、对应哪个需求、现在卡在哪；支持 Markdown。'));
    return true;
  }
  const hostID = st.hostID;
  nodes.notesView.replaceChildren(h('div.ws-notes-md', ...renderFileMarkdown(st.text, {
    linkTarget: () => null,
    onExternal: (href) => openSystem(href, hostID),
  })));
  return true;
}

function clearConflict(mine) {
  if (!mine) return;
  mine.conflict = null;
  if (!stale(mine)) paintConflict();
}

function paintConflict() {
  if (!nodes || !st) return false;
  const conflict = st.conflict;
  const nextHidden = !conflict;
  const changed = nodes.conflict.hidden !== nextHidden;
  nodes.conflict.hidden = nextHidden;
  if (!conflict) {
    if (nodes.conflict.childNodes.length > 0) nodes.conflict.replaceChildren();
    return changed;
  }
  if (nodes.conflict.childNodes.length > 0) return changed;
  nodes.conflict.replaceChildren(
    h('p', '工作区备注或链接已被其他修改更新。你的本次修改还未保存；可载入最新（放弃本次修改），或明确覆盖。'),
    h('div.ws-details-actions',
      h('button.btn.sm.ws-conflict-latest', { type: 'button', onclick: loadLatestConflict }, '载入最新'),
      h('button.btn.sm.primary.ws-conflict-overwrite', { type: 'button', onclick: overwriteConflict }, '覆盖')));
  return true;
}

function showConflict(mine, current, retry) {
  mine.conflict = { current, retry };
  paintConflict();
}

const conflictSnapshot = (e) => e?.status === 409 && e?.code === 'details_changed' && e.body?.current && typeof e.body.current === 'object' ? e.body.current : null;

function loadLatestConflict() {
  const mine = st;
  if (stale(mine) || !mine.conflict) return;
  applySaved(mine, mine.conflict.current);
  mine.editing = false; mine.draft = '';
  mine.adding = false; mine.addTitle = ''; mine.addUrl = ''; mine.addError = '';
  if (mine.noteErrorEl) { mine.noteErrorEl.remove(); mine.noteErrorEl = null; }
  nodes.addError.textContent = '';
  nodes.noteStatus.textContent = '已载入最新';
  clearConflict(mine);
  paint();
}

function overwriteConflict() {
  const mine = st;
  if (stale(mine) || !mine.conflict) return;
  const retry = mine.conflict.retry;
  clearConflict(mine);
  void retry();
}

function beginEdit() {
  st.editing = true; st.draft = st.text;
  nodes.textarea.value = st.draft;
  nodes.noteStatus.textContent = '';
  if (st.noteErrorEl) { st.noteErrorEl.remove(); st.noteErrorEl = null; }
  paintNotes();
  nodes.textarea.focus();
}

function cancelEdit() {
  if (st.saving) return;
  st.editing = false; st.draft = '';
  if (st.noteErrorEl) { st.noteErrorEl.remove(); st.noteErrorEl = null; }
  nodes.noteStatus.textContent = '';
  paintNotes();
  nodes.editBtn.focus({ preventScroll: true });
}

async function saveNotes(force = false) {
  const mine = st;
  if (stale(mine) || mine.saving) return;
  const draft = mine.draft;
  const editor = nodes.notesEdit;
  // As with Chat's holdControlFocus, disabling a control may drop focus to
  // body. Keep this editor's handoff only until another control/window wins.
  let ownsFocus = editor.contains(document.activeElement);
  const releaseFocus = () => {
    ownsFocus = false;
    document.removeEventListener('focusin', moved, true);
    window.removeEventListener('blur', releaseFocus);
    mine.releaseSaveFocus = null;
  };
  const moved = (e) => { if (!editor.contains(e.target)) releaseFocus(); };
  if (ownsFocus) {
    mine.releaseSaveFocus = releaseFocus;
    document.addEventListener('focusin', moved, true);
    window.addEventListener('blur', releaseFocus);
  }
  mine.saving = true;
  clearConflict(mine);
  nodes.noteStatus.textContent = '正在保存…';
  if (mine.noteErrorEl) { mine.noteErrorEl.remove(); mine.noteErrorEl = null; }
  paintNotes();
  try {
    const res = await apiFor(mine.hostID).setWorkspaceNote(mine.wsId, draft, force ? '*' : mine.revision);
    if (stale(mine)) return;
    applySaved(mine, res);
    mine.editing = mine.draft !== draft;
    nodes.noteStatus.textContent = mine.editing ? '本次内容已保存；后续修改尚未保存' : '已保存';
  } catch (e) {
    if (stale(mine)) return;
    const current = conflictSnapshot(e);
    if (current) {
      showConflict(mine, current, () => saveNotes(true));
      nodes.noteStatus.textContent = '保存冲突，请选择如何处理';
    } else {
      mine.noteErrorEl = h('p.error-text', { role: 'alert' }, `保存失败：${e.message || '未知错误'}`);
      nodes.notesEdit.insertBefore(mine.noteErrorEl, nodes.noteStatus);
      toastError('保存备注失败：', e);
    }
  } finally {
    const restore = ownsFocus && !document.hidden
      && (editor.contains(document.activeElement) || document.activeElement === document.body);
    releaseFocus();
    if (stale(mine)) return;
    mine.saving = false;
    paintNotes(); paintLinks();
    const target = mine.editing ? nodes.textarea : nodes.editBtn;
    if (restore && document.activeElement !== target && target.getClientRects().length) target.focus({ preventScroll: true });
  }
}

function applySaved(mine, res) {
  if (!res || typeof res !== 'object') return;
  if (typeof res.text === 'string') mine.text = res.text;
  if (Array.isArray(res.links)) setLinks(mine, res.links);
  if (typeof res.revision === 'string') mine.revision = res.revision;
  applyDetails(mine, res.details);
  void loadFacts();
}

// The sidebar's marker and every other view read the list the page already
// has; the saved summary is written into it and the row repaints.
function applyDetails(mine, details) {
  if (!details || typeof details !== 'object') return;
  const d = normalizeDetails(details);
  if (mine.ws) mine.ws.details = d;
  const w = app.workspaces.find((x) => x.id === mine.wsId);
  if (w) w.details = d;
  bus.emit('workspace-details', { hostID: mine.hostID, wsId: mine.wsId });
}

function paintLinkControls() {
  if (!nodes || !st) return false;
  const addToggleHidden = st.adding || st.links.length >= LINK_MAX;
  const addFormHidden = !st.adding;
  const linksEmptyHidden = st.loading || !!st.error || st.links.length > 0;
  const linkListHidden = st.links.length === 0;
  const geomChanged = nodes.addToggle.hidden !== addToggleHidden
    || nodes.addForm.hidden !== addFormHidden
    || nodes.linksEmpty.hidden !== linksEmptyHidden
    || nodes.linkList.hidden !== linkListHidden;
  nodes.addToggle.hidden = addToggleHidden;
  nodes.addForm.hidden = addFormHidden;
  nodes.linksEmpty.hidden = linksEmptyHidden;
  nodes.linkList.hidden = linkListHidden;
  nodes.addKind.disabled = st.addingBusy;
  nodes.addTitle.disabled = st.addingBusy;
  nodes.addUrl.disabled = st.addingBusy;
  nodes.addSubmit.disabled = st.addingBusy;
  const nextSubmitText = st.addingBusy ? '添加中…' : '添加';
  if (nodes.addSubmit.textContent !== nextSubmitText) nodes.addSubmit.textContent = nextSubmitText;
  return geomChanged;
}

function paintLinks() {
  if (!nodes || !st) return false;
  const controlsChanged = paintLinkControls();
  if (st.renderedLinksVersion === st.linksVersion) return controlsChanged;
  st.renderedLinksVersion = st.linksVersion;
  morph(nodes.linkList, st.links.map(linkRow));
  return true;
}

function linkRow(l) {
  const facts = st.facts.get(l.id) || null;
  const badge = l.kind === 'mr' && facts
    ? h('span.bd-state.ws-link-state', { dataset: { tone: facts.tone }, title: facts.label }, (facts.draft ? '草稿 · ' : '') + facts.state)
    : null;
  return h('li.ws-link', { key: l.id, dataset: { kind: l.kind } },
    h('button.ws-link-open', { type: 'button', title: l.url, 'aria-label': `${linkKindLabel(l.kind)}：${l.title}`, onclick: () => openLink(l) },
      h('span.ws-link-kind', { dataset: { kind: l.kind } }, linkKindLabel(l.kind)),
      h('span.ws-link-title', l.title),
      badge),
    h('button.icon-btn.ws-link-remove', { type: 'button', title: '移除链接', 'aria-label': `移除链接「${l.title}」`, disabled: st.removing === l.id || undefined, onclick: () => removeLink(l) }, icon('x')));
}

async function openLink(l) {
  if (l.kind === 'mr' && mrSource?.open) {
    try {
      if (!pop) return;
      if (mrSource.open(l.url)) { closeWorkspaceDetails(); return; }
    } catch { /* fall through to the plain link */ }
  }
  openSystem(l.url, st?.hostID);
}

async function removeLink(l, force = false) {
  const mine = st;
  if (stale(mine) || mine.removing) return;
  mine.removing = l.id;
  mine.linksVersion++;
  clearConflict(mine);
  paintLinks();
  try {
    const res = await apiFor(mine.hostID).removeWorkspaceLink(mine.wsId, l.id, force ? '*' : mine.revision);
    if (stale(mine)) return;
    if (mine.facts.delete(l.id)) mine.linksVersion++;
    applySaved(mine, res);
    paint();
    (nodes.addToggle.hidden ? pop : nodes.addToggle).focus({ preventScroll: true });
  } catch (e) {
    if (stale(mine)) return;
    const current = conflictSnapshot(e);
    if (current) showConflict(mine, current, () => removeLink(l, true));
    else toastError('移除链接失败：', e);
  } finally {
    if (stale(mine)) return;
    const wasRemoving = mine.removing;
    mine.removing = '';
    if (wasRemoving && mine.links.some((x) => x.id === wasRemoving)) {
      mine.linksVersion++;
      paintLinks();
    }
  }
}

function toggleAdd() {
  if (!st || st.addingBusy) return;
  st.adding = !st.adding;
  nodes.addError.textContent = '';
  if (st.adding) {
    nodes.addKind.value = st.addKind;
    nodes.addTitle.value = st.addTitle;
    nodes.addUrl.value = st.addUrl;
    paintLinkControls();
    nodes.addTitle.focus();
  } else {
    paintLinkControls();
    (nodes.addToggle.hidden ? pop : nodes.addToggle).focus({ preventScroll: true });
  }
}

async function submitLink(e, force = false) {
  e?.preventDefault();
  const mine = st;
  if (stale(mine) || mine.addingBusy) return;
  mine.addKind = nodes.addKind.value;
  mine.addTitle = nodes.addTitle.value;
  mine.addUrl = nodes.addUrl.value;
  nodes.addError.textContent = '';
  clearConflict(mine);
  const got = cleanLinkDraft({ kind: mine.addKind, title: mine.addTitle, url: mine.addUrl });
  if (got.error) { nodes.addError.textContent = got.error; return; }
  mine.addingBusy = true;
  paintLinkControls();
  try {
    const res = await apiFor(mine.hostID).addWorkspaceLink(mine.wsId, got.link, force ? '*' : mine.revision);
    if (stale(mine)) return;
    applySaved(mine, res);
    mine.adding = false;
    mine.addTitle = ''; mine.addUrl = ''; mine.addKind = LINK_KINDS[0];
    nodes.addTitle.value = ''; nodes.addUrl.value = ''; nodes.addKind.value = mine.addKind;
    paint();
    (nodes.addToggle.hidden ? pop : nodes.addToggle).focus({ preventScroll: true });
  } catch (err) {
    if (stale(mine)) return;
    const current = conflictSnapshot(err);
    if (current) showConflict(mine, current, () => submitLink(null, true));
    else {
      nodes.addError.textContent = err.message || '添加失败';
      toastError('添加链接失败：', err);
    }
  } finally {
    if (stale(mine)) return;
    mine.addingBusy = false;
    paintLinkControls();
  }
}

// Another window changed the workspace: refresh the name and open state only
// while this host is the focused one.
bus.on('workspace-updated', ({ ws } = {}) => {
  if (!pop || !ws || ws.id !== st.wsId || !focusedHost(st.hostID)) return;
  st.name = ws.name || st.name;
  st.ws = ws;
  paint();
});
bus.on('host', () => closeWorkspaceDetails());
