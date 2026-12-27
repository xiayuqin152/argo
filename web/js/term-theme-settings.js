// 设置 › 外观 › 终端配色: one picker per appearance. Every option shows the
// scheme's own canvas and its eight ANSI colors; hovering an option or arrowing
// through the list only moves the terminal preview beside it, a click or Enter
// stores the pick (settings.js saves, term-scheme.js repaints every open
// terminal), Esc drops the preview. The catalog is terminal-themes.js's.
import { h, put } from './util.js';
import { createImeGuard, bindImeGuard, isImeOwned } from './ime.js';
import { THEME_SOURCES, TERM_THEME_DEFAULTS, TERM_THEME_KEYS, themesFor } from './terminal-themes.js';
import { fontFamilyFor, clampFont } from './termfont.js';

const sources = (t) => [t.source].flat().map((k) => THEME_SOURCES[k]).filter(Boolean);
// What a scheme is called in a tooltip: where its colors come from and the license.
export const schemeTitle = (t) => `${t.name} · 配色来源：${sources(t).map((s) => `${s.name}（${s.license}）`).join('、')}`;

// The eight ANSI colors an option shows: black, red, green, yellow, blue,
// magenta, cyan, white — the normal half of the palette, not the bright one.
export const SWATCH_ANSI = Object.freeze([0, 1, 2, 3, 4, 5, 6, 7]);

// What the swatch paints: "Aa" on the scheme's canvas, then its eight colors.
export function swatchColors(t) {
  return [t.background, t.foreground, ...SWATCH_ANSI.map((i) => t.ansi[i])];
}

// "Aa" on the scheme's canvas, then its eight normal ANSI colors: black, red,
// green, yellow, blue, magenta, cyan, white.
export function schemeSwatch(t) {
  return h('span.scheme-swatch', { 'aria-hidden': 'true', style: { background: t.background, color: t.foreground } },
    'Aa', ...SWATCH_ANSI.map((i) => h('i', { style: { background: t.ansi[i] } })));
}

// Search by name and by id, case-insensitive; an empty query keeps the catalog order.
export function filterThemes(options, query) {
  const q = String(query || '').trim().toLowerCase();
  if (!q) return options.slice();
  return options.filter((t) => t.name.toLowerCase().includes(q) || t.id.includes(q));
}

// What the picker says about an option: the scheme the slot holds is 「已选」,
// and while this slot is the one the current appearance paints with it is
// 「正在使用」. A previewed but not committed scheme says nothing.
export function schemeBadge(t, savedId, inUse) {
  if (t.id !== savedId) return '';
  return inUse ? '正在使用' : '已选';
}

// A typical terminal scene in the scheme's own colors: a prompt, `ls` output,
// a git diff and a selection with the cursor. Pure; the renderer below turns
// the segments into spans, and tests compare the colors with the catalog.
export function previewLines(t) {
  const [, red, green, yellow, blue, magenta, cyan] = t.ansi;
  const prompt = () => [
    { text: '~/argo', color: blue }, { text: ' ' }, { text: 'main', color: magenta },
    { text: ' ' }, { text: '*', color: yellow }, { text: ' $ ' },
  ];
  return [
    [...prompt(), { text: 'ls' }],
    [{ text: 'README.md  ' }, { text: 'src/', color: blue, bold: true }, { text: '  ' }, { text: 'tests/', color: blue, bold: true }],
    [...prompt(), { text: 'git diff' }],
    [{ text: '@@ -1,2 +1,3 @@', color: cyan }],
    [{ text: '-const size = 13', color: red }],
    [{ text: '+const size = 14', color: green }],
    [...prompt(), { text: 'echo "hi"', selection: true, background: t.selectionBackground, color: t.selectionForeground || t.foreground }, { text: ' ' }, { cursor: true }],
  ];
}

// The text the user's terminal draws with: the 字体, 字号 and 行距 settings,
// the same family list (their fonts, then the default fallbacks) and size
// clamp the terminal itself uses. The window's temporary ⌘= zoom is not part of it.
export function previewFont(s) {
  return { fontFamily: fontFamilyFor(s.termFontFamily), fontSize: `${clampFont(s.termFont)}px`, lineHeight: String(s.termLineHeight) };
}

// The preview block for one scheme: its canvas, foreground and selection
// colors, and a cursor in the scheme's own cursor color, set in the user's
// terminal font (`font` is previewFont). The cursor is xterm's block cursor:
// terminals.js sets no cursorStyle, so it is one cell wide and one line tall,
// and the selection fills the whole line like xterm's does.
// Decorative (the list already names the scheme), and skipped by the
// light-appearance scanner.
export function schemePreview(t, font) {
  const lines = previewLines(t).map((segs) => {
    const kids = segs.map((s) => {
      if (s.cursor) return h('span.term-preview-cursor', { style: { background: t.cursor, height: `${font.lineHeight}em` } });
      if (s.selection) return h('span.term-preview-sel', { style: { background: s.background, color: s.color, height: `${font.lineHeight}em` } }, s.text);
      if (!s.color && !s.bold) return s.text;
      return h('span', { style: { ...(s.color ? { color: s.color } : {}), ...(s.bold ? { fontWeight: '600' } : {}) } }, s.text);
    });
    return h('div.term-preview-line', kids);
  });
  return h('div.term-theme-preview', {
    'aria-hidden': 'true', 'data-scan-skip': '', style: { ...font, background: t.background, color: t.foreground },
  }, lines);
}

// The list for one appearance: `label`/`desc` name the row; `s` is the settings
// object; `onChange` runs after the pick is stored (the page re-renders).
// `inUse` marks this slot as the one the current appearance paints with; `ui`
// keeps the search text and scroll position across those re-renders.
export function termThemeRow(mode, label, desc, s, onChange, { inUse = false, ui = null } = {}) {
  const key = TERM_THEME_KEYS[mode];
  const options = themesFor(mode);
  const fallback = options.find((t) => t.id === TERM_THEME_DEFAULTS[mode]) || options[0];
  let savedTheme = options.find((t) => t.id === s[key]) || fallback;
  let query = String(ui?.query || '');
  let visible = filterThemes(options, query);
  // The option the arrows walk and the one that shows the preview. Hover only
  // moves the preview; leaving the list brings it back to this one.
  let focusId = visible.some((t) => t.id === savedTheme.id) ? savedTheme.id : null;
  let previewTheme = savedTheme;
  const nodes = new Map();

  const searchIme = createImeGuard();
  const search = h(`input.scheme-search#scheme-search-${key}`, {
    type: 'text', placeholder: '按名字搜索配色', 'aria-label': `搜索${label}`, spellcheck: 'false', autocomplete: 'off',
  });
  bindImeGuard(search, searchIme);
  search.addEventListener('input', (e) => {
    if (!e.isComposing && !searchIme.composing) applyQuery(e.target.value);
  });
  search.addEventListener('compositionend', (e) => applyQuery(e.target.value));
  search.addEventListener('keydown', (e) => {
    if (searchIme.ownsKeyDown(e)) {
      if (e.key === 'Escape') e.stopPropagation?.();
      return;
    }
    if (e.key === 'ArrowDown' || e.key === 'Enter') {
      // Into the list, not a pick: Enter here would save a scheme the user
      // has only seen on screen.
      if (!visible.length) return;
      e.preventDefault();
      const first = visible.find((t) => t.id === focusId) || visible[0];
      focusOption(first);
      show(first);
    } else if (e.key === 'Escape') {
      // Cancel search or active preview first; idle Escape closes 设置.
      if (search.value) {
        e.preventDefault();
        applyQuery('');
        return;
      }
      if (previewTheme !== savedTheme) {
        e.preventDefault();
        cancel();
      }
    }
  });
  search.value = query;
  const count = h('span.scheme-count', { role: 'status' });
  const list = h('div.scheme-list', { role: 'radiogroup', 'aria-label': label, dataset: { key } });
  const empty = h('p.scheme-empty', { hidden: true }, '没有匹配的配色');
  const mount = h('div.scheme-preview-body');

  const tabId = () => (visible.some((t) => t.id === focusId) ? focusId
    : visible.some((t) => t.id === savedTheme.id) ? savedTheme.id : visible[0]?.id);
  const optionNode = (t) => {
    const checked = t.id === savedTheme.id;
    const badge = schemeBadge(t, savedTheme.id, inUse);
    return h('button.scheme-opt', {
      type: 'button', role: 'radio', 'aria-checked': checked ? 'true' : 'false',
      tabindex: t.id === tabId() ? '0' : '-1',
      title: schemeTitle(t), dataset: { key: `${key}:${t.id}` },
      onmouseenter: () => show(t),
      onfocus: () => { focusId = t.id; },
      onclick: () => pick(t),
      onkeydown: (e) => onKey(e, t),
    }, schemeSwatch(t), h('span.scheme-name', t.name), badge ? h('span.scheme-badge', badge) : null);
  };

  function show(t) {
    if (previewTheme === t) return;
    previewTheme = t;
    paintPreview();
  }
  function paintPreview() {
    put(mount, schemePreview(previewTheme, previewFont(s)));
  }
  function paintList() {
    nodes.clear();
    const rows = visible.map((t) => { const node = optionNode(t); nodes.set(t.id, node); return node; });
    put(list, rows);
    empty.hidden = visible.length > 0;
    count.textContent = query ? `找到 ${visible.length} 套` : `共 ${visible.length} 套`;
  }
  function applyQuery(value) {
    query = String(value ?? '');
    search.value = query;
    visible = filterThemes(options, query);
    // A filter that hid the keyboard position brings it back to the stored
    // scheme once that scheme is visible again.
    if (!focusId || !visible.some((t) => t.id === focusId)) focusId = visible.some((t) => t.id === savedTheme.id) ? savedTheme.id : null;
    paintList();
    if (ui) { ui.query = query; ui.scroll = 0; }
    list.scrollTop = 0;
  }
  function focusOption(t) {
    focusId = t.id;
    const node = nodes.get(t.id);
    if (!node) return;
    for (const [id, n] of nodes) n.tabIndex = id === t.id ? 0 : -1;
    node.focus();
  }
  function move(e, step) {
    e.preventDefault();
    if (!visible.length) return;
    // Start from the option whose key this is when the keyboard position is
    // unknown (for example after a filter was cleared and focus stayed on it).
    const source = e.currentTarget?.dataset?.key;
    let i = visible.findIndex((t) => t.id === focusId);
    if (i < 0 && source) i = visible.findIndex((t) => `${key}:${t.id}` === source);
    const from = i < 0 ? (step > 0 ? -1 : 0) : i;
    const next = visible[(from + step + visible.length) % visible.length];
    focusOption(next);
    show(next);
  }
  function onKey(e, t) {
    if (isImeOwned(e)) {
      if (e.key === 'Escape') e.stopPropagation?.();
      return;
    }
    if (e.key === 'ArrowDown' || e.key === 'ArrowRight') move(e, 1);
    else if (e.key === 'ArrowUp' || e.key === 'ArrowLeft') move(e, -1);
    else if (e.key === 'Home' || e.key === 'End') {
      e.preventDefault();
      if (!visible.length) return;
      const next = e.key === 'Home' ? visible[0] : visible[visible.length - 1];
      focusOption(next);
      show(next);
    } else if (e.key === 'Escape') {
      const canRefocusSaved = t.id !== savedTheme.id && nodes.has(savedTheme.id);
      if (previewTheme !== savedTheme || canRefocusSaved) {
        // Not a pick: put the preview back and keep 设置 open; idle Escape closes 设置.
        e.preventDefault();
        cancel();
      }
    }
    // Enter and Space are the button's own click: pick(t) saves.
  }
  function cancel() {
    show(savedTheme);
    if (nodes.has(savedTheme.id)) focusOption(savedTheme);
  }
  function pick(t) {
    if (s[key] === t.id) return;
    s[key] = t.id;
    savedTheme = t;
    focusId = t.id;
    show(t);
    onChange();
  }

  paintList();
  paintPreview();
  // The page re-renders this row after a pick; keep the list where the user
  // left it (the search text is restored through `ui`).
  const restoreScroll = () => { if (ui?.scroll) list.scrollTop = ui.scroll; };
  restoreScroll();
  if (typeof requestAnimationFrame === 'function') requestAnimationFrame(restoreScroll);
  list.addEventListener('scroll', () => { if (ui) ui.scroll = list.scrollTop; });
  // Leaving the list drops a hover preview; the keyboard position stays.
  list.addEventListener('mouseleave', () => show(visible.find((t) => t.id === focusId) || savedTheme));

  return h('div.set-row.scheme-row',
    h('div.lbl', label, h('small', desc)),
    h('div.scheme-picker',
      h('div.scheme-picker-head', search, count),
      h('div.scheme-list-wrap', list, empty),
      h('div.scheme-preview', h('p.scheme-preview-cap', '效果预览'), mount)));
}
