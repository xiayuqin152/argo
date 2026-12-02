import { activeHostID } from './host-client.js';
import { h, icon, bus, basename, cliLabel, soon, asset, ensureStylesheet } from './util.js';
import { apiFor } from './api.js';
import { app } from './state.js';
import { toast, toastError, contextMenu } from './ui.js';
import { allPanes, paneOf, contextTerminals, visiblePane, focusTerminal, newTerminal, openAddMenu } from './terminals.js';
import { contextExists, contextRoots, contextLabel } from './contexts.js';
import { source, sourceForMessage, sourceCurrent } from './vscode.js';
import { onBridge } from './vsbridge.js';
import { CodeContexts, contextReference, matchesCodeSelection, hasRealSelection, MAX_CODE_CONTEXTS, needsCodeText } from './code-context-model.js';
import { codeMention } from './linkage.js';
import { grantPageTo } from './browser-page-grant.js';

const contexts = new CodeContexts();
const updates = new Map(), adopted = new Map(), busy = new Map();
let ensureComposer;
export const setCodeContextComposer = (fn) => { ensureComposer = fn; };
const scopeOf = (p) => ({ ws: p.ws, context: p.ctx, terminal: p.id, run: p.agent.run });
const validPane = (p) => p?.agent && p.ws === app.wsId && contextExists(app.ws, p.ctx) && p.info.alive !== false;
const targetCurrent = (p, scope) => validPane(p) && paneOf(scope.terminal) === p && p.agent.run === scope.run && p.ws === scope.ws && p.ctx === scope.context;
export function codeReferenceTarget() {
  return contextTerminals(app.ui.ctx).map(t => paneOf(t.id)).find(p => validPane(p) && visiblePane(p.key)) || null;
}
export const codeContextFor = (id) => {
  const p = paneOf(id), entry = validPane(p) ? contexts.get(scopeOf(p)) : null;
  return entry && sourceCurrent(entry.source) ? entry : null;
};
// The file the visible editor currently shows (path + selection text), or
// null without an editor/source. Recipes render {file}/{selection} from it.
export function currentEditorRef() {
  const s = source();
  const ref = contexts.editorFor(s);
  return s && ref && sourceCurrent(s) ? ref : null;
}
// The compact text shown in the composer chip and in the last-sent summary.
export function codeContextLabel(entry, cwd) {
  if (entry?.quote) return entry.quote.label;
  const ref = entry?.ref;
  if (!ref) return '';
  const path = codeMention({ path: ref.path, cwd });
  if (entry.mode !== 'selection') return path;
  return path + '#' + ref.startLine + (ref.endLine === ref.startLine ? '' : '-' + ref.endLine);
}
// E-04: a reference whose file lies outside every directory of the target
// Agent's context (the editor shows another context). Returns the source
// context's name, or null when the file is the Agent's own.
export function foreignReference(entry, p) {
  const file = entry?.ref?.path, ws = app.ws;
  if (!file || !p || !ws) return null;
  const roots = contextRoots(ws, p.ctx);
  if (!roots.length || roots.some(r => file === r || file.startsWith(r.endsWith('/') ? r : r + '/'))) return null;
  return { from: contextLabel(ws, entry.source?.context).name || basename(file), to: contextLabel(ws, p.ctx).name || '' };
}

// AG-05: earlier explicit references the Agent's next message also carries.
export const pinnedCodeContexts = (id) => {
  const p = paneOf(id);
  return validPane(p) ? contexts.pinned(scopeOf(p)) : [];
};
export const pastedCodeContext = (id, selection) => {
  const entry = codeContextFor(id);
  return matchesCodeSelection(entry, selection) ? { entry } : null;
};

async function adopt(p, path, source) {
  if (p.agent.engine !== 'claude') return;
  const scope = scopeOf(p), key = JSON.stringify([scope.ws, scope.context, scope.run, source.window]);
  let adoption = adopted.get(key);
  if (!adoption || adoption.path !== path) {
    adoption = { path, promise: apiFor(p.hostID).manualCodeContext(scope.run, scope.ws, scope.context, path, source) };
    adopted.set(key, adoption);
  }
  try { await adoption.promise; }
  catch (e) { if (adopted.get(key) === adoption) adopted.delete(key); throw e; }
}

// A visible source tab binds to the most recently focused visible Agent pane.
// Source and target contexts are independent; a pending reference stays bound.
export async function stageCodeContext(msg, explicit = false) {
  const ws = app.wsId, source = sourceForMessage(msg);
  if (!ws || !source) return;
  const stamp = source, key = JSON.stringify([ws, source.tabID]);
  updates.set(key, stamp);
  if (!msg.path) { contexts.invalidate(ws); renderCodeContexts(); return; }
  ensureStylesheet('code-context', asset('/css/code-context.css'));
  const bound = !explicit && contexts.bound(source, msg);
  const p = bound ? paneOf(bound.terminal) : codeReferenceTarget();
  if (!validPane(p)) { if (!bound) { contexts.invalidate(ws); renderCodeContexts(); } return; }
  const target = scopeOf(p);
  try {
    // Passive file opens/focus changes without a real selection must not
    // adopt or attach anything; only explicit sends and selections do.
    if (explicit || hasRealSelection(msg)) await adopt(p, msg.path, source);
    if (updates.get(key) !== stamp || !targetCurrent(p, target) || app.wsId !== ws || !sourceCurrent(source)) return;
    const entry = contexts.stage(target, msg, explicit, source);
    for (const old of contexts.displaced) keepPin(old);
    // Saving may change dirty without changing the buffer version/signature.
    if (entry) { entry.ref.dirty = msg.dirty === true; ensureComposer?.(entry.terminal); }
    renderCodeContexts();
  } catch (e) {
    if (updates.get(key) === stamp && validPane(p)) toastError('代码上下文：', e, { kind: 'warn' });
  }
}

// keepPin keeps an explicit reference that a newer selection displaced
// (AG-05). Its chip stays in place at once; the reference text is taken
// without the editor's current selection (file snapshot of the same buffer
// version), so moving on to the next selection does not invalidate it.
function keepPin(entry) {
  const pin = contexts.pin(entry);
  if (!pin) { toast(`一条消息最多带 ${MAX_CODE_CONTEXTS} 段代码引用，先发送或删掉一些`, 'warn'); return; }
  pin.ready = freeze(pin).then(({ text, dirty }) => { if (contexts.settle(pin, text)) pin.snapshot = dirty; renderCodeContexts(); }, (e) => {
    if (contexts.unpin(pin)) toastError('没有保留上一段代码引用：', e, { kind: 'warn' });
    renderCodeContexts();
  });
}
// freeze is the reference text of entry from a whole-buffer snapshot of the
// same version: unchanged buffer → the compact @path#range; unsaved buffer →
// plus the uploaded full-buffer snapshot, as prepareCodeContext does.
async function freeze(entry, upload = true) {
  const hostApi = apiFor(activeHostID());
  const p = paneOf(entry.terminal);
  const stale = () => !validPane(p) || p.agent.run !== entry.run || !sourceCurrent(entry.source);
  if (stale()) throw new Error('代码上下文已变化，请重新选择');
  await adopt(p, entry.ref.path, entry.source);
  const r = entry.ref;
  const snapshot = await hostApi.codeContext({ ws: entry.source.ws, context: entry.source.context, window: entry.source.window, folders: entry.source.folders,
    path: r.path, mode: 'file', active: false, version: r.version || 0 });
  if (stale() || (r.version && snapshot.version !== r.version)) throw new Error('代码上下文已变化，请重新选择');
  let snapshotPath;
  if (snapshot.dirty && upload) {
    const form = new FormData();
    form.append('file', new Blob([snapshot.text ?? ''], { type: 'text/plain' }), basename(r.path));
    const [uploaded] = await hostApi.upload(form);
    snapshotPath = uploaded.path;
  }
  const range = entry.mode === 'selection' ? { startLine: r.startLine, endLine: r.endLine } : {};
  // A kept selection's text is the one the editor sent with ⌘L (same buffer
  // version, checked above).
  const code = needsCodeText(p.agent.engine) ? r.text || '' : '';
  return { text: contextReference({ mode: entry.mode, path: r.path, ...range, dirty: snapshot.dirty && upload, language: snapshot.language }, p.info.cwdNow || p.info.cwd, snapshotPath, code), dirty: !!snapshot.dirty };
}
// preparePins checks every pin of a send: kept, its snapshot taken, and —
// unless it carries its own unsaved-buffer snapshot — its file still at the
// same version (an edit moves the line numbers it names). → texts in order.
export async function preparePins(pins) {
  const texts = [];
  for (const pin of pins) {
    await pin.ready;
    if (!contexts.isPinned(pin) || !pin.text) throw new Error('代码上下文已变化，请重新选择');
    if (!pin.snapshot && !pin.quote) await freeze(pin, false);
    texts.push(pin.text);
  }
  return texts;
}
// U158/B-05: a quote (terminal output, web selection, a page) goes into the
// Agent's composer as one more reference chip; the composer opens with the
// keyboard so the user writes the question. → true when it was added.
export function addQuote(termId, quote) {
  const p = paneOf(termId);
  if (!validPane(p)) { toast('引用要放进一个可见的 Agent 输入框', 'warn'); return false; }
  ensureStylesheet('code-context', asset('/css/code-context.css'));
  if (!contexts.addQuote(scopeOf(p), quote)) { toast(`一条消息最多带 ${MAX_CODE_CONTEXTS} 段引用，先发送或删掉一些`, 'warn'); return false; }
  ensureComposer?.(termId);
  renderCodeContexts();
  p.el.querySelector('.dq-input')?.focus();
  return true;
}
// The other Agents a quote may go to instead: managed, alive panes of this
// workspace and context.
const quoteTargets = (p) => contextTerminals(app.ui.ctx).map((t) => paneOf(t.id)).filter((x) => validPane(x) && x !== p);
// AG-12: any pending reference — a code reference or a quote — can go to
// another Agent of the context instead. A code reference that becomes a pin
// there is re-taken against that Agent's directory (its @path is relative).
function moveReference(entry, to) {
  const moved = contexts.move(entry, scopeOf(to));
  if (!moved) { toast(`没有改发：引用已经变了，或「${to.label()}」已带 ${MAX_CODE_CONTEXTS} 段引用`, 'warn'); return; }
  // A web quote moved to another Agent hands it the page too (AG-12).
  if (moved.quote) grantPageTo(to, moved.quote.tab, moved.quote.ws);
  if (moved.pinned && !moved.quote) {
    moved.text = null;
    moved.snapshot = false;
    moved.ready = freeze(moved).then(({ text, dirty }) => { if (contexts.settle(moved, text)) moved.snapshot = dirty; renderCodeContexts(); }, (e) => {
      if (contexts.unpin(moved)) toastError('没有改发这段代码引用：', e, { kind: 'warn' });
      renderCodeContexts();
    });
  }
  ensureComposer?.(to.id);
  renderCodeContexts();
}
export function finishPins(pins, ok) {
  if (!ok || !pins?.length) return;
  for (const pin of pins) contexts.unpin(pin);
  renderCodeContexts();
}

export function resetCodeContexts() {
  contexts.invalidate(); updates.clear(); adopted.clear();
  renderCodeContexts();
}

export async function prepareCodeContext(id, entry = codeContextFor(id)) {
  if (!entry) return null;
  const p = paneOf(id);
  const hostApi = apiFor(p.hostID); // the pane's own host for every request below
  const current = () => targetCurrent(p, entry) && contexts.current(entry) && sourceCurrent(entry.source);
  if (!current()) throw new Error('代码上下文已变化，请重新选择');
  if (busy.has(id)) throw new Error('代码上下文正在引用');
  busy.set(id, entry); renderCodeContexts();
  try {
    await adopt(p, entry.ref.path, entry.source);
    if (!current()) throw new Error('代码上下文已变化，请重新选择');
    const r = entry.ref;
    const request = { ws: entry.source.ws, context: entry.source.context, window: entry.source.window, folders: entry.source.folders, path: r.path, mode: entry.mode, active: entry.active,
      version: r.version || 0, startLine: r.startLine, endLine: r.endLine, selectionEndLine: r.selectionEndLine,
      startCharacter: r.startCharacter || 0, endCharacter: r.endCharacter || 0 };
    const snapshot = await hostApi.codeContext(request);
    if (!current()) throw new Error('代码上下文已变化，请重新选择');
    let snapshotPath;
    if (snapshot.dirty) {
      const full = entry.mode === 'file' ? snapshot : await hostApi.codeContext({ ...request, mode: 'file' });
      if (!current() || !full.dirty || full.version !== snapshot.version) throw new Error('代码上下文已变化，请重新选择');
      const form = new FormData();
      form.append('file', new Blob([full.text], { type: 'text/plain' }), basename(r.path));
      const [uploaded] = await hostApi.upload(form);
      if (!current()) throw new Error('代码上下文已变化，请重新选择');
      snapshotPath = uploaded.path;
    }
    const cwd = p.info.cwdNow || p.info.cwd;
    return { entry, text: contextReference(snapshot, cwd, snapshotPath, needsCodeText(p.agent.engine) ? snapshot.text : ''), snapshot, snapshotPath };
  } catch (e) {
    busy.delete(id); renderCodeContexts();
    throw e;
  }
}

export function finishCodeContext(prepared, ok) {
  if (!prepared) return;
  const { entry } = prepared;
  if (ok) contexts.clear(entry);
  if (busy.get(entry.terminal) === entry) busy.delete(entry.terminal);
  renderCodeContexts();
}

function makeChip(p, pin = null) {
  const path = h('span.ac-path'), range = h('span.ac-range');
  const name = h('span.ac-name', path, range);
  const dirty = h('span.ac-dirty', { title: '编辑器有未保存的更改', 'aria-label': '未保存更改', hidden: true }, '*');
  const clear = h('button.icon-btn.ac-clear', { type: 'button', title: '清除此引用，保留问题草稿', 'aria-label': '清除待附加代码上下文', onclick: () => {
    if (pin) contexts.unpin(pin); else contexts.clear(codeContextFor(p.id));
    renderCodeContexts();
  } }, icon('x'));
  // AG-12: with more than one Agent in the context the chip says whom it goes
  // to; clicking that moves it (the composer's own placeholder is hidden
  // once the user types).
  const to = h('button.ac-to', { type: 'button', hidden: true, title: '改发给别的 Agent', 'aria-haspopup': 'menu',
    onclick: (e) => {
      const entry = pin || codeContextFor(p.id);
      const others = quoteTargets(p);
      if (!entry || !others.length) return;
      const r = e.currentTarget.getBoundingClientRect();
      contextMenu(r.left, r.bottom, others.map((o) => ({ label: `${cliLabel(o.agent.profile)} · ${o.label()}`, icon: 'agents', onClick: () => moveReference(entry, o) })), { label: '改发给', anchor: e.currentTarget });
    } });
  const el = h('div.ac-chip' + (pin ? '.ac-pin' : '') + (pin?.quote ? '.ac-quote' : ''), { role: 'group', 'aria-label': '待附加代码上下文', dataset: pin ? { pin: pin.key } : {}, onmousedown: (e) => e.stopPropagation(), onkeydown: (e) => e.stopPropagation() }, to, name, dirty, clear);
  el.view = { name, path, range, dirty, clear, to };
  return el;
}
function paintChip(chip, p, entry, busy) {
  const { name, path, range, dirty, to } = chip.view;
  const target = `${cliLabel(p.agent.profile)} Agent · ${p.label()}`;
  const several = quoteTargets(p).length > 0;
  if (to.hidden !== !several) to.hidden = !several;
  if (several) {
    const short = p.label().length > 8 ? p.label().slice(0, 7) + '…' : p.label();
    if (to.textContent !== '→ ' + short) to.textContent = '→ ' + short;
    to.title = `发给 ${target}；点击改发给别的 Agent`;
  }
  if (entry.quote) {
    // Folded: the chip names it; hovering shows the first lines; the full
    // text goes out with the message.
    path.textContent = entry.quote.label;
    range.textContent = '';
    name.title = `${entry.quote.title}\n\n→ ${target}`;
    dirty.hidden = true;
    chip.setAttribute('aria-busy', 'false');
    chip.setAttribute('aria-label', `随问题发送，${entry.quote.label}，发给 ${target}`);
    return;
  }
  const description = `${target}\n${entry.ref.path}`;
  path.textContent = codeMention({ path: entry.ref.path, cwd: p.info.cwdNow || p.info.cwd });
  range.textContent = entry.mode === 'selection' ? '#' + entry.ref.startLine + (entry.ref.endLine === entry.ref.startLine ? '' : '-' + entry.ref.endLine) : '';
  name.title = name.textContent + '\n' + description;
  name.setAttribute('aria-label', name.textContent + '\n' + description);
  dirty.hidden = entry.ref.dirty !== true;
  chip.setAttribute('aria-busy', String(busy));
  chip.setAttribute('aria-label', `随问题发送，${name.textContent}，${description}`);
}
// The pin chips go before the live one, in the order they were added; a chip
// node is reused while its pin stays, so nothing repaints on a keystroke.
function renderPins(p, box) {
  const pins = pinnedCodeContexts(p.id);
  const have = new Map([...box.querySelectorAll(':scope > .ac-pin')].map((c) => [c.dataset.pin, c]));
  let changed = false, at = box.firstChild;
  for (const pin of pins) {
    let chip = have.get(pin.key);
    have.delete(pin.key);
    if (!chip) { chip = makeChip(p, pin); changed = true; }
    paintChip(chip, p, pin, pin.text == null);
    if (chip !== at) { box.insertBefore(chip, at); changed = true; } else at = at.nextSibling;
  }
  for (const chip of have.values()) { chip.remove(); changed = true; }
  return changed;
}

export function renderCodeContexts() {
  for (const [key, entry] of contexts.entries) {
    const p = paneOf(entry.terminal);
    if (!p?.agent || p.agent.run !== entry.run || p.ws !== entry.ws || p.ctx !== entry.context || p.info.alive === false) contexts.entries.delete(key);
  }
  for (const [key, list] of contexts.pins) {
    const p = paneOf(list[0]?.terminal);
    if (!p?.agent || p.agent.run !== list[0].run || p.ws !== list[0].ws || p.ctx !== list[0].context || p.info.alive === false) contexts.pins.delete(key);
  }
  if (contexts.entries.size || contexts.pins.size) ensureStylesheet('code-context', asset('/css/code-context.css'));
  for (const p of allPanes()) {
    if (p.kind !== 'terminal') continue;
    const entry = codeContextFor(p.id);
    const box = p.el.querySelector('.dq-box-main');
    // A chip is part of the composer's own border. With the composer closed
    // there is no chip row at all; reopening it brings the staged references
    // back from memory.
    if (!box) { for (const c of p.el.querySelectorAll('.ac-chip')) c.remove(); continue; }
    const pinsChanged = renderPins(p, box);
    let chip = box.querySelector(':scope > .ac-chip:not(.ac-pin)');
    if (!entry) { if (chip) chip.remove(); if (chip || pinsChanged) p.refit?.(); continue; }
    const fresh = !chip;
    if (!chip) chip = makeChip(p);
    paintChip(chip, p, entry, busy.has(p.id));
    // The live chip sits after the pins, right before the input.
    const input = box.querySelector(':scope > .dq-input');
    if (chip.nextSibling !== input) box.insertBefore(chip, input);
    if (fresh || pinsChanged) p.refit?.();
  }
}

bus.on('workspace', resetCodeContexts);
bus.on('context', renderCodeContexts);
bus.on('editor-source', () => { contexts.invalidate(); updates.clear(); renderCodeContexts(); });
bus.on('vscode-windows', () => {
  for (const [key, source] of updates) {
    if (!sourceCurrent(source)) { updates.delete(key); contexts.invalidate(source.ws); }
  }
  for (const entry of [...contexts.entries.values()]) if (!sourceCurrent(entry.source)) contexts.invalidate(entry.ws);
  renderCodeContexts();
});
bus.on('terminals-changed', soon(renderCodeContexts));

// FT12-01: 「在终端里查看产生它的命令」 from the shown editor: focus that
// terminal of this workspace and select its command block.
onBridge('showCommand', (m) => {
  if (!sourceForMessage(m) || typeof m.terminal !== 'string' || !Number.isInteger(m.seq)) return;
  const p = paneOf(m.terminal);
  if (!p || p.ws !== app.wsId) { toast('那条命令所在的终端已经不在了', 'warn'); return; }
  focusTerminal(m.terminal);
  requestAnimationFrame(() => { if (!p.blocks?.reveal(m.seq)) toast('那条命令已不在终端的回滚范围里', 'warn'); });
});

// FT12-03: 「在 Argo 终端打开此目录」/「在此目录新建 Agent…」 from the shown
// editor's explorer or tab menu. The directory must be in the terminal's
// current context; otherwise say which context to switch to.
onBridge('openHere', (m) => {
  if (!sourceForMessage(m) || typeof m.path !== 'string') return;
  const ctx = app.ui.ctx, roots = contextRoots(app.ws, ctx);
  if (!roots.some((r) => m.path === r || m.path.startsWith(r.endsWith('/') ? r : r + '/'))) {
    toast(`${m.path} 不在当前上下文「${contextLabel(app.ws, ctx).name}」的目录里；先切到它所在的上下文`, 'warn');
    return;
  }
  if (!m.agent) { newTerminal(m.path); return; }
  const r = document.querySelector('#code')?.getBoundingClientRect() || { left: innerWidth / 2, top: 60 };
  openAddMenu({ getBoundingClientRect: () => ({ left: r.left + 24, bottom: r.top + 48 }) }, { agentsOnly: true, cwd: m.path });
});
