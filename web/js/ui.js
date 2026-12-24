// Overlays: modal dialogs (focus trap, Esc), confirm/prompt, context menus,
// toasts and the folder picker that walks /api/browse.
import { h, icon, $$, bus, modKey, asset } from './util.js';
import { api, apiFor, failureDetails } from './api.js';
import { activeHostID } from './host-client.js';
import { whenText } from './time-text.js';
import { createToastLog } from './toast-log.js';
import { createImeGuard, bindImeGuard } from './ime.js';
import { focusableElements, captureFocusTarget, restoreFocus } from './focus.js';
import { errorView, showError } from './error-detail.js';
import { copyText } from './error-model.js';
import { isDiskCode } from './disk-banner-model.js';
import { trackFields, drafted, keepDraft, dropDraft } from './draft.js';
import { inNativeShell, shellHas, post, SHELL_CAP } from './bridge.js';
import { shortcutOf } from './commands.js';

const stack = []; // open dialogs, top last; only the top one handles keys
export const dialogOpen = () => stack.length > 0;
// Modal-like surfaces (including the palette) share ordering, cancellation
// and shortcut ownership with modal(), while keeping their own local keys.
export function registerDialog(dialog) {
  if (typeof closeMenu === 'function' && typeof menuOpen === 'function' && menuOpen()) closeMenu('replace');
  stack.push(dialog);
  if (typeof bus !== 'undefined') bus?.emit?.('overlay-open');
  return {
    isTop: () => stack[stack.length - 1] === dialog,
    remove: () => { const i = stack.indexOf(dialog); if (i >= 0) stack.splice(i, 1); },
  };
}
export function consumeDialogShortcut(id, event) {
  if (menuOpen()) {
    if (id === 'closeTab') closeMenu('escape');
    return true;
  }
  const top = stack[stack.length - 1];
  if (!top) return false;
  top.onShortcut?.(id, event);
  return true;
}
// Cancels every open dialog (each resolves null). The page does this when the
// focus moves to another host: a dialog built from one host's data must not
// submit it to the next.
export function closeDialogs() { for (const d of [...stack].reverse()) d.close(null); }

// modal({title, body, buttons:[{label, value, primary, danger, onClick}], center,
//        init, labelId, draftKey, onLate, onDispose, navigationIntent,
//        focusScope, canRestoreFocus}) → Promise(value|null)
// navigationIntent belongs only to this dialog and its nested discard confirmation.
// focusScope groups a caller's dialogs; canRestoreFocus keeps their opener
// restoration within the caller's continuous keyboard ownership.
//
// FT54-01: once the user has changed a field (draft.js), a backdrop press no
// longer closes the dialog (it shakes), and Esc / × ask 「放弃已填的内容？」.
// With a draftKey the changed fields of a dialog closed without submitting are
// kept in page memory, and the next dialog of that kind offers 「恢复上次没提交的内容」.
//
// FT54-03: while a button's onClick promise runs the dialog is submitting:
// Esc, the backdrop and the other buttons neither close it nor start another
// action. × becomes 「后台继续」. That closes the dialog (the caller's promise
// gets null) without cancelling anything; when onClick finishes,
// onLate(result, {background})
// gets what the promise would have (without onLate a toast says it finished).
// background is true when nothing was shown at that moment (FT135-01: the
// caller then must not move the user, the user is elsewhere); false when the
// dialog had been brought back from a failure toast and finished on screen. onClick
// returning false (an error, or a choice the dialog asks for) toasts the
// dialog's [role=alert] text with 「打开」, which brings the same dialog back.
// onDispose(value) runs once on final close/completion, not on background hide.
// Explicit ctl.close also expires a hidden dialog and its old reopen actions.
const BUSY_LABEL_MS = 400; // a quick save never swaps × for 「后台继续」 (no flash)
// FT134-02: what still runs after 「后台继续」, for the status bar (bus
// 'background'): {title, since}. Gone when it finishes or fails. A caller
// may name it better than the dialog title by setting ctl.what in onClick.
const bgJobs = new Set();
export const backgroundJobs = () => [...bgJobs];
export function modal({ title, body, buttons = [], center = false, init, labelId, draftKey, onLate, onDispose, navigationIntent = null, focusScope, canRestoreFocus } = {}) {
  return new Promise((resolve) => {
    const menuCarried = typeof menuOpen === 'function' && menuOpen() && menuEl?.contains?.(document.activeElement) ? menuEl._origin : null;
    if (typeof closeMenu === 'function' && typeof menuOpen === 'function' && menuOpen()) closeMenu('replace');
    const prev = menuCarried ? menuCarried.prev : document.activeElement;
    const prevTarget = menuCarried ? menuCarried.prevTarget : captureFocusTarget(prev);
    const tid = labelId || 'dlg-' + Math.random().toString(36).slice(2);
    const foot = h('footer');
    const closeBtn = h('button.icon-btn.dlg-close', { type: 'button', 'aria-label': '关闭', title: '关闭 (Esc)', onclick: () => request('close') }, icon('x'));
    const heading = h('h2', { id: tid }, title);
    const bodyEl = h('div.body', body);
    const box = h('div.dialog', { role: 'dialog', 'aria-modal': 'true', 'aria-labelledby': tid },
      h('header', heading, closeBtn), bodyEl, foot);
    const back = h('div.backdrop' + (center ? '.center' : ''), { 'data-native-overlay': true, onmousedown: (e) => { if (e.target === back) request('backdrop'); } }, box);
    // Only this exact surface may keep the owning operation's navigation intent.
    back.navigationIntent = navigationIntent;
    // ctl.background: the user chose 「后台继续」 and the dialog is not shown.
    // A close() while onClick runs hands the outcome to the dialog's own code:
    // its result then gets no onLate and no notice (BG93-02).
    // close(v, {restoreFocus: false}): the caller moves the keyboard itself
    // (FT58-03: a picked directory's terminal), so it does not go back to the opener.
    const ctl = { close: (v, { restoreFocus: back = true } = {}) => { if (pending) handedOff = true; if (!back) keepFocus = true; done(v); dispose(v); }, box, navigationIntent, get background() { return background && !shown; } };
    const originHost = typeof activeHostID === 'function' ? activeHostID() : 'self';
    let shown = false, settled = false, background = false, asking = false, handedOff = false, disposed = false, originRemoved = false;
    let pending = 0, busyTimer = 0, restored = false, keepFocus = false, job = null;
    let fields = null; // trackFields(body), from after init: its fills are the baseline
    const offRemoved = typeof bus?.on === 'function' ? bus.on('hosts-removed', (ids = []) => {
      if (!Array.isArray(ids) || !ids.includes(originHost)) return;
      originRemoved = true;
      if (!shown && !pending) dispose(null);
    }) : null;
    for (const b of buttons) {
      foot.append(h('button.btn' + (b.primary ? '.primary' : '') + (b.danger ? '.danger' : ''), {
        type: 'button', onclick: () => press(b),
      }, b.label));
    }
    async function press(b) {
      if (pending) { shake(); return; }
      if (!b.onClick) { done(b.value); return; }
      const r0 = b.onClick(ctl);
      if (typeof r0?.then !== 'function') { if (r0 !== false) done(r0 === undefined ? b.value : r0); return; }
      submitting(+1);
      let r;
      try { r = await r0; }
      catch (e) { if (background && !shown) failed(e?.message); throw e; }
      finally { submitting(-1); }
      if (handedOff) { handedOff = false; return; }
      if (originRemoved && !shown) { dispose(null); return; }
      if (shown) { if (r !== false) done(r === undefined ? b.value : r); return; }
      if (!background) return; // another button's result closed it meanwhile
      if (r === false) failed();
      else finish(r === undefined ? b.value : r, true);
    }
    function submitting(d) {
      pending += d;
      if (!pending && job) { bgJobs.delete(job); job = null; bus.emit('background'); }
      clearTimeout(busyTimer);
      if (pending) busyTimer = setTimeout(() => busyLabel(true), BUSY_LABEL_MS);
      else busyLabel(false);
    }
    function busyLabel(on) {
      if (closeBtn.classList.contains('dlg-bg') === on) return;
      closeBtn.classList.toggle('dlg-bg', on);
      closeBtn.setAttribute('aria-label', on ? '后台继续：关掉对话框不会取消，完成后会通知你' : '关闭');
      closeBtn.title = on ? '关掉对话框不会取消，完成后会通知你' : '关闭 (Esc)';
      closeBtn.replaceChildren(on ? '后台继续' : icon('x'));
    }
    const titleText = () => heading.textContent;
    function dispose(v) {
      if (disposed) return;
      disposed = true;
      offRemoved?.();
      onDispose?.(v);
    }
    function finish(v, late = false) {
      if (disposed) return;
      if (draftKey && restored) dropDraft(draftKey);
      dispose(v);
      if (onLate) onLate(v, { background: late });
      else toast(`「${titleText()}」已在后台完成`);
    }
    // onClick returned false (or threw) after 「后台继续」: the dialog stayed
    // open for a reason it shows itself (an error, a choice to make, or a
    // keep-open action's new state). Say so and offer it back as it was.
    function failed(msg) {
      if (disposed || originRemoved) { dispose(null); return; }
      const why = msg || $$('.error-text, [role=alert]', box).map((x) => (x.querySelector('.err-summary') || x).textContent.trim()).filter(Boolean).join('；');
      const curHost = typeof activeHostID === 'function' ? activeHostID() : originHost;
      if (curHost !== originHost) {
        dispose(null);
        if (why) toast(`「${titleText()}」没有完成：${why}`, 'err');
        else toast(`「${titleText()}」已在后台处理完，请切回原主机重新操作`, 'warn');
        return;
      }
      if (draftKey && why) keepDraft(draftKey, fields?.changes() || []);
      const reopen = { label: '打开', run: () => {
        if (shown || disposed || originRemoved) return;
        if ((typeof activeHostID === 'function' ? activeHostID() : originHost) !== originHost) {
          toast('请先切回打开该窗口的主机再重新打开', 'warn');
          return;
        }
        show();
        ($$('[aria-invalid="true"], input, select, textarea', box)[0] || closeBtn).focus();
      } };
      if (why) toast(`「${titleText()}」没有完成：${why}`, 'err', { action: reopen });
      else toast(`「${titleText()}」已在后台处理完`, '', { action: reopen });
    }
    // how: 'close' (× or Esc), 'backdrop'
    async function request(how) {
      if (!shown || asking) return;
      if (pending) {
        if (how === 'close') {
          background = true;
          job = { title: ctl.what || titleText(), since: Date.now() };
          bgJobs.add(job);
          bus.emit('background');
          done(null);
        } else shake();
        return;
      }
      if (!fields?.dirty()) { done(null); return; }
      if (how === 'backdrop') { shake(); return; }
      asking = true;
      const drop = await confirmDialog('放弃已填的内容？', draftKey ? '关掉后，下次打开这个对话框时可以恢复。' : '关掉后填写的内容不会保留。', { ok: '放弃', cancel: '继续编辑', danger: true, navigationIntent: ctl.navigationIntent, focusScope, canRestoreFocus });
      asking = false;
      if (drop) done(null);
    }
    function shake() {
      box.classList.remove('shake');
      void box.offsetWidth; // restart the animation on a repeated press
      box.classList.add('shake');
    }
    box.addEventListener('animationend', () => box.classList.remove('shake'));
    // A dialog's shared key handler runs before the focused input: an IME
    // candidate Enter or Escape must not submit or close the dialog.
    const ime = createImeGuard();
    let unbindIme = () => {};
    function done(v) {
      if (!shown) return;
      if (draftKey && !background) {
        if (v == null || v === false) keepDraft(draftKey, fields?.changes() || []);
        else if (restored) dropDraft(draftKey);
      }
      shown = false;
      registration.remove();
      focusScope?.delete(box);
      back.remove();
      document.removeEventListener('keydown', onKey, true);
      unbindIme();
      if (!keepFocus && (!canRestoreFocus || canRestoreFocus(prev))) restoreFocus(prev, prevTarget);
      // Reopened from a failure toast: the caller's promise is long settled.
      if (settled) { if (v != null && v !== false) finish(v); else if (!background) dispose(v); return; }
      settled = true;
      resolve(v);
      if (!background) dispose(v);
    }
    function onKey(e) {
      if (!registration.isTop()) return;
      // Keep IME-owned keys away from local input handlers too. A native
      // confirm can lack isComposing while this dialog still tracks it.
      if (ime.ownsKeyDown(e)) { e.stopPropagation(); return; }
      // A directory's context menu sits above its picker dialog. Let that
      // menu own Escape/arrows/Tab before the dialog handles its own keys.
      if (menuOpen()) return;
      if (e.key === 'Escape') {
        if (!pending && box.contains(e.target) && e.target?.dataset?.localEscape) return;
        e.preventDefault(); e.stopPropagation();
        if (pending) shake(); else request('close');
        return;
      }
      if (e.key === 'Tab') {
        const items = focusableElements(box);
        if (!items.length) { e.preventDefault(); return; }
        const i = items.indexOf(document.activeElement);
        if (i < 0) { e.preventDefault(); (e.shiftKey ? items[items.length - 1] : items[0]).focus(); }
        else if (e.shiftKey && i === 0) { e.preventDefault(); items[items.length - 1].focus(); }
        else if (!e.shiftKey && i === items.length - 1) { e.preventDefault(); items[0].focus(); }
      }
      if (e.key === 'Enter' && e.target.tagName === 'INPUT' && e.target.type !== 'checkbox' && !e.target.dataset.localEnter) {
        const primary = $$('.btn.primary', foot)[0];
        if (primary) { e.preventDefault(); primary.click(); }
      }
    }
    let registration;
    function show() {
      shown = true;
      background = false;
      focusScope?.add(box);
      registration = registerDialog(ctl);
      document.getElementById('overlays').append(back);
      document.addEventListener('keydown', onKey, true);
      unbindIme = bindImeGuard(box, ime);
    }
    show();
    init?.(ctl);
    fields = trackFields(bodyEl);
    ctl.restore = (changes) => fields.restore(changes);
    const last = draftKey && drafted(draftKey);
    if (last) {
      const bar = h('div.draft-restore', h('button.btn.sm', { type: 'button', onclick: () => {
        restored = true;
        const { first, missing } = fields.restore(last);
        // A change whose row is gone (deleted, or added last time) is dropped, and said so.
        if (missing) bar.replaceChildren(h('span.hint', { role: 'status' }, `${missing} 项改动对应的行已不存在，没有恢复`));
        else bar.remove();
        first?.focus();
      } }, icon('back'), '恢复上次没提交的内容'));
      bodyEl.prepend(bar);
    }
    // FT61-03: a message dialog's text is its accessible description, so a
    // screen reader reads it with the title (a form is read field by field).
    // A danger choice without a primary button starts on its safe button
    // (「取消」, like an NSAlert): Enter there never runs the danger action.
    // Otherwise the body's first control (WOW-02: a range, a tab, a cell),
    // never the header × that only comes first in the DOM.
    const items = focusableElements(box);
    const inputs = items.filter((x) => x.matches('input, select, textarea'));
    if (!inputs.length) { bodyEl.id = tid + '-desc'; box.setAttribute('aria-describedby', bodyEl.id); }
    const footerItems = items.filter((x) => foot.contains(x));
    const safe = $$('.btn.danger', foot).length ? footerItems.find((x) => x.matches('.btn:not(.danger)')) : null;
    const first = inputs[0] || footerItems.find((x) => x.matches('.btn.primary')) || safe || items.find((x) => bodyEl.contains(x)) || footerItems[0] || closeBtn;
    first?.focus();
  });
}

export function confirmDialog(title, message, { ok = '确定', cancel = '取消', danger = false, navigationIntent = null, focusScope, canRestoreFocus } = {}) {
  return modal({ title, center: true, body: h('p', message), navigationIntent, focusScope, canRestoreFocus, buttons: [{ label: cancel, value: false }, { label: ok, value: true, primary: !danger, danger }] }).then((v) => v === true);
}

// suggest: { label, value } adds a button under the field that fills it in;
// the user still confirms.
// check: {label, title} adds a box under the field (off by default); the
// dialog then answers {value, checked} instead of the value.
export function promptDialog(title, { value = '', placeholder = '', label = '', code = false, validate, maxLength, suggest, check } = {}) {
  const input = h('input.text' + (code ? '.code' : ''), { value, placeholder, ...(maxLength == null ? {} : { maxlength: maxLength }), 'aria-label': label || title, spellcheck: 'false' });
  const err = h('div.error-text', { role: 'alert' });
  const box = check ? h('input', { type: 'checkbox' }) : null;
  const fill = suggest?.value ? h('button.btn.sm.prompt-suggest', { type: 'button', title: suggest.value,
    onclick: () => { input.value = suggest.value; err.textContent = ''; input.focus(); } }, suggest.label) : null;
  return modal({
    title, center: true,
    body: h('div', label ? h('div.form-row', h('label', label), input) : input, fill, box ? h('label.dq-check.prompt-check', { title: check.title || '' }, box, check.label) : null, err),
    buttons: [{ label: '取消', value: null }, { label: '确定', primary: true, onClick: () => {
      const v = input.value.trim();
      const msg = validate?.(v);
      if (msg) { err.textContent = msg; input.focus(); return false; }
      return box ? { value: v, checked: box.checked } : v;
    } }],
    init: () => { setTimeout(() => { input.select(); }, 0); },
  });
}

// ---------- context menu ----------
let menuEl = null;
const NO_RESTORE_MENU_REASONS = new Set(['blur', 'outside', 'replace', 'programmatic']);
export const menuOpen = () => {
  if (menuEl && menuEl.isConnected === false) menuEl = null;
  return !!menuEl;
};
export function closeMenu(reason = 'programmatic') { if (menuEl) { const m = menuEl; menuEl = null; m._cleanup?.(); m._restore?.(reason); m.remove(); } }
// items: [{label, id, icon, logo, key, sub, warn, mark, onClick, disabled, danger, checked, keep} | '-' | {header}]
// `warn` paints `sub` in the warning color (FT21-01); `mark` is a node after
// the label (IA-06 「新」).
// `checked` (true/false) renders a radio item, or a check box with `checkbox`;
// `keep` leaves the menu open after onClick.
//
// The returned element has `_setItems(next)`: it updates an open menu in place.
// A button with the same label is reused (its DOM node, and therefore focus and
// hover, survive); only changed rows are re-filled and genuinely new rows are
// inserted. This is what lets the ＋ menu receive its background refresh
// without resetting the keyboard selection (F4).
// A row's identity across updates: its id when two rows may read the same
// (two Agents with one name), else its label.
const itemKey = (it) => String(it.id ?? it.label);
function menuSlotSig(slot) {
  if (!slot) return '';
  if (typeof slot !== 'object') return null;
  const cls = typeof slot.className === 'string'
    ? slot.className
    : (typeof slot.getAttribute === 'function' ? slot.getAttribute('class') : null) || slot.className?.baseVal || '';
  const sig = slot._childrenSignature;
  if (typeof sig === 'string' && (sig.startsWith('icon:') || sig.startsWith('brand:'))) {
    return sig + '\0' + cls;
  }
  if (slot.tagName === 'IMG' && (!slot.childNodes || slot.childNodes.length === 0)) {
    const src = typeof slot.getAttribute === 'function' ? slot.getAttribute('src') : slot.src;
    return 'img:' + (src || '') + '\0' + cls;
  }
  return null;
}
function sameMenuSig(a, b) {
  if (!a || !b || a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] === null || b[i] === null || a[i] !== b[i]) return false;
  }
  return true;
}

function fillMenuItem(node, it) {
  if (it === '-') return false;
  if (it.header) {
    const text = String(it.header);
    const sig = ['h', text, !!it.url, it.title || ''];
    if (sameMenuSig(node._menuSig, sig)) return false;
    node.className = 'mh' + (it.url ? ' url' : '');
    node.title = it.title || '';
    node.textContent = text;
    node._menuSig = sig;
    return true;
  }
  // Always refresh handlers first so closure-only changes take effect even when
  // the row's visual signature is unchanged (quickcommands-menu-refresh.vm.mjs).
  node.onclick = () => { if (it.disabled) return; if (!it.keep) closeMenu('action'); it.onClick?.(); };
  node._onDelete = it.onDelete || null;
  const radio = it.checked !== undefined;
  const label = String(it.label);
  const key = itemKey(it);
  const subSig = typeof it.sub === 'object' && it.sub !== null ? null : (it.sub ? String(it.sub) : '');
  const sig = [
    'b', label, key, !!it.danger, radio, !!it.checkbox, radio ? !!it.checked : false,
    !!it.disabled, it.title || '', it.icon || '',
    menuSlotSig(it.logo), menuSlotSig(it.mark),
    it.key ? String(it.key) : '', subSig, !!it.warn,
  ];
  if (sameMenuSig(node._menuSig, sig)) return false;
  node.className = it.danger ? 'danger' : '';
  node.setAttribute('role', radio ? (it.checkbox ? 'menuitemcheckbox' : 'menuitemradio') : 'menuitem');
  if (it.disabled) node.setAttribute('aria-disabled', 'true'); else node.removeAttribute('aria-disabled');
  if (radio) node.setAttribute('aria-checked', String(!!it.checked)); else node.removeAttribute('aria-checked');
  node.title = it.title || '';
  node.dataset.itemLabel = label;
  node.dataset.itemKey = key;
  // replaceChildren, unlike the h() helper, turns null into the text "null":
  // filter absent slots out.
  node.replaceChildren(...[
    radio ? (it.checked ? icon('check', 'check') : h('span.check')) : null,
    it.logo || (it.icon ? icon(it.icon) : radio ? null : h('span', { style: { width: '16px', flex: 'none' } })),
    h('span.lbl', it.label),
    it.mark || null,
    // .sub is ellipsized at 45% of the row: its own hover shows all of it.
    it.key ? h('span.k', it.key) : it.sub ? h('span.sub' + (it.warn ? '.warn' : ''), { title: String(it.sub) }, it.sub) : null,
  ].filter((child) => child != null));
  node._menuSig = sig;
  return true;
}

function menuChoices({ label, options, value, onSelect }) {
  const group = h('div.menu-choices', { role: 'group', 'aria-label': label }, h('span', label));
  const buttons = options.map(([key, text, title]) => {
    const button = h('button', { type: 'button', role: 'menuitemradio', tabindex: '-1', title,
      'aria-checked': String(key === value), 'aria-label': label + ' ' + text, onclick: () => {
        if (button.getAttribute('aria-checked') === 'true') return;
        for (const other of buttons) other.setAttribute('aria-checked', String(other === button));
        onSelect(key);
      } }, text);
    return button;
  });
  group.append(...buttons);
  group.addEventListener('keydown', e => {
    if (e.key !== 'ArrowLeft' && e.key !== 'ArrowRight') return;
    e.preventDefault();
    e.stopPropagation();
    const direction = e.key === 'ArrowLeft' ? -1 : 1;
    buttons[(buttons.indexOf(e.target) + direction + buttons.length) % buttons.length].focus();
  });
  return group;
}

function makeMenuItem(it) {
  if (it.options) return menuChoices(it);
  if (it === '-') return h('hr', { role: 'separator' });
  if (it.header) { const n = h('div'); fillMenuItem(n, it); return n; }
  const b = h('button', { type: 'button', tabindex: '-1' });
  fillMenuItem(b, it);
  return b;
}

export function contextMenu(x, y, items, { wide = false, anchor = null, label = '菜单', focusIndex = 0 } = {}) {
  const carried = menuEl?.contains(document.activeElement) ? menuEl._origin : null;
  closeMenu('replace');
  if (typeof bus !== 'undefined') bus?.emit?.('overlay-open');
  const prev = carried ? carried.prev : document.activeElement;
  const prevTarget = carried ? carried.prevTarget : captureFocusTarget(prev);
  const el = h('div.menu' + (wide ? '.wide' : ''), { 'data-native-overlay': true, role: 'menu', 'aria-label': label });
  for (const it of items) el.append(makeMenuItem(it));
  const enabledButtons = () => $$('[role^="menuitem"]:not([aria-disabled])', el);
  el._setItems = (next) => {
    const hadFocus = el.contains(document.activeElement);
    const focusLabel = hadFocus ? (document.activeElement?.dataset?.itemKey || null) : null;
    const old = [...el.children];
    const buckets = new Map();
    for (const n of old) {
      const k = n.tagName === 'HR' ? '-'
        : n.classList?.contains('mh') ? 'h\0' + n.textContent
          : n.tagName === 'BUTTON' && n.dataset?.itemKey !== undefined ? 'b\0' + n.dataset.itemKey
            : null;
      if (k === null) continue;
      let q = buckets.get(k);
      if (!q) { q = []; buckets.set(k, q); }
      q.push(n);
    }
    const heads = new Map();
    const used = new Set();
    const final = [];
    let changed = false;
    for (const it of next) {
      const k = it === '-' ? '-' : it.header ? 'h\0' + String(it.header) : 'b\0' + itemKey(it);
      const q = buckets.get(k);
      const idx = heads.get(k) || 0;
      let node = q && idx < q.length ? q[idx] : null;
      if (node) {
        heads.set(k, idx + 1);
        used.add(node);
        if (fillMenuItem(node, it)) changed = true;
      } else {
        node = makeMenuItem(it);
        changed = true;
      }
      final.push(node);
    }
    for (const n of old) if (!used.has(n) && n.parentNode === el) { n.remove(); changed = true; }
    for (let i = 0; i < final.length; i++) {
      if (el.children[i] !== final[i]) { el.insertBefore(final[i], el.children[i] || null); changed = true; }
    }
    // New rows may make the menu taller than the space below its anchor; keep
    // every row on screen without touching focus.
    if (changed) {
      const box = el.getBoundingClientRect();
      if (box.bottom > innerHeight - 6) el.style.top = Math.max(4, innerHeight - box.height - 6) + 'px';
    }
    if (!hadFocus) return;
    const active = document.activeElement;
    if (active && active !== el && el.contains(active)) return; // same node still focused
    const byLabel = focusLabel ? enabledButtons().find((b) => b.dataset.itemKey === focusLabel) : null;
    (byLabel || enabledButtons()[0])?.focus({ preventScroll: true });
  };
  el._origin = { prev, prevTarget };
  el._restore = (reason) => {
    anchor?.setAttribute('aria-expanded', 'false');
    if (!reason || NO_RESTORE_MENU_REASONS.has(reason)) return;
    restoreFocus(prev, prevTarget);
  };
  anchor?.setAttribute('aria-expanded', 'true');
  document.getElementById('overlays').append(el);
  const r = el.getBoundingClientRect();
  el.style.left = Math.max(4, Math.min(x, innerWidth - r.width - 6)) + 'px';
  el.style.top = Math.max(4, Math.min(y, innerHeight - r.height - 6)) + 'px';
  menuEl = el;
  el.tabIndex = -1;
  // Clicking the non-interactive URL header or separator must not blur focus
  // out of the menu (which would break Escape, arrows, and modal focus traps).
  el.addEventListener('mousedown', (e) => {
    if (!e.target?.closest?.('[role^="menuitem"]:not([aria-disabled])')) e.preventDefault();
  });
  const enabled = enabledButtons();
  const firstItem = enabled[Math.min(focusIndex, enabled.length - 1)];
  // A text-only menu (status-bar details) takes the focus itself, so Esc closes it and returns the keyboard.
  if (firstItem) (firstItem.closest?.('.menu-choices')?.querySelector('[aria-checked="true"]') || firstItem).focus();
  else el.focus();
  const onMenuKeyDown = (e) => {
    if (menuEl !== el || !el.isConnected || e.isComposing) return;
    const active = document.activeElement;
    const inMenu = (active && el.contains(active)) || (e.target && el.contains(e.target));
    if (!inMenu) {
      const lost = !active || active === document.body || active === document.documentElement;
      if (!lost) return;
      for (let sib = el.nextElementSibling; sib; sib = sib.nextElementSibling) {
        if (sib.matches?.('.backdrop, .menu, .tbs, .ports-pop, .ws-details-pop, [role="dialog"]')) return;
      }
    }
    const btns = enabledButtons();
    const i = btns.indexOf(active);
    if (e.key === 'ArrowDown') {
      e.preventDefault();
      if (btns.length) btns[(i + 1) % btns.length]?.focus();
    } else if (e.key === 'ArrowUp') {
      e.preventDefault();
      if (btns.length) btns[i <= 0 ? btns.length - 1 : i - 1]?.focus();
    } else if (e.key === 'Home') {
      e.preventDefault();
      if (btns.length) btns[0]?.focus();
    } else if (e.key === 'End') {
      e.preventDefault();
      if (btns.length) btns[btns.length - 1]?.focus();
    } else if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      e.stopImmediatePropagation?.();
      closeMenu('escape');
    } else if ((e.key === 'Delete' || e.key === 'Backspace') && el.contains(active) && active?._onDelete) {
      e.preventDefault();
      active._onDelete();
    } else if (e.key === 'Tab') {
      e.preventDefault();
    }
  };
  document.addEventListener('keydown', onMenuKeyDown, true);
  el._cleanup = () => document.removeEventListener('keydown', onMenuKeyDown, true);
  return el;
}
document.addEventListener('mousedown', (e) => { if (menuEl && !menuEl.contains(e.target)) closeMenu('outside'); }, true);
window.addEventListener('blur', () => {
  const menu = menuEl;
  if (menu) setTimeout(() => { if (menu === menuEl) closeMenu('blur'); }, 0);
});

// ---------- toasts ----------
// toast(msg, kind, ms) or toast(msg, kind, { ms, action: { label, run }, focus, open }).
// - Plain notices: text only, gone after 3.5 s.
// - Errors and warnings (FT73-01) carry 复制 (whole text) and ×, fold after
//   two lines behind 展开, and the text can be selected.
// - An action toast (FT46-05) has one button (Tab reaches it; the live
//   region reads the text and the button name) and stays 10 s by default;
//   action may also be a list, one button each (FT57-02).
//   run() is called once; the toast closes on click. focus: true moves focus
//   to the button: pass it when the keyboard-focused control that caused the
//   toast is gone (see keyboardFocusIn).
// - open: a click on the toast itself runs it (scheduled-task notices); its
//   text is a button so the keyboard reaches it too (A-07).
// No toast counts down while the pointer is over it (R-03), and one with
// controls not while focus is inside it either; each starts its full time
// again after. Closing one from the keyboard puts focus back where it was. Esc
// inside it closes it without running anything. Errors go to the alert
// region, everything else to the polite one. Each shown toast is kept in the
// page's 「最近的提示」 list (FT73-02).
export const ACTION_TOAST_MS = 10000;
// FT134-03: one list per window, kept across reloads (sessionStorage).
const toastLog = createToastLog({ store: globalThis.sessionStorage || null });
let toastWhere = () => '';
// setToastWhere names the context the page shows, recorded with each toast.
export const setToastWhere = (fn) => { toastWhere = fn; };

// FT61-06: both live regions exist, empty, before the first toast; a region
// created in the same tick as its first content is often not announced.
// Someone emptying .toasts gets both back on the next toast.
function toastRegion(kind) {
  let box = document.querySelector('.toasts');
  // native-overlay-exempt: layout container; each visible toast registers its own rectangle.
  if (!box) { box = h('div.toasts'); document.body.append(box); }
  let status = box.querySelector(':scope > .toasts-status'), alert = box.querySelector(':scope > .toasts-alert');
  if (!status) { status = h('div.toasts-status', { role: 'status', 'aria-live': 'polite' }); box.prepend(status); }
  if (!alert) { alert = h('div.toasts-alert', { role: 'alert' }); box.append(alert); }
  return kind === 'err' ? alert : status;
}
toastRegion('');

export function toast(msg, kind = '', opts) {
  const { ms = opts?.action ? ACTION_TOAST_MS : kind === 'err' ? 6000 : 3500, action, focus, open } =
    typeof opts === 'number' ? { ms: opts } : (opts || {});
  const region = toastRegion(kind);
  // A node is the error view (toastError): summary + 「详情」.
  const node = typeof Node !== 'undefined' && msg instanceof Node ? msg : null;
  const text = node ? viewText(node) : String(msg);
  const tools = kind === 'err' || kind === 'warn';
  // K-9: one live toast per text. Key auto-repeat (e.repeat) and a second
  // click on the same unavailable entry must not stack identical rows.
  // Action toasts are never merged: two deletes of same-named items each
  // keep their own undo.
  if (!action) for (const old of document.querySelectorAll('.toasts .toast')) if (!old._action && toastText(old) === text) {
    old._restart?.(ms);
    return old;
  }
  const t = h('div.toast' + (kind ? '.' + kind : '') + (open ? '.link' : ''), { 'data-native-overlay': true });
  t._onClose = opts?.onClose;
  if (!action && !tools && !open) {
    t.append(node || text);
    region.append(t);
    holdTimer(t, ms);
  } else {
    // An error view (toastError) has its own 「详情」 control: it stays a span.
    const body = open && !node
      ? h('button.toast-text.toast-open', { type: 'button', id: 'toast-msg-' + (++toastSeq), title: '打开' }, text)
      : h('span.toast-text', { id: 'toast-msg-' + (++toastSeq) }, node || text);
    t.append(body);
    // action: {label, run}, or a list of them (FT136-02: 「撤销」 next to another).
    const actionList = action ? [action].flat() : [];
    if (actionList.length) {
      t._action = true;
      t.classList.add('has-action');
      actionList.forEach((a, i) => t.append(h('button.btn.sm.toast-action', { type: 'button', 'aria-describedby': body.id, onclick: () => { closeToast(t); toastLog.take(t._log, i)?.(); } }, a.label)));
    }
    if (tools) t.append(toastTools(t, body));
    if (open) {
      t.title = '点击打开';
      t.addEventListener('click', (e) => { if (!e.target.closest('button') || e.target.closest('.toast-open')) { closeToast(t); toastLog.take(t._log, actionList.length)?.(); } });
    }
    t.addEventListener('keydown', (e) => { if (e.key === 'Escape') { e.preventDefault(); closeToast(t); } });
    region.append(t);
    if (tools) foldToast(t);
    // Opening 「详情」 unfolds the toast so the original text is not cut.
    if (node && tools) t.addEventListener('toggle', (e) => { if (e.target.open && !t.classList.contains('expanded')) t.querySelector('.toast-more').click(); }, true);
    holdTimer(t, ms);
    if (focus) t.querySelector('button')?.focus();
  }
  const logActionList = action ? [action].flat() : [];
  const logActs = [
    ...logActionList.map(({ label, run }) => ({ label, run })),
    ...(open ? [{ label: '打开', run: open }] : []),
  ];
  t._log = toastLog.add(kind, text, {
    where: toastWhere(),
    acts: logActs.length ? logActs : undefined,
    // FT73-03: the requests that failed with the reason this text quotes.
    detail: tools ? failureDetails(text).map((d) => '请求：' + d).join('\n') : '',
  });
  return t;
}
let toastSeq = 0;
const toastText = (t) => viewText(t.querySelector('.toast-text') || t);
// viewText is what a toast says: an error view's summary and original text
// (not its 「详情」/「复制」 labels), otherwise the plain text.
const viewText = (el) => {
  const view = el.matches?.('.err-view') ? el : el.querySelector?.('.err-view');
  if (!view) return el.textContent;
  return copyText(view.querySelector('.err-summary').textContent, view.querySelector('.err-raw')?.textContent);
};
// A toast that held the keyboard gives it back to where it came from, not <body>.
function closeToast(t) {
  const back = t.contains(document.activeElement) ? t._from : null;
  clearTimeout(t._timer);
  t.remove();
  t._onClose?.();
  if (back?.isConnected) back.focus();
}

// toastError shows a failure as 「prefix + 摘要」 with loomd's original text
// behind 「详情」 (err_proto). prefix is the action, e.g. '新建终端失败：'.
export function toastError(prefix, e, { kind = 'err', suffix = '', ms, context = null } = {}) {
  // A refused write already shows as the disk banner (FT47-02), once per
  // mount instead of once per failed request.
  if (isDiskCode(e?.code)) return null;
  const view = errorView(e, prefix, context);
  if (suffix) view.querySelector('.err-summary').append(suffix);
  return toast(view, kind, ms);
}

// holdTimer closes t after ms, but never while the pointer is over it, focus
// is inside it or an error's 「详情」 in it is open (being read); when all
// have let go it starts the full time again.
function holdTimer(t, ms) {
  const held = new Set();
  const start = () => { clearTimeout(t._timer); t._timer = setTimeout(() => closeToast(t), t._ms); };
  const release = (why) => { if (held.delete(why) && !held.size) start(); };
  const hold = (why) => { held.add(why); clearTimeout(t._timer); };
  t.addEventListener('mouseenter', () => hold('hover'));
  t.addEventListener('mouseleave', () => release('hover'));
  t.addEventListener('focusin', (e) => { if (!t.contains(e.relatedTarget)) t._from = e.relatedTarget; hold('focus'); });
  t.addEventListener('focusout', (e) => { if (!t.contains(e.relatedTarget)) release('focus'); });
  t.addEventListener('toggle', (e) => (e.target.open ? hold('details') : release('details')), true);
  t._ms = ms;
  t._restart = (next) => { t._ms = next; if (!held.size) start(); };
  start();
}

function toastTools(t, body) {
  const more = h('button.toast-more', { type: 'button', hidden: true, 'aria-expanded': 'false', onclick: () => {
    const open = t.classList.toggle('expanded');
    more.setAttribute('aria-expanded', String(open));
    more.textContent = open ? '收起' : '展开';
  } }, '展开');
  const copy = h('button.icon-btn.toast-copy', { type: 'button', title: '复制全文', 'aria-label': '复制全文', onclick: () => copyToastText(copy, body, '复制全文', t._log?.detail) }, icon('copy'));
  return h('div.toast-tools', more, copy,
    h('button.icon-btn.toast-close', { type: 'button', title: '关闭', 'aria-label': '关闭提示', onclick: () => closeToast(t) }, icon('x')));
}

// The 展开 button only shows when the text is cut at two lines.
function foldToast(t) {
  const body = t.querySelector('.toast-text'), more = t.querySelector('.toast-more');
  if (more && !t.classList.contains('expanded')) more.hidden = body.scrollHeight <= body.clientHeight + 1;
}

// copyToastText writes inside the click (WebKit refuses a write after an
// await). A refused clipboard selects the text so the user can press ⌘C.
// detail (the failed requests, FT73-03) is copied on its own lines.
let copySelectionIntent = null;
function copyToastText(btn, body, label, detail = '') {
  const intent = btn._copyIntent = {};
  copySelectionIntent = intent;
  clearTimeout(btn._said);
  const current = () => btn._copyIntent === intent && btn.isConnected && body.isConnected;
  const say = (word) => {
    if (!current()) return;
    btn.title = word; btn.setAttribute('aria-label', word);
    clearTimeout(btn._said);
    btn._said = setTimeout(() => {
      if (btn._copyIntent !== intent) return;
      btn._said = null;
      if (current()) { btn.title = label; btn.setAttribute('aria-label', label); }
    }, 2000);
  };
  const text = viewText(body) + (detail ? '\n' + detail : '');
  const tryShellCopy = () => {
    if (typeof text !== 'string' || !text) return false;
    if (typeof inNativeShell !== 'function' || !inNativeShell() || typeof shellHas !== 'function' || typeof SHELL_CAP !== 'object' || !SHELL_CAP?.clipboardWrite || !shellHas(SHELL_CAP.clipboardWrite)) return false;
    if (typeof document !== 'undefined' && typeof document.hasFocus === 'function' && !document.hasFocus()) return false;
    const bytes = typeof TextEncoder === 'function' ? new TextEncoder().encode(text).length : text.length * 3;
    return bytes <= (1 << 20) && typeof post === 'function' && post({ type: 'clipboardWrite', text }) === true;
  };
  const write = navigator.clipboard?.writeText ? navigator.clipboard.writeText(text) : Promise.reject(new Error('no clipboard'));
  write.then(() => say('已复制'), () => {
    if (!current()) return;
    if (tryShellCopy()) { say('已复制'); return; }
    // Selection is shared across rows: an older failure keeps its own feedback
    // without replacing the newer copy's selection or claiming it selected text.
    if (copySelectionIntent !== intent) { say('复制失败，请手动选中'); return; }
    const range = document.createRange();
    range.selectNodeContents(body);
    getSelection().removeAllRanges();
    getSelection().addRange(range);
    say(`复制失败，已选中全文，按 ${modKey}C 复制`);
  });
}

// keyboardFocusIn reports whether the user reached el (or a control inside it)
// with the keyboard, so a toast replacing it can take focus without holding a
// mouse user's toast open.
export const keyboardFocusIn = (el) => !!el?.contains(document.activeElement) && document.activeElement.matches(':focus-visible');

// toastUpdate changes a toast that is still on screen and restarts its time, so a
// condition that repeats keeps one notice with a count instead of a new one each
// time. It reports false when the toast is gone and the caller should show a new one.
export function toastUpdate(t, msg, ms = 3500) {
  if (!t?.isConnected) return false;
  const body = t.querySelector('.toast-text');
  (body || t).textContent = msg;
  toastLog.update(t._log, String(msg));
  if (body) { foldToast(t); t._restart(ms); return true; }
  clearTimeout(t._timer);
  t._timer = setTimeout(() => t.remove(), ms);
  return true;
}

// FT73-02: 「最近的提示」 — the toasts this page showed, including the ones
// already gone. A list dialog, not a panel; nothing outlives the page.
const TOAST_KIND = { err: '错误', warn: '警告' };
export function showRecentToasts() {
  const items = toastLog.list();
  // FT134-03: what came before a reload of this window, under the reload time.
  const divider = (e) => h('li.tl-divider', { role: 'separator' }, `页面重新载入于 ${whenText(e.at)}`);
  const row = (e) => {
    const body = h('div.tl-text', { id: 'tl-text-' + e.id }, e.text);
    const copy = h('button.icon-btn.tl-copy', { type: 'button', title: '复制', 'aria-label': '复制这条提示', onclick: () => copyToastText(copy, body, '复制这条提示', e.detail) }, icon('copy'));
    // FT142-01: the toast's own button, still live; one click between the
    // toast and this list (toastLog.take). Its run reports its own failure.
    // A toast with several buttons (FT57-02) keeps them all; any one of them
    // uses the entry up, as on the toast.
    const handled = () => h('button.btn.sm.tl-act', { type: 'button', 'aria-describedby': body.id, disabled: true }, '已处理');
    const act = e.acts?.length ? h('span.tl-acts', e.done ? handled() : e.acts.map((a, i) => h('button.btn.sm.tl-act', {
      type: 'button', 'aria-describedby': body.id,
      onclick: () => {
        const run = toastLog.take(e, i);
        act.replaceChildren(handled());
        li.classList.add('done');
        run?.();
      },
    }, a.label))) : null;
    const li = h('li' + (e.kind === 'err' || e.kind === 'warn' ? '.' + e.kind : '') + (e.done ? '.done' : ''),
      h('div.tl-head', h('span.tl-kind', TOAST_KIND[e.kind] || '提示'), h('span.tl-time', whenText(e.at, new Date(), { seconds: true })),
        e.where ? h('span.tl-where', e.where) : null, h('span.tl-tools', act, copy)),
      body);
    return li;
  };
  modal({
    title: '最近的提示',
    body: items.length ? h('ul.toast-log', items.map((e) => (e.divider ? divider(e) : row(e))))
      : h('p.toast-log-empty', '这个窗口还没有出过提示。提示只留在这个窗口里，关掉窗口就清空，不会保存到别处。'),
  });
  return true;
}

// ---------- folder picker (/api/browse) ----------
// multi (D65): the user adds repositories. Besides the folder list (navigate
// only) the picker shows the repositories loomd finds here — this folder's
// checkouts and, one level further, a container's <name>/main — never linked
// worktrees (they come with their repository). Checked ones are added in one
// request and the result is an array. Entering another folder starts over.
// With nothing checked the current directory is chosen, as in the single
// picker. Rows say git / worktree from their own .git only.
export function pickFolder({ title = '选择文件夹', start, multi = false, hostID = activeHostID() } = {}) {
  const api = apiFor(hostID);
  let current = null;
  let sel = 0;
  let picked = false; // the user chose a row in this directory
  let optionEls = [];
  let markedSel = -1;
  const checked = new Set(); // multi: repositories checked here
  const repoBoxes = new Map();
  const crumbs = h('div.browse-path');
  const list = h('div.browse-list', { role: 'listbox', tabindex: '0', 'aria-label': '子文件夹' });
  const err = h('div.error-text', { role: 'alert' });
  const warn = h('div.browse-warn', { role: 'status', 'aria-live': 'polite' });
  const repoList = h('div.browse-repos', { role: 'group', 'aria-label': '这里的仓库' });
  const repoTitle = h('span.browse-repos-title');
  const allRepos = h('button.btn.sm', { type: 'button', onclick: () => { for (const r of current?.repos || []) checked.add(r.path); syncRepos(true); } });
  const none = h('button.btn.sm', { type: 'button', onclick: () => { checked.clear(); syncRepos(true); } }, '清空');
  const repoHead = h('div.browse-tools', repoTitle, h('span.fill'), allRepos, none);
  let choose = null; // footer button (multi relabels it)
  const pathInput = h('input.text.code', { dataset: { localEnter: '1', draft: 'off' }, 'aria-label': '路径', placeholder: '/path/to/folder', spellcheck: 'false' });
  const render = () => {
    crumbs.textContent = '';
    const parts = current.path.split('/').filter(Boolean);
    crumbs.append(h('button', { type: 'button', onclick: () => go('/') }, '/'));
    parts.forEach((p, i) => {
      crumbs.append(h('button', { type: 'button', onclick: () => go('/' + parts.slice(0, i + 1).join('/')) }, p), h('span', '/'));
    });
    pathInput.value = current.path;
    list.textContent = '';
    optionEls = [];
    markedSel = -1;
    const rows = [];
    if (current.parent) rows.push({ name: '..', path: current.parent, up: true });
    rows.push(...current.entries);
    const frag = typeof document.createDocumentFragment === 'function' ? document.createDocumentFragment() : null;
    const nodes = [];
    const push = (el) => (frag ? frag.append(el) : nodes.push(el));
    if (!current.entries.length) push(h('div.none', { style: { padding: '10px', color: 'var(--muted)' } }, '没有子文件夹'));
    rows.forEach((e, i) => {
      const opt = h('div', {
        role: 'option', id: 'bo-' + i, 'aria-selected': 'false', class: e.name.startsWith('.') && !e.up ? 'hidden-dir' : '',
        onclick: () => { sel = i; picked = true; mark(); }, ondblclick: () => go(e.path),
      }, icon(e.up ? 'back' : 'folder'), h('span.browse-name', e.name),
      e.worktree ? h('span.browse-git', { title: '这是 worktree：加入它的仓库后自动出现' }, 'worktree')
        : e.git ? h('span.browse-git', { title: '这是 git 检出' }, 'git') : null);
      optionEls.push(opt);
      push(opt);
    });
    if (frag) list.append(frag);
    else if (nodes.length) list.append(...nodes);
    list._rows = rows;
    mark();
    buildRepos();
  };
  const name = (p) => p.split('/').filter(Boolean).pop() || '/';
  // The candidate list and the warning. A plain directory still joins (with
  // nothing checked); only task and worktree views need a git checkout.
  const buildRepos = () => {
    if (!multi || !current) return;
    const repos = current.repos || [];
    repoBoxes.clear();
    const frag = typeof document.createDocumentFragment === 'function' ? document.createDocumentFragment() : null;
    const nodes = [];
    const push = (el) => (frag ? frag.append(el) : nodes.push(el));
    for (const r of repos) {
      const box = h('input', { type: 'checkbox', checked: checked.has(r.path) || undefined, 'aria-label': `选择仓库 ${r.name}` });
      box.addEventListener('change', () => { if (box.checked) checked.add(r.path); else checked.delete(r.path); syncRepos(false); });
      repoBoxes.set(r.path, box);
      push(h('label.browse-repo', { dataset: { path: r.path }, title: r.path }, box, icon('repo'), h('span.browse-name', r.name)));
    }
    if (current.reposTruncated) push(h('div.hint', '这里的文件夹太多，只列出了一部分；可以进入子文件夹再选。'));
    if (frag) repoList.replaceChildren(frag);
    else repoList.replaceChildren(...nodes);
    syncRepos(false);
  };
  const syncRepos = (syncChecks = true) => {
    if (!multi || !current) return;
    const repos = current.repos || [];
    repoTitle.textContent = repos.length ? `这里的仓库（${repos.length}）` : '';
    repoHead.hidden = !repos.length;
    repoList.hidden = !repos.length;
    allRepos.textContent = `勾选全部仓库（${repos.length}）`;
    allRepos.disabled = !repos.length || checked.size === repos.length;
    none.disabled = !checked.size;
    if (syncChecks) {
      for (const [path, box] of repoBoxes) box.checked = checked.has(path);
    }
    if (choose) choose.textContent = checked.size ? `加入所选（${checked.size}）` : '选择此文件夹';
    warn.textContent = checked.size || current.git ? ''
      : `「${name(current.path)}」不是 git 检出，任务和工作树管理不会生效。${repos.length ? `这里有 ${repos.length} 个仓库，可勾选后一次加入；它们的 worktree 会一起出现。` : ''}`;
  };
  const mark = () => {
    const nextSel = picked && sel >= 0 && sel < optionEls.length ? sel : -1;
    if (markedSel !== nextSel) {
      if (markedSel >= 0 && optionEls[markedSel]) optionEls[markedSel].setAttribute('aria-selected', 'false');
      if (nextSel >= 0 && optionEls[nextSel]) optionEls[nextSel].setAttribute('aria-selected', 'true');
      markedSel = nextSel;
    }
    list.setAttribute('aria-activedescendant', 'bo-' + sel);
    optionEls[sel]?.scrollIntoView({ block: 'nearest' });
  };
  let browseSeq = 0;
  let closed = false;
  const go = async (p) => {
    const my = ++browseSeq;
    try {
      const next = await api.browse(p, { repos: multi });
      if (closed || my !== browseSeq) return;
      current = next; sel = 0; picked = false; checked.clear(); err.textContent = ''; render();
    } catch (e) {
      if (closed || my !== browseSeq) return;
      showError(err, e);
    }
  };
  list.addEventListener('keydown', (e) => {
    const rows = list._rows || [];
    if (e.key === 'ArrowDown') { e.preventDefault(); if (rows.length) { sel = Math.min(sel + 1, rows.length - 1); picked = true; mark(); } }
    else if (e.key === 'ArrowUp') { e.preventDefault(); if (rows.length) { sel = Math.max(sel - 1, 0); picked = true; mark(); } }
    else if (e.key === 'ArrowRight' || (e.key === 'Enter' && !e.metaKey && !e.ctrlKey)) { e.preventDefault(); if (rows[sel]) go(rows[sel].path); }
    else if (e.key === 'ArrowLeft' || e.key === 'Backspace') { e.preventDefault(); if (current?.parent) go(current.parent); }
  });
  const pathIme = createImeGuard();
  bindImeGuard(pathInput, pathIme);
  pathInput.addEventListener('keydown', (e) => { if (pathIme.ownsKeyDown(e)) return; if (e.key === 'Enter') { e.preventDefault(); e.stopPropagation(); go(pathInput.value); } });
  go(start || '');
  return modal({
    title,
    body: h('div', h('div.form-row', pathInput), crumbs, list, ...(multi ? [repoHead, repoList] : []), warn, err,
      h('p.hint', multi
        ? '双击或回车进入文件夹。勾选「这里的仓库」可一次加入多个，仓库的 worktree 会自动出现；未勾选时选用当前目录。不会扫描更深的目录。'
        : '双击或回车进入文件夹；「选择此文件夹」选用列表中选中的文件夹，未选中时选用当前目录。')),
    init: (ctl) => { choose = ctl.box.querySelector('footer .btn.primary'); syncRepos(false); },
    onDispose: () => { closed = true; browseSeq++; },
    buttons: [
      { label: '取消', value: null },
      { label: '选择此文件夹', primary: true, onClick: () => {
        if (multi) return checked.size ? [...checked] : current?.path ? [current.path] : false;
        const r = list._rows?.[sel];
        return picked && r && !r.up ? r.path : current?.path || false;
      } },
    ],
  });
}

// First-run state shared by the terminal area and the editor column (WOW-04),
// built like the workspace empty state: actions, then a key row. With no
// Project there is no workspace, so only actions that need none are offered:
// create one, connect another host (Mac shell), read the guide. The Argo mark
// is the one place the brand color appears (OR-008).
export function noProjectState() {
  const hosts = inNativeShell() && shellHas(SHELL_CAP.hostsManage);
  return h('div.no-project',
    h('img.brand-mark', { src: asset('/favicon.svg'), alt: '', 'aria-hidden': 'true', width: '40', height: '40' }),
    h('h3', '还没有项目'),
    h('p', '项目统一管理目录，工作区按需求保存独立会话与布局。'),
    h('div.row',
      h('button.btn.primary', { type: 'button', onclick: () => bus.emit('run', 'newProject') }, icon('folderPlus'), '新建项目'),
      hosts ? h('button.btn', { type: 'button', onclick: () => post({ type: 'showConnections' }) }, icon('link'), '连接远程…') : null,
      h('button.btn', { type: 'button', onclick: () => bus.emit('run', 'userGuide') }, icon('question'), '使用说明')),
    h('div.kbd-row', h('span', h('kbd', shortcutOf('switchContext')), ' 切换、找 Agent'),
      h('span', h('kbd', shortcutOf('commandPalette')), ' 命令与设置')));
}

// WOW-09: the context occupancy as a 28 px bar beside its text, in the data
// colour; over 80% it turns --status-warn, from 95% (compaction is close)
// --status-bad. Decorative: the text next to it says the same. One
// component for the pane head and the Agent drawer's 上下文 row; paint it
// again with each usage report.
export function ctxMeter() {
  return h('span.ctx-meter', { 'aria-hidden': 'true', hidden: true }, h('i'));
}
export function paintCtxMeter(el, percent, level) {
  const hidden = percent === null;
  if (el.hidden !== hidden) el.hidden = hidden;
  const width = `${percent ?? 0}%`;
  if (el.firstChild.style.width !== width) el.firstChild.style.width = width;
  const nextLevel = level || '';
  if (el.dataset.level !== nextLevel) el.dataset.level = nextLevel;
}
