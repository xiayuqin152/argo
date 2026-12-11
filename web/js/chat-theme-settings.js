// 设置 › 外观 › 聊天配色: one picker per appearance, decoupled from terminal
// schemes. Each option shows the Chat canvas and its four emphasis accents
// (bold, inline code, link, blockquote); hovering or arrowing live-previews
// a realistic Chat Markdown card beside the list; click or Enter saves and
// updates every open Chat pane immediately; Esc cancels preview (or closes
// Settings when already idle).
import { h, put } from './util.js';
import { createImeGuard, bindImeGuard, isImeOwned } from './ime.js';
import { CHAT_PREVIEW_SURFACES, CHAT_THEME_DEFAULTS, CHAT_THEME_KEYS, chatThemesFor } from './chat-themes.js';

export const chatSchemeTitle = (t) => `${t.name} · ${t.note}`;

export function chatSwatchColors(t) {
  const s = CHAT_PREVIEW_SURFACES[t.mode] || CHAT_PREVIEW_SURFACES.dark;
  return [s.surface, t.strong, t.codeFg, t.link, t.quoteBorder];
}

// "Aa" in the scheme's bold color on its Chat canvas, followed by four color
// bars: bold, inline code, link, blockquote border.
export function chatSchemeSwatch(t) {
  const s = CHAT_PREVIEW_SURFACES[t.mode] || CHAT_PREVIEW_SURFACES.dark;
  return h('span.scheme-swatch.chat-swatch', {
    'aria-hidden': 'true',
    style: { background: s.surface, color: t.strong },
  },
  'Aa',
  h('i', { style: { background: t.strong } }),
  h('i', { style: { background: t.codeFg } }),
  h('i', { style: { background: t.link } }),
  h('i', { style: { background: t.quoteBorder } }));
}

const foldSearch = (s) => String(s || '')
  .normalize('NFD')
  .replace(/[̀-ͯ]/g, '')
  .toLowerCase()
  .replace(/[-_\s]+/g, ' ')
  .trim();

export function filterChatThemes(options, query) {
  const raw = String(query || '').trim().toLowerCase();
  if (!raw) return options.slice();
  const q = foldSearch(raw);
  return options.filter((t) => {
    const name = t.name.toLowerCase();
    const note = t.note ? t.note.toLowerCase() : '';
    if (name.includes(raw) || t.id.includes(raw) || note.includes(raw)) return true;
    return Boolean(q) && (
      foldSearch(t.name).includes(q)
      || foldSearch(t.id).includes(q)
      || (t.note && foldSearch(t.note).includes(q))
    );
  });
}

export function chatSchemeBadge(t, savedId, inUse) {
  if (t.id !== savedId) return '';
  return inUse ? '正在使用' : '已选';
}

// A compact, realistic Chat Markdown reply rendered in the previewed scheme's
// own colors on its intended dark/light canvas (decorative; skipped by light-
// appearance contrast scanners just like term-theme-preview).
export function chatSchemePreview(t) {
  const s = CHAT_PREVIEW_SURFACES[t.mode] || CHAT_PREVIEW_SURFACES.dark;
  const codeStyle = {
    color: t.codeFg,
    background: s.codeBg,
    borderColor: s.codeBorder,
  };
  const linkStyle = {
    color: t.link,
    textDecorationColor: t.link,
  };
  const quoteStyle = {
    borderLeftColor: t.quoteBorder,
    background: s.card,
    color: t.quoteFg,
  };
  return h('div.chat-theme-preview', {
    'aria-hidden': 'true',
    'data-scan-skip': '',
    style: { background: s.surface, color: s.foreground },
  },
  h('p.chat-preview-p',
    '已完成 ',
    h('strong', { style: { color: t.strong } }, '双区配置核查'),
    ' 并更新 ',
    h('code.chat-preview-code', { style: codeStyle }, 'quota_v2'),
    '（含 ',
    h('strong', { style: { color: t.strong } }, '84 条'),
    ' 规则）：'),
  h('p.chat-preview-p',
    h('strong', { style: { color: t.strong } }, '文档链接'),
    '：',
    h('span.chat-preview-link', { style: linkStyle }, 'https://docs.example.com/wiki/spec')),
  h('p.chat-preview-p',
    h('strong', { style: { color: t.strong } }, '关键参数'),
    '：',
    h('code.chat-preview-code', { style: codeStyle }, 'enable_stage2: false'),
    ' · ',
    h('code.chat-preview-code', { style: codeStyle }, 'max_cids=610')),
  h('div.chat-preview-quote', { style: quoteStyle }, '注：已与线上监控打点交叉复核，结果一致。'),
  h('div.chat-preview-note', { style: { color: s.muted } }, t.note));
}

export function chatThemeRow(mode, label, desc, s, onChange, { inUse = false, ui = null, accessibleName = label } = {}) {
  const key = CHAT_THEME_KEYS[mode];
  const options = chatThemesFor(mode);
  const fallback = options.find((t) => t.id === CHAT_THEME_DEFAULTS[mode]) || options[0];
  let savedTheme = options.find((t) => t.id === s[key]) || fallback;
  let query = String(ui?.query || '');
  let visible = filterChatThemes(options, query);
  let focusId = visible.some((t) => t.id === savedTheme.id) ? savedTheme.id : null;
  let previewTheme = savedTheme;
  const nodes = new Map();

  const searchIme = createImeGuard();
  const search = h(`input.scheme-search#scheme-search-${key}`, {
    type: 'text', placeholder: '按名字或风格搜索配色', 'aria-label': `搜索${accessibleName}`, spellcheck: 'false', autocomplete: 'off',
  });
  bindImeGuard(search, searchIme);
  search.addEventListener('input', (e) => {
    if (!e.isComposing && !searchIme.composing) applyQuery(e.target.value);
  });
  search.addEventListener('compositionend', (e) => applyQuery(e.target.value));
  search.addEventListener('keydown', (e) => {
    if (searchIme.ownsKeyDown(e)) {
      if (e.key === 'Escape') e.stopPropagation();
      return;
    }
    if (e.key === 'ArrowDown' || e.key === 'Enter') {
      if (!visible.length) return;
      e.preventDefault();
      const first = visible.find((t) => t.id === focusId) || visible[0];
      focusOption(first);
      show(first);
    } else if (e.key === 'Escape') {
      if (search.value) { e.preventDefault(); applyQuery(''); return; }
      if (previewTheme !== savedTheme) { e.preventDefault(); cancel(); }
    }
  });
  search.value = query;
  const count = h('span.scheme-count', { role: 'status' });
  const list = h('div.scheme-list', { role: 'radiogroup', 'aria-label': accessibleName, dataset: { key } });
  const empty = h('p.scheme-empty', { hidden: true }, '没有匹配的聊天配色');
  const mount = h('div.scheme-preview-body');

  const tabId = () => (visible.some((t) => t.id === focusId) ? focusId
    : visible.some((t) => t.id === savedTheme.id) ? savedTheme.id : visible[0]?.id);
  const syncRovingTabIndex = (activeId) => {
    for (const [id, n] of nodes) n.tabIndex = id === activeId ? 0 : -1;
  };
  const optionNode = (t) => {
    const checked = t.id === savedTheme.id;
    const badge = chatSchemeBadge(t, savedTheme.id, inUse);
    return h('button.scheme-opt', {
      type: 'button', role: 'radio', 'aria-checked': checked ? 'true' : 'false',
      tabindex: t.id === tabId() ? '0' : '-1',
      title: chatSchemeTitle(t), dataset: { key: `${key}:${t.id}` },
      onmouseenter: () => show(t),
      onfocus: () => {
        focusId = t.id;
        syncRovingTabIndex(t.id);
        show(t);
      },
      onclick: () => pick(t),
      onkeydown: (e) => onKey(e, t),
    }, chatSchemeSwatch(t), h('span.scheme-name', t.name), badge ? h('span.scheme-badge', badge) : null);
  };

  function show(t) {
    if (previewTheme === t) return;
    previewTheme = t;
    paintPreview();
  }
  function paintPreview() {
    put(mount, chatSchemePreview(previewTheme));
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
    if (search.value !== query) search.value = query;
    visible = filterChatThemes(options, query);
    if (!focusId || !visible.some((t) => t.id === focusId)) focusId = visible.some((t) => t.id === savedTheme.id) ? savedTheme.id : null;
    paintList();
    if (!list.contains?.(document.activeElement) || !visible.some((t) => t.id === previewTheme.id)) {
      show(savedTheme);
    }
    if (ui) { ui.query = query; ui.scroll = 0; }
    list.scrollTop = 0;
  }
  function focusOption(t) {
    focusId = t.id;
    const node = nodes.get(t.id);
    if (!node) return;
    syncRovingTabIndex(t.id);
    node.focus();
  }
  function move(e, step) {
    e.preventDefault();
    if (!visible.length) return;
    const source = e.currentTarget?.dataset?.key;
    let i = visible.findIndex((t) => t.id === focusId);
    if (i < 0 && source) i = visible.findIndex((t) => `${key}:${t.id}` === source);
    const from = i < 0 ? (step > 0 ? -1 : 0) : i;
    const next = visible[(from + step + visible.length) % visible.length];
    focusOption(next);
    show(next);
  }
  function onKey(e, t) {
    if (isImeOwned(e)) return;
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
        e.preventDefault();
        cancel();
      }
    }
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
  const restoreScroll = () => { if (ui?.scroll) list.scrollTop = ui.scroll; };
  restoreScroll();
  if (typeof requestAnimationFrame === 'function') requestAnimationFrame(restoreScroll);
  list.addEventListener('scroll', () => { if (ui) ui.scroll = list.scrollTop; });
  list.addEventListener('focusout', (e) => {
    if (e?.relatedTarget && list.contains?.(e.relatedTarget)) return;
    focusId = visible.some((t) => t.id === savedTheme.id) ? savedTheme.id : null;
    syncRovingTabIndex(tabId());
    show(savedTheme);
  });
  list.addEventListener('mouseleave', () => {
    const focused = list.contains?.(document.activeElement) ? visible.find((t) => t.id === focusId) : null;
    show(focused || savedTheme);
  });

  return h('div.set-row.scheme-row',
    h('div.lbl', label, h('small', desc)),
    h('div.scheme-picker',
      h('div.scheme-picker-head', search, count),
      h('div.scheme-list-wrap', list, empty),
      h('div.scheme-preview', h('p.scheme-preview-cap', '效果预览'), mount)));
}
