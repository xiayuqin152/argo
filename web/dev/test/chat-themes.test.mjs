// Chat UI Markdown color schemes: catalog integrity, WCAG AA contrast across all
// 24 schemes, live CSS custom-property applier, Settings picker (IME, Escape,
// focusout, filter, reset focus, Command Palette disambiguation), boot & storage
// sanitization, and config import/export.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import {
  BUILTIN_CHAT_THEMES,
  CHAT_THEME_KEYS,
  CHAT_THEME_DEFAULTS,
  CHAT_THEME_TOKENS,
  CHAT_PREVIEW_SURFACES,
  chatThemesFor,
  chatThemeById,
  validChatTheme,
  chatThemeFor,
} from '../../js/chat-themes.js';
import {
  chatSchemeTitle,
  chatSwatchColors,
  filterChatThemes,
  chatSchemeBadge,
  chatThemeRow,
} from '../../js/chat-theme-settings.js';
import * as xfer from '../../js/config-transfer-model.js';
import { darkRoot, lightRoot, reader, mix, ratio } from './contrast-helpers.mjs';
import { createDOM } from './support/overlay-dom.mjs';

const HEX = /^#[0-9a-f]{6}$/i;

test('chat-themes catalog: well-formed, unique ids, paired dark/light modes and strict validation', () => {
  const dark = chatThemesFor('dark');
  const light = chatThemesFor('light');
  assert.ok(dark.length >= 10, `expected >= 10 dark schemes, got ${dark.length}`);
  assert.ok(light.length >= 10, `expected >= 10 light schemes, got ${light.length}`);
  assert.equal(dark.length + light.length, BUILTIN_CHAT_THEMES.length);

  const ids = new Set();
  for (const t of BUILTIN_CHAT_THEMES) {
    assert.ok(t.id && !ids.has(t.id), `duplicate or empty id: ${t.id}`);
    ids.add(t.id);
    assert.ok(t.name && t.note, `missing name/note on ${t.id}`);
    assert.ok(t.mode === 'dark' || t.mode === 'light', `invalid mode on ${t.id}`);
    for (const [prop] of CHAT_THEME_TOKENS) {
      assert.match(t[prop], HEX, `${t.id}.${prop} must be #rrggbb`);
    }
    assert.equal(chatThemeById(t.id), t);
    assert.equal(validChatTheme(t.id, t.mode), true);
    assert.equal(validChatTheme(t.id, t.mode === 'dark' ? 'light' : 'dark'), false, 'mode mismatch rejected');
  }

  assert.equal(chatThemeFor({ chatThemeDark: 'codex-coral', chatThemeLight: 'azure-bold-light' }, 'dark').id, 'codex-coral');
  assert.equal(chatThemeFor({ chatThemeDark: 'codex-coral', chatThemeLight: 'azure-bold-light' }, 'light').id, 'azure-bold-light');
  assert.equal(chatThemeFor({ chatThemeDark: 'codex-coral-light' }, 'dark').id, CHAT_THEME_DEFAULTS.dark, 'light id in dark slot falls back');
  assert.equal(chatThemeFor({ chatThemeLight: 'nope' }, 'light').id, CHAT_THEME_DEFAULTS.light, 'unknown id falls back');
  assert.deepEqual(CHAT_THEME_KEYS, { dark: 'chatThemeDark', light: 'chatThemeLight' });
});

test('chat-themes WCAG AA: all 24 dark & light schemes clear contrast on every Chat surface and team.css stays decoupled', () => {
  const darkTok = reader(darkRoot);
  const lightTok = reader(lightRoot, darkTok);

  // Dark default matches :root in app.css; light default matches theme-light.css.
  const defDark = chatThemeById(CHAT_THEME_DEFAULTS.dark);
  const defLight = chatThemeById(CHAT_THEME_DEFAULTS.light);
  for (const [prop, cssVar] of CHAT_THEME_TOKENS) {
    const name = cssVar.slice(2);
    assert.equal(darkTok(name).toLowerCase(), defDark[prop].toLowerCase(), `app.css --${name} must match default dark chat theme`);
    assert.equal(lightTok(name).toLowerCase(), defLight[prop].toLowerCase(), `theme-light.css --${name} must match default light chat theme`);
  }

  // Team UI uses dedicated --team-edit-fg token instead of leaking --chat-strong.
  const teamCss = fs.readFileSync(new URL('../../css/team.css', import.meta.url), 'utf8');
  assert.doesNotMatch(teamCss, /--chat-strong/, 'team.css must not borrow --chat-strong');
  assert.ok(ratio(darkTok('team-edit-fg'), darkTok('secondary')) >= 4.5);
  assert.ok(ratio(lightTok('team-edit-fg'), lightTok('secondary')) >= 4.5);

  // Dark contrast gate (mirrors contrast.test.mjs).
  const dSurface = darkTok('background');
  const dUser = darkTok('message-user-bg');
  const dSec = darkTok('secondary');
  const dCard = darkTok('card');
  const dCodeBg = mix(darkTok('foreground'), 0.07, dSec);
  const dUserCodeBg = mix(dSurface, 0.28, dUser);
  for (const t of chatThemesFor('dark')) {
    const quoteBg = mix(t.quoteBorder, 0.06, dCard);
    const codeHoverBg = mix(t.codeFg, 0.10, dSec);
    const userCodeHoverBg = mix(t.codeFg, 0.08, dCard);
    for (const [label, fg] of [['strong', t.strong], ['codeFg', t.codeFg], ['quoteFg', t.quoteFg], ['link', t.link]]) {
      assert.ok(ratio(fg, dSurface) >= 4.5, `${t.id}.${label} on surface = ${ratio(fg, dSurface).toFixed(2)}`);
      assert.ok(ratio(fg, dUser) >= 4.5, `${t.id}.${label} on user = ${ratio(fg, dUser).toFixed(2)}`);
      assert.ok(ratio(fg, quoteBg) >= 4.5, `${t.id}.${label} on quoteBg = ${ratio(fg, quoteBg).toFixed(2)}`);
    }
    assert.ok(ratio(t.codeFg, dCodeBg) >= 4.5, `${t.id}.codeFg on codeBg = ${ratio(t.codeFg, dCodeBg).toFixed(2)}`);
    assert.ok(ratio(t.codeFg, dUserCodeBg) >= 4.5, `${t.id}.codeFg on userCodeBg = ${ratio(t.codeFg, dUserCodeBg).toFixed(2)}`);
    assert.ok(ratio(t.codeFg, codeHoverBg) >= 4.5, `${t.id}.codeFg on codeHoverBg = ${ratio(t.codeFg, codeHoverBg).toFixed(2)}`);
    assert.ok(ratio(t.codeFg, userCodeHoverBg) >= 4.5, `${t.id}.codeFg on userCodeHoverBg = ${ratio(t.codeFg, userCodeHoverBg).toFixed(2)}`);
    assert.ok(ratio(t.link, dCodeBg) >= 4.5, `${t.id}.link on codeBg = ${ratio(t.link, dCodeBg).toFixed(2)}`);
    assert.ok(ratio(t.link, dUserCodeBg) >= 4.5, `${t.id}.link on userCodeBg = ${ratio(t.link, dUserCodeBg).toFixed(2)}`);
    assert.ok(ratio(t.quoteBorder, dSurface) >= 3, `${t.id}.quoteBorder on surface = ${ratio(t.quoteBorder, dSurface).toFixed(2)}`);
    assert.ok(ratio(t.quoteBorder, dUser) >= 3, `${t.id}.quoteBorder on user = ${ratio(t.quoteBorder, dUser).toFixed(2)}`);
    assert.ok(ratio(t.quoteBorder, quoteBg) >= 3, `${t.id}.quoteBorder on quoteBg = ${ratio(t.quoteBorder, quoteBg).toFixed(2)}`);
  }

  // Light contrast gate (mirrors contrast-light.test.mjs).
  const lSurface = lightTok('pane');
  const lUser = lightTok('message-user-bg');
  const lSec = lightTok('secondary');
  const lCard = lightTok('card');
  const lCodeBg = lSec;
  const lUserCodeBg = mix(lightTok('background'), 0.28, lUser);
  for (const t of chatThemesFor('light')) {
    const quoteBg = mix(t.quoteBorder, 0.06, lCard);
    const codeHoverBg = mix(t.codeFg, 0.10, lSec);
    const userCodeHoverBg = mix(t.codeFg, 0.08, lCard);
    for (const [label, fg] of [['strong', t.strong], ['codeFg', t.codeFg], ['quoteFg', t.quoteFg], ['link', t.link]]) {
      assert.ok(ratio(fg, lSurface) >= 4.5, `${t.id}.${label} on surface = ${ratio(fg, lSurface).toFixed(2)}`);
      assert.ok(ratio(fg, lUser) >= 4.5, `${t.id}.${label} on user = ${ratio(fg, lUser).toFixed(2)}`);
      assert.ok(ratio(fg, quoteBg) >= 4.5, `${t.id}.${label} on quoteBg = ${ratio(fg, quoteBg).toFixed(2)}`);
    }
    assert.ok(ratio(t.codeFg, lCodeBg) >= 4.5, `${t.id}.codeFg on codeBg = ${ratio(t.codeFg, lCodeBg).toFixed(2)}`);
    assert.ok(ratio(t.codeFg, lUserCodeBg) >= 4.5, `${t.id}.codeFg on userCodeBg = ${ratio(t.codeFg, lUserCodeBg).toFixed(2)}`);
    assert.ok(ratio(t.codeFg, codeHoverBg) >= 4.5, `${t.id}.codeFg on codeHoverBg = ${ratio(t.codeFg, codeHoverBg).toFixed(2)}`);
    assert.ok(ratio(t.codeFg, userCodeHoverBg) >= 4.5, `${t.id}.codeFg on userCodeHoverBg = ${ratio(t.codeFg, userCodeHoverBg).toFixed(2)}`);
    assert.ok(ratio(t.link, lCodeBg) >= 4.5, `${t.id}.link on codeBg = ${ratio(t.link, lCodeBg).toFixed(2)}`);
    assert.ok(ratio(t.link, lUserCodeBg) >= 4.5, `${t.id}.link on userCodeBg = ${ratio(t.link, lUserCodeBg).toFixed(2)}`);
    assert.ok(ratio(t.quoteBorder, lSurface) >= 3, `${t.id}.quoteBorder on surface = ${ratio(t.quoteBorder, lSurface).toFixed(2)}`);
    assert.ok(ratio(t.quoteBorder, lUser) >= 3, `${t.id}.quoteBorder on user = ${ratio(t.quoteBorder, lUser).toFixed(2)}`);
    assert.ok(ratio(t.quoteBorder, quoteBg) >= 3, `${t.id}.quoteBorder on quoteBg = ${ratio(t.quoteBorder, quoteBg).toFixed(2)}`);
  }
});

test('chat-theme-settings picker: diacritic search, IME guard, conditional Escape, focusout/filter preview reset, and commit', () => {
  const dom = createDOM();
  const prevDoc = globalThis.document;
  const prevNode = globalThis.Node;
  globalThis.document = dom.document;
  globalThis.Node = dom.Node;
  try {
    const s = { chatThemeDark: 'clean-neutral', chatThemeLight: 'clean-neutral-light' };
    const picked = [];
    const ui = { query: '', scroll: 0 };
    const row = chatThemeRow('dark', '暗色外观时用', '说明', s, () => picked.push(s.chatThemeDark), {
      inUse: true, ui, accessibleName: '暗色外观时的聊天配色',
    });
    dom.document.body.append(row);

    const opt = (id) => row.querySelector(`[data-key="chatThemeDark:${id}"]`);
    const previewStrong = () => row.querySelector('.chat-theme-preview strong')?.style?.color;
    const list = row.querySelector('.scheme-list');
    const search = row.querySelector('.scheme-search');

    assert.equal(search.id, 'scheme-search-chatThemeDark');
    assert.equal(search.getAttribute('aria-label'), '搜索暗色外观时的聊天配色');
    assert.equal(list.getAttribute('aria-label'), '暗色外观时的聊天配色');

    assert.equal(chatSchemeTitle(chatThemeById('codex-coral')).includes('Codex'), true);
    assert.deepEqual(chatSwatchColors(chatThemeById('clean-neutral')), [
      CHAT_PREVIEW_SURFACES.dark.surface, '#ffffff', '#e4e4e7', '#60a5fa', '#8a8a93',
    ]);
    assert.equal(chatSchemeBadge(chatThemeById('clean-neutral'), 'clean-neutral', true), '正在使用');
    assert.equal(chatSchemeBadge(chatThemeById('clean-neutral'), 'clean-neutral', false), '已选');
    assert.equal(chatSchemeBadge(chatThemeById('azure-bold'), 'clean-neutral', true), '');

    // Diacritic folding and hyphen/space normalization in filterChatThemes.
    assert.deepEqual(filterChatThemes(chatThemesFor('dark'), 'rose pine').map((t) => t.id), ['rose-pine']);
    assert.deepEqual(filterChatThemes(chatThemesFor('light'), 'rose pine dawn').map((t) => t.id), ['rose-pine-dawn']);
    assert.deepEqual(filterChatThemes(chatThemesFor('dark'), '---'), []);
    assert.ok(filterChatThemes(chatThemesFor('dark'), 'codex').some((t) => t.id === 'codex-coral'));
    assert.ok(filterChatThemes(chatThemesFor('dark'), '天蓝').some((t) => t.id === 'azure-bold'));

    // Default preview shows clean-neutral strong color.
    assert.equal(previewStrong(), '#ffffff');

    // Hovering another option previews live without saving; mouseleave restores.
    dom.dispatch(opt('codex-coral'), 'mouseenter');
    assert.equal(previewStrong(), '#f38ba8');
    assert.equal(s.chatThemeDark, 'clean-neutral');
    dom.dispatch(list, 'mouseleave');
    assert.equal(previewStrong(), '#ffffff');

    // Keyboard ArrowDown moves activeElement & preview without hardcoding catalog order;
    // Escape returns focus to saved option and restores preview; a second Escape on the
    // already-saved option does NOT preventDefault so Settings can close cleanly!
    opt('clean-neutral').focus();
    const downEv = dom.dispatch(opt('clean-neutral'), 'keydown', { key: 'ArrowDown' });
    assert.equal(downEv.defaultPrevented, true);
    const nextEl = dom.document.activeElement;
    assert.ok(nextEl && nextEl !== opt('clean-neutral'));
    const nextId = nextEl.dataset.key.split(':')[1];
    assert.equal(previewStrong(), chatThemeById(nextId).strong);
    assert.equal(s.chatThemeDark, 'clean-neutral');

    const escCancel = dom.dispatch(nextEl, 'keydown', { key: 'Escape' });
    assert.equal(escCancel.defaultPrevented, true);
    assert.equal(dom.document.activeElement, opt('clean-neutral'));
    assert.equal(previewStrong(), '#ffffff');

    const escIdle = dom.dispatch(opt('clean-neutral'), 'keydown', { key: 'Escape' });
    assert.equal(escIdle.defaultPrevented, false, 'second Escape on saved option must bubble to close Settings');

    // Tabbing / focusing out after ArrowDown reverts preview to savedTheme cleanly.
    dom.dispatch(opt('clean-neutral'), 'keydown', { key: 'ArrowDown' });
    assert.equal(previewStrong(), chatThemeById(nextId).strong);
    dom.dispatch(list, 'focusout', { relatedTarget: search });
    assert.equal(previewStrong(), '#ffffff');

    // Hover + filtering to 0 matches clears stale preview back to savedTheme.
    dom.dispatch(opt('codex-coral'), 'mouseenter');
    assert.equal(previewStrong(), '#f38ba8');
    search.value = 'zzz-no-match';
    dom.dispatch(search, 'input', { target: search });
    assert.equal(row.querySelectorAll('.scheme-opt').length, 0);
    assert.equal(previewStrong(), '#ffffff');

    // Escape clears non-empty search query; second Escape on empty search bubbles.
    const escQuery = dom.dispatch(search, 'keydown', { key: 'Escape' });
    assert.equal(escQuery.defaultPrevented, true);
    assert.equal(search.value, '');
    const escEmpty = dom.dispatch(search, 'keydown', { key: 'Escape' });
    assert.equal(escEmpty.defaultPrevented, false, 'Escape on empty search must bubble to close Settings');

    // IME composition Enter confirmation (WKWebView) keeps focus in search input;
    // subsequent deliberate Enter moves focus into the matching option list.
    search.focus();
    dom.dispatch(search, 'compositionstart');
    dom.dispatch(search, 'keydown', { key: 'Enter', keyCode: 229, isComposing: true });
    search.value = 'tokyo';
    dom.dispatch(search, 'compositionend', { target: search });
    const postImeEnter = dom.dispatch(search, 'keydown', { key: 'Enter', keyCode: 13, isComposing: false });
    assert.equal(dom.document.activeElement, search, 'post-composition Enter must not steal focus from search');
    assert.equal(postImeEnter.defaultPrevented, true);
    const imeEsc = dom.dispatch(search, 'keydown', { key: 'Escape', keyCode: 229, isComposing: false });
    assert.equal(search.value, 'tokyo', 'keyCode 229 Escape must not clear search');
    assert.equal(imeEsc.defaultPrevented, false);
    const deliberateEnter = dom.dispatch(search, 'keydown', { key: 'Enter', keyCode: 13, isComposing: false });
    assert.equal(deliberateEnter.defaultPrevented, true);
    assert.equal(dom.document.activeElement.dataset.key, 'chatThemeDark:tokyo-night');

    // Clicking commits the selection.
    opt('tokyo-night').click();
    assert.equal(s.chatThemeDark, 'tokyo-night');
    assert.deepEqual(picked, ['tokyo-night']);
    assert.equal(previewStrong(), chatThemeById('tokyo-night').strong);
  } finally {
    globalThis.document = prevDoc;
    globalThis.Node = prevNode;
  }
});

test('chat-themes config-transfer: validates dark/light slots independently and applies clean plans', () => {
  for (const key of ['chatThemeDark', 'chatThemeLight']) assert.ok(xfer.PAGE_SETTINGS[key], key);
  const ok = (k, v) => xfer.PAGE_SETTINGS[k].ok(v);
  assert.equal(ok('chatThemeDark', 'azure-bold'), true);
  assert.equal(ok('chatThemeDark', 'azure-bold-light'), false, 'light chat scheme rejected in dark slot');
  assert.equal(ok('chatThemeLight', 'codex-coral-light'), true);
  assert.equal(ok('chatThemeLight', 'codex-coral'), false, 'dark chat scheme rejected in light slot');
  assert.equal(ok('chatThemeLight', 'unknown-id'), false);

  const plan = xfer.planPage(
    xfer.pageEntries({ chatThemeDark: 'codex-coral', chatThemeLight: 'catppuccin-latte' }),
    xfer.pageEntries({ chatThemeDark: 'clean-neutral', chatThemeLight: 'clean-neutral-light' }),
  );
  const applied = xfer.applyPage(plan, xfer.chosen(plan, true), {
    chatThemeDark: 'clean-neutral', chatThemeLight: 'clean-neutral-light', termThemeDark: 'argo-dark',
  });
  assert.deepEqual(applied.settings, {
    chatThemeDark: 'codex-coral', chatThemeLight: 'catppuccin-latte', termThemeDark: 'argo-dark',
  });
});

test('chat-scheme runtime, settings Command Palette disambiguation, reset focus, storage sanitization, and boot check', async () => {
  const {
    El, all, records, windowListeners, app, settings, bus, control, checked, openPage, closePage, saved, settle,
  } = await import('./support/settings-fixture.mjs');
  const { initChatScheme } = await import('../../js/chat-scheme.js');
  const { initAppearance } = await import('../../js/appearance.js');

  const origQsa = El.prototype.querySelectorAll;
  const origQs = El.prototype.querySelector;
  const origFocus = El.prototype.focus;
  El.prototype.querySelectorAll = function (selector) {
    const nodes = all(this).filter((n) => n !== this);
    if (selector === '.set-row') return nodes.filter((n) => n.classList.contains('set-row'));
    if (selector === '.lbl') return nodes.filter((n) => n.classList.contains('lbl'));
    if (selector === 'small') return nodes.filter((n) => n.tagName === 'SMALL');
    if (selector === '[data-key]') return nodes.filter((n) => n.dataset.key);
    if (selector === '[id]') return nodes.filter((n) => n.id);
    if (selector === '[data-key]:not(.set-reset)') return nodes.filter((n) => n.dataset.key && !n.classList.contains('set-reset'));
    if (selector === '.set-changed, .set-reset, .set-reset-slot, .set-read-err') {
      return nodes.filter((n) => ['set-changed', 'set-reset', 'set-reset-slot', 'set-read-err'].some((key) => n.classList.contains(key)));
    }
    return origQsa.call(this, selector);
  };
  El.prototype.querySelector = function (selector) { return this.querySelectorAll(selector)[0] || origQs.call(this, selector); };
  // Enforce realistic focusability: non-focusable <div> without tabindex cannot take focus!
  El.prototype.focus = function () {
    const nativeFocusable = ['BUTTON', 'INPUT', 'SELECT', 'TEXTAREA', 'A'].includes(this.tagName);
    if (!nativeFocusable && !this.hasAttribute?.('tabindex')) return;
    return origFocus.call(this);
  };

  const rootVars = new Map();
  const root = document.documentElement;
  const origStyle = root.style;
  root.style = {
    ...origStyle,
    setProperty(k, v) { rootVars.set(k, v); },
    getPropertyValue(k) { return rootVars.get(k) || ''; },
  };
  const stopApp = initAppearance();
  const stopChat = initChatScheme();
  const events = [];
  const off = bus.on('chat-scheme', (s) => events.push(s.id));
  const host = await openPage();
  const savedRecordBeforeBootTest = records.get('loom.settings');
  try {
    // 1) Command Palette titles are distinct for all 4 Chat vs Terminal color scheme rows.
    const cmds = settings.settingCommands();
    const titles = cmds.filter((c) => c.category === '设置 · 外观').map((c) => c.title);
    for (const want of ['设置：暗色外观时的聊天配色', '设置：亮色外观时的聊天配色', '设置：暗色外观时的终端配色', '设置：亮色外观时的终端配色']) {
      assert.equal(titles.filter((t) => t === want).length, 1, `expected unique Command Palette entry ${want}, got ${JSON.stringify(titles)}`);
    }

    // 2) Initial default dark scheme applied.
    assert.equal(rootVars.get('--chat-strong'), '#ffffff');
    assert.equal(rootVars.get('--chat-code-fg'), '#e4e4e7');
    assert.equal(root.getAttribute('data-chat-theme'), 'clean-neutral');

    // 3) Picking a dark chat scheme updates settings, localStorage, and :root CSS vars live.
    control(host, 'chatThemeDark:azure-bold').click();
    assert.equal(saved().chatThemeDark, 'azure-bold');
    assert.equal(rootVars.get('--chat-strong'), '#7dd3fc');
    assert.equal(rootVars.get('--chat-code-fg'), '#e4e4e7');
    assert.equal(root.getAttribute('data-chat-theme'), 'azure-bold');
    assert.equal(events.at(-1), 'azure-bold');

    // 4) Switching UI appearance to light switches to light chat theme slot without touching dark slot.
    control(host, 'uiAppearance:light').click();
    assert.equal(root.getAttribute('data-chat-theme'), 'clean-neutral-light');
    assert.equal(rootVars.get('--chat-strong'), '#09090b');

    // 5) Picking a light chat scheme updates live too.
    control(host, 'chatThemeLight:codex-coral-light').click();
    assert.equal(saved().chatThemeLight, 'codex-coral-light');
    assert.equal(rootVars.get('--chat-strong'), '#a8153d');
    assert.equal(root.getAttribute('data-chat-theme'), 'codex-coral-light');

    // 6) Cross-window storage sync sanitizes invalid/mode-mismatched values (no false 已改 / reset button).
    control(host, 'uiAppearance:dark').click();
    const badText = JSON.stringify({ ...saved(), chatThemeDark: 'codex-coral-light' });
    records.set('loom.settings', badText);
    for (const fn of windowListeners.get('storage') || []) fn({ key: 'loom.settings', newValue: badText });
    assert.equal(app.settings.chatThemeDark, 'clean-neutral', 'mode-mismatched external value sanitized to default');
    assert.equal(checked(host, 'chatThemeDark'), 'chatThemeDark:clean-neutral');
    assert.equal(all(host).some((n) => n.dataset?.key === 'reset:chatThemeDark'), false, 'no bogus reset button for sanitized default');

    // Valid external update propagates cleanly.
    const nextText = JSON.stringify({ ...saved(), chatThemeDark: 'champagne-gold' });
    records.set('loom.settings', nextText);
    for (const fn of windowListeners.get('storage') || []) fn({ key: 'loom.settings', newValue: nextText });
    assert.equal(app.settings.chatThemeDark, 'champagne-gold');
    assert.equal(checked(host, 'chatThemeDark'), 'chatThemeDark:champagne-gold');
    assert.equal(rootVars.get('--chat-strong'), '#f2c97d');

    // 7) Clicking reset:chatThemeDark restores default AND moves focus to the real focusable default radio button!
    const resetBtn = control(host, 'reset:chatThemeDark');
    resetBtn.focus();
    resetBtn.click();
    await settle();
    assert.equal(app.settings.chatThemeDark, 'clean-neutral');
    assert.equal(rootVars.get('--chat-strong'), '#ffffff');
    assert.equal(document.activeElement, control(host, 'chatThemeDark:clean-neutral'), 'reset focus lands on default radio button, not non-focusable div or body');

    // 8) Mid-typing in Chat theme search survives host-settings events without losing focus.
    const searchEl = all(host).find((n) => n.id === 'scheme-search-chatThemeDark');
    assert.ok(searchEl, 'scheme-search-chatThemeDark exists');
    searchEl.focus();
    bus.emit('host-settings', { group: 'agent' });
    await settle();
    assert.equal(document.activeElement, searchEl, 'host-settings render must not steal focus from Chat theme search input');

    // 9) Behavioral boot sanitization tests via fresh state.js module imports.
    records.set('loom.settings', JSON.stringify({ chatThemeDark: 'codex-coral-light', chatThemeLight: 'bogus-id' }));
    const badBoot = await import('../../js/state.js?chat-boot-bad');
    assert.equal(badBoot.app.settings.chatThemeDark, 'clean-neutral');
    assert.equal(badBoot.app.settings.chatThemeLight, 'clean-neutral-light');

    records.set('loom.settings', JSON.stringify({ chatThemeDark: 'codex-coral', chatThemeLight: 'rose-pine-dawn' }));
    const goodBoot = await import('../../js/state.js?chat-boot-good');
    assert.equal(goodBoot.app.settings.chatThemeDark, 'codex-coral');
    assert.equal(goodBoot.app.settings.chatThemeLight, 'rose-pine-dawn');

    // 10) main.js boots initChatScheme after initAppearance and before frame creation.
    const mainSrc = fs.readFileSync(new URL('../../js/main.js', import.meta.url), 'utf8');
    const iAppear = mainSrc.indexOf('initAppearance();');
    const iChat = mainSrc.indexOf('initChatScheme();');
    const iTitlebar = mainSrc.indexOf("h('div#titlebar'");
    assert.ok(iAppear >= 0 && iChat > iAppear && iChat < iTitlebar, 'initChatScheme runs after initAppearance and before frame mount');
  } finally {
    records.set('loom.settings', savedRecordBeforeBootTest);
    off();
    stopChat();
    stopApp();
    root.style = origStyle;
    El.prototype.querySelectorAll = origQsa;
    El.prototype.querySelector = origQs;
    El.prototype.focus = origFocus;
    await closePage(host);
  }
});
