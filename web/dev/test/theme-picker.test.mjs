// 设置 › 外观 › 终端配色: every option paints its own canvas and its eight
// ANSI colors, search narrows the list by name, hovering or arrowing only moves
// the preview, a click or Enter stores the pick, Esc drops the preview, and the
// slot the current appearance paints with says 「正在使用」. The pure helpers and
// the picker on a tiny fake DOM (the module itself runs unchanged in Node).
import test from 'node:test';
import assert from 'node:assert/strict';
import { themeById, themesFor } from '../../js/terminal-themes.js';
import {
  SWATCH_ANSI, swatchColors, filterThemes, schemeBadge, previewLines, previewFont, schemePreview, termThemeRow,
} from '../../js/term-theme-settings.js';
import { DEFAULT_FONT } from '../../js/termfont.js';

// The terminal font settings the preview is set in (state.js defaults).
const FONT = { termFont: 14, termLineHeight: 1, termFontFamily: '' };

// ---------- minimal DOM ----------
class FakeNode {}
class FakeText extends FakeNode {
  constructor(text) { super(); this.nodeType = 3; this._text = String(text); }
  get textContent() { return this._text; }
}
class FakeElement extends FakeNode {
  constructor(tag) {
    super();
    this.nodeType = 1;
    this.tagName = String(tag).toUpperCase();
    this.children = [];
    this.dataset = {};
    this.style = { setProperty() {} };
    this.attrs = {};
    this.listeners = {};
    this.tabIndex = -1;
    this.hidden = false;
    this.value = '';
    this._text = null;
    const classes = new Set();
    this.classList = {
      add: (...cs) => { for (const c of cs) classes.add(c); },
      remove: (...cs) => { for (const c of cs) classes.delete(c); },
      contains: (c) => classes.has(c),
    };
    this._classes = classes;
  }
  get className() { return [...this._classes].join(' '); }
  set className(v) { this._classes.clear(); for (const c of String(v).split(/\s+/).filter(Boolean)) this._classes.add(c); }
  get textContent() { return this._text !== null ? this._text : this.children.map((c) => c.textContent ?? '').join(''); }
  set textContent(v) { this._text = String(v); this.children = []; }
  append(...kids) {
    for (const k of kids) {
      if (k === null || k === undefined || k === false) continue;
      if (Array.isArray(k)) this.append(...k);
      else this.children.push(k instanceof FakeNode ? k : new FakeText(k));
    }
  }
  replaceChildren(...kids) { this.children = []; this._text = null; this.append(...kids); }
  setAttribute(k, v) {
    this.attrs[k] = v;
    if (k === 'tabindex') this.tabIndex = Number(v);
  }
  getAttribute(k) { return k in this.attrs ? this.attrs[k] : null; }
  addEventListener(type, fn) { (this.listeners[type] ||= []).push(fn); }
  dispatch(type, init = {}) {
    const ev = { type, target: this, isComposing: false, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; }, stopPropagation() {}, ...init };
    for (const fn of this.listeners[type] || []) fn(ev);
    return ev;
  }
  focus() { globalThis.document.activeElement = this; }
  scrollIntoView() {}
}
globalThis.Node = globalThis.Node || FakeNode;
globalThis.document = { createElement: (tag) => new FakeElement(tag), createTextNode: (text) => new FakeText(text), activeElement: null };

const find = (root, pred) => {
  const out = [];
  const walk = (el) => {
    if (el.nodeType !== 1) return;
    if (pred(el)) out.push(el);
    for (const c of el.children) walk(c);
  };
  walk(root);
  return out;
};
const byClass = (root, cls) => find(root, (el) => el.classList.contains(cls));
const byKey = (root, key) => find(root, (el) => el.dataset.key === key)[0];
const optionsOf = (row) => byClass(row, 'scheme-list')[0].children.filter((el) => el.classList?.contains('scheme-opt'));
const optionByKey = (row, key) => optionsOf(row).find((el) => el.dataset.key === key);

test('a swatch paints "Aa" on the canvas and the eight ANSI colors of the scheme', () => {
  const t = themeById('dracula');
  assert.equal(SWATCH_ANSI.length, 8, 'eight normal ANSI colors, not only six');
  assert.deepEqual(swatchColors(t), [t.background, t.foreground, ...t.ansi.slice(0, 8)]);
});

test('search matches names and ids, case-insensitively', () => {
  const dark = themesFor('dark');
  assert.equal(filterThemes(dark, '').length, dark.length);
  assert.deepEqual(filterThemes(dark, '  GRUV ').map((t) => t.id), ['gruvbox-dark']);
  assert.deepEqual(filterThemes(dark, 'tokyo').map((t) => t.id), ['tokyo-night']);
  assert.deepEqual(filterThemes(dark, 'dracula').map((t) => t.id), ['dracula'], 'the id matches too');
  assert.deepEqual(filterThemes(dark, 'no-such-scheme'), []);
});

test('the badge marks the stored scheme; only the slot in use says 「正在使用」', () => {
  const t = themeById('dracula');
  assert.equal(schemeBadge(t, 'dracula', true), '正在使用');
  assert.equal(schemeBadge(t, 'dracula', false), '已选');
  assert.equal(schemeBadge(t, 'nord', true), '');
});

test('the preview shows the scheme’s own ANSI colors, selection and cursor', () => {
  const t = themeById('dracula');
  const lines = previewLines(t);
  const flat = lines.flat();
  const colored = (color) => flat.some((s) => s.color === color);
  assert.ok(colored(t.ansi[1]), 'a red line');
  assert.ok(colored(t.ansi[2]), 'a green line');
  assert.ok(colored(t.ansi[4]), 'blue prompt/path');
  assert.ok(colored(t.ansi[6]), 'cyan hunk header');
  const selection = flat.find((s) => s.selection);
  assert.equal(selection.background, t.selectionBackground);
  assert.equal(selection.color, t.selectionForeground, 'the scheme’s own selection text color');
  assert.ok(flat.some((s) => s.cursor), 'a cursor block');
  for (const line of lines) {
    assert.ok(line.length > 0 && line.every((s) => s.text !== undefined || s.cursor), 'segments carry text');
    assert.ok(line.reduce((n, s) => n + (s.text?.length || 0), 0) <= 30, 'fits the preview column');
  }
  const argo = themeById('argo-dark');
  assert.equal(previewLines(argo).flat().find((s) => s.selection).color, argo.foreground, 'no selection text color: use the foreground');
});

test('the preview is set in the user\'s terminal font, size and line height', () => {
  assert.deepEqual(previewFont(FONT), { fontFamily: DEFAULT_FONT, fontSize: '14px', lineHeight: '1' }, 'the defaults are the terminal\'s own');
  const own = previewFont({ termFont: 20, termLineHeight: 1.4, termFontFamily: 'MesloLGS NF' });
  assert.equal(own.fontFamily, `"MesloLGS NF", ${DEFAULT_FONT}`, 'their family first, the default list behind it, as xterm gets it');
  assert.equal(own.fontSize, '20px');
  assert.equal(own.lineHeight, '1.4');
  assert.equal(previewFont({ ...FONT, termFont: 99 }).fontSize, '24px', 'the size is clamped like the terminal\'s');
  assert.equal(previewFont({ ...FONT, termFont: 3 }).fontSize, '10px');

  const t = themeById('dracula');
  const block = schemePreview(t, own);
  assert.equal(block.style.fontFamily, own.fontFamily);
  assert.equal(block.style.fontSize, '20px');
  assert.equal(block.style.lineHeight, '1.4');
  assert.equal(block.style.background, t.background);
  // xterm's block cursor: one cell wide (CSS 1ch), as tall as the line, in the scheme's cursor color.
  const [cursor] = byClass(block, 'term-preview-cursor');
  assert.equal(cursor.style.height, '1.4em');
  assert.equal(cursor.style.background, t.cursor);
  // The selection fills the line like the terminal's, not only the glyphs.
  assert.equal(byClass(block, 'term-preview-sel')[0].style.height, '1.4em');
});

test('the picker paints the preview with the settings as they are when it repaints', () => {
  const s = { ...FONT, termThemeDark: 'argo-dark', termThemeLight: 'argo-light' };
  const row = termThemeRow('dark', '暗色外观时用', '说明', s, () => {}, { inUse: true });
  const preview = () => byClass(row, 'term-theme-preview')[0];
  assert.equal(preview().style.fontSize, '14px');
  s.termFont = 18;
  s.termLineHeight = 1.5;
  s.termFontFamily = 'Menlo';
  optionByKey(row, 'termThemeDark:dracula').dispatch('mouseenter');
  assert.equal(preview().style.fontSize, '18px');
  assert.equal(preview().style.lineHeight, '1.5');
  assert.equal(preview().style.fontFamily, `Menlo, ${DEFAULT_FONT}`);
  assert.equal(byClass(preview(), 'term-preview-cursor')[0].style.height, '1.5em');
});

test('the picker: hover and arrows preview only; Esc restores; click saves', () => {
  const s = { ...FONT, termThemeDark: 'argo-dark', termThemeLight: 'argo-light' };
  const picked = [];
  const ui = { query: '', scroll: 0 };
  const row = termThemeRow('dark', '暗色外观时用', '说明', s, () => picked.push(s.termThemeDark), { inUse: true, ui });

  // Both appearances' lists exist in the settings page; here the dark one.
  assert.equal(optionsOf(row).length, themesFor('dark').length);
  assert.equal(optionByKey(row, 'termThemeDark:argo-dark').textContent.includes('正在使用'), true, 'the slot in use');
  assert.equal(optionByKey(row, 'termThemeDark:dracula').textContent.includes('正在使用'), false);
  const previewBg = () => byClass(row, 'term-theme-preview')[0].style.background;
  assert.equal(previewBg(), '#141414', 'starts on the stored scheme');

  // Search narrows to Gruvbox by name.
  const search = byClass(row, 'scheme-search')[0];
  search.value = 'gruv';
  search.dispatch('input');
  assert.deepEqual(optionsOf(row).map((el) => el.dataset.key), ['termThemeDark:gruvbox-dark']);
  assert.equal(ui.query, 'gruv');
  search.value = '';
  search.dispatch('input');
  assert.equal(optionsOf(row).length, themesFor('dark').length);

  // Hover: the preview follows, nothing is stored, the terminals were not told.
  const dracula = optionByKey(row, 'termThemeDark:dracula');
  dracula.dispatch('mouseenter');
  assert.equal(previewBg(), '#282a36');
  assert.equal(s.termThemeDark, 'argo-dark');
  assert.deepEqual(picked, []);
  // Leaving the list drops the hover preview.
  byClass(row, 'scheme-list')[0].dispatch('mouseleave');
  assert.equal(previewBg(), '#141414');

  // ArrowDown focuses the next scheme and previews it; Enter (a button click)
  // is what stores it.
  const argo = optionByKey(row, 'termThemeDark:argo-dark');
  globalThis.document.activeElement = argo;
  const ev = argo.dispatch('keydown', { key: 'ArrowDown' });
  assert.equal(ev.defaultPrevented, true);
  const next = globalThis.document.activeElement;
  assert.notEqual(next.dataset.key, 'termThemeDark:argo-dark');
  assert.equal(s.termThemeDark, 'argo-dark', 'arrows do not save');
  assert.deepEqual(picked, []);
  assert.equal(previewBg(), themeById(next.dataset.key.split(':')[1]).background);

  // Esc: back to the stored scheme, focus back on it, settings stay open.
  const esc = next.dispatch('keydown', { key: 'Escape' });
  assert.equal(esc.defaultPrevented, true, 'the settings shell must not close');
  assert.equal(previewBg(), '#141414');
  assert.equal(s.termThemeDark, 'argo-dark');
  assert.equal(globalThis.document.activeElement.dataset.key, 'termThemeDark:argo-dark');

  // Enter on a focused option is the button's click: the pick is stored.
  next.dispatch('click');
  assert.equal(s.termThemeDark, next.dataset.key.split(':')[1]);
  assert.deepEqual(picked, [s.termThemeDark]);
  assert.equal(previewBg(), themeById(s.termThemeDark).background);
});

test('the picker: arrows skip nothing when a search filters the list; typing from the box enters it', () => {
  const s = { ...FONT, termThemeDark: 'argo-dark', termThemeLight: 'argo-light' };
  const row = termThemeRow('dark', '暗色外观时用', '说明', s, () => {}, { inUse: false });
  const search = byClass(row, 'scheme-search')[0];
  search.value = 'light';
  search.dispatch('input');
  assert.deepEqual(optionsOf(row).map((el) => el.dataset.key), [], 'no light scheme fits the dark slot');
  search.value = 'gruv';
  search.dispatch('input');
  const ev = search.dispatch('keydown', { key: 'ArrowDown' });
  assert.equal(ev.defaultPrevented, true);
  assert.equal(globalThis.document.activeElement.dataset.key, 'termThemeDark:gruvbox-dark');
  // Escape in the box first clears the filter, then cancels the preview.
  const esc = search.dispatch('keydown', { key: 'Escape' });
  assert.equal(esc.defaultPrevented, true);
  assert.equal(search.value, '');
  assert.equal(optionsOf(row).length, themesFor('dark').length);
});
