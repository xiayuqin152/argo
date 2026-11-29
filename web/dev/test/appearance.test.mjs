// 界面外观: the rule, the blocking boot script that repeats it for the first
// paint, the page module that applies it live and tells the Mac shell, and
// the settings that carry it (defaults, validation, export/import).
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { APPEARANCES, DEFAULT_APPEARANCE, validAppearance, resolveAppearance } from '../../js/appearance-model.js';
import * as xfer from '../../js/config-transfer-model.js';

const JS = path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'js');

test('the rule: dark and light are themselves, system follows the OS, anything else is dark', () => {
  assert.deepEqual(APPEARANCES, ['dark', 'light', 'system']);
  assert.equal(DEFAULT_APPEARANCE, 'dark');
  assert.equal(resolveAppearance('dark', false), 'dark');
  assert.equal(resolveAppearance('dark', true), 'dark');
  assert.equal(resolveAppearance('light', true), 'light');
  assert.equal(resolveAppearance('light', false), 'light');
  assert.equal(resolveAppearance('system', true), 'dark');
  assert.equal(resolveAppearance('system', false), 'light');
  for (const bad of [undefined, null, '', 'auto', 'Light', 1]) assert.equal(resolveAppearance(bad, false), 'dark', String(bad));
  assert.equal(validAppearance('system'), true);
  assert.equal(validAppearance('auto'), false);
});

// Runs the classic boot script against a fake page and reports what it set.
function boot({ stored, mirror, osDark = true, hasMatchMedia = true }) {
  const root = { attrs: {}, setAttribute(k, v) { this.attrs[k] = v; } };
  const meta = { attrs: { content: 'dark' }, setAttribute(k, v) { this.attrs[k] = v; } };
  const sandbox = {
    localStorage: { getItem: (k) => (k === 'loom.settings' && stored !== undefined ? stored : null) },
    document: { documentElement: root, querySelector: (sel) => (sel === 'meta[name="color-scheme"]' ? meta : null) },
  };
  sandbox.window = sandbox;
  if (mirror !== undefined) sandbox.loomNative = { pageState: { keys: { 'loom.settings': { at: 1, value: mirror } } } };
  if (hasMatchMedia) { sandbox.matchMedia = (q) => ({ matches: q === '(prefers-color-scheme: dark)' && osDark }); }
  vm.runInNewContext(fs.readFileSync(path.join(JS, 'appearance-boot.js'), 'utf8'), sandbox);
  return { theme: root.attrs['data-theme'], meta: meta.attrs.content };
}

test('the boot script gives the same answer as the model for every setting and OS', () => {
  for (const setting of [...APPEARANCES, undefined, 'auto']) {
    for (const osDark of [true, false]) {
      const stored = setting === undefined ? '{}' : JSON.stringify({ uiAppearance: setting });
      const got = boot({ stored, osDark });
      const want = resolveAppearance(setting, osDark);
      assert.deepEqual(got, { theme: want, meta: want }, `${setting} / os ${osDark ? 'dark' : 'light'}`);
    }
  }
});

test('the boot script: no record, an unreadable one, and the Mac shell mirror', () => {
  assert.equal(boot({ stored: undefined }).theme, 'dark', 'first run');
  assert.equal(boot({ stored: '{not json' }).theme, 'dark', 'unreadable settings run on the defaults');
  assert.equal(boot({ stored: 'null' }).theme, 'dark');
  // A new tunnel port starts with empty storage; the shell injects its copy.
  assert.equal(boot({ stored: undefined, mirror: JSON.stringify({ uiAppearance: 'light' }) }).theme, 'light');
  assert.equal(boot({ stored: undefined, mirror: JSON.stringify({ uiAppearance: 'system' }), osDark: false }).theme, 'light');
  assert.equal(boot({ stored: JSON.stringify({ uiAppearance: 'dark' }), mirror: JSON.stringify({ uiAppearance: 'light' }) }).theme, 'dark', 'local storage wins');
  assert.equal(boot({ stored: JSON.stringify({ uiAppearance: 'system' }), hasMatchMedia: false }).theme, 'light', 'no matchMedia: not dark by itself');
});

test('index.html loads the boot script before any stylesheet and starts dark', () => {
  const html = fs.readFileSync(path.join(JS, '..', 'index.html'), 'utf8');
  assert.match(html, /<html [^>]*data-theme="dark"/);
  assert.ok(html.indexOf('/js/appearance-boot.js') > 0 && html.indexOf('/js/appearance-boot.js') < html.indexOf('rel="stylesheet"'), 'blocking script ahead of the stylesheets');
  assert.doesNotMatch(html, /<script[^>]*appearance-boot[^>]*(module|defer|async)/);
  assert.ok(html.indexOf('/css/theme-light.css') > html.indexOf('/css/app.css'));
});

test('settings carry the appearance and the two terminal schemes through export and import', () => {
  for (const key of ['uiAppearance', 'termThemeDark', 'termThemeLight']) assert.ok(xfer.PAGE_SETTINGS[key], key);
  const ok = (key, v) => xfer.PAGE_SETTINGS[key].ok(v);
  assert.equal(ok('uiAppearance', 'system'), true);
  assert.equal(ok('uiAppearance', 'auto'), false);
  assert.equal(ok('termThemeDark', 'dracula'), true);
  assert.equal(ok('termThemeDark', 'github-light'), false, 'a light scheme does not fit the dark slot');
  assert.equal(ok('termThemeLight', 'github-light'), true);
  assert.equal(ok('termThemeLight', 'nope'), false);
  const plan = xfer.planPage(
    xfer.pageEntries({ uiAppearance: 'light', termThemeDark: 'nord', termThemeLight: 'solarized-light' }),
    xfer.pageEntries({ uiAppearance: 'dark', termThemeDark: 'argo-dark', termThemeLight: 'argo-light' }));
  assert.deepEqual(plan.map((x) => x.status), ['differs', 'differs', 'differs']);
  const applied = xfer.applyPage(plan, xfer.chosen(plan, true), { uiAppearance: 'dark', termThemeDark: 'argo-dark', termThemeLight: 'argo-light', termMinContrast: false });
  assert.deepEqual(applied.settings, { uiAppearance: 'light', termThemeDark: 'nord', termThemeLight: 'solarized-light', termMinContrast: false });
  const bad = xfer.planPage(xfer.pageEntries({ uiAppearance: 'sepia', termThemeDark: 'light-only' }), []);
  assert.deepEqual(bad.map((x) => x.status), ['skipped', 'skipped']);
});

// state.js and appearance.js need a page: one fake page with the Mac shell
// bridge for the rest of this file (node runs each test file in its own process).
const A = 'aaaaaaaa-0000-4000-8000-000000000001';
const data = new Map();
const sent = [], attrs = {}, metaAttrs = { content: 'dark' }, mqListeners = new Set();
const media = { matches: true, addEventListener: (_e, fn) => mqListeners.add(fn) };
const flip = (dark) => { media.matches = dark; for (const fn of mqListeners) fn(); };
const storage = { getItem: (k) => (data.has(k) ? data.get(k) : null), setItem: (k, v) => data.set(k, String(v)), removeItem: (k) => data.delete(k) };
globalThis.localStorage = storage;
globalThis.matchMedia = () => media;
globalThis.window = {
  localStorage: storage, addEventListener: () => {}, loomNative: { hostID: A },
  loom: { shell: { build: 1, caps: ['appearance'] } },
  webkit: { messageHandlers: { loom: { postMessage: (m) => sent.push(m) } } },
};
globalThis.document = {
  addEventListener: () => {}, hidden: false, visibilityState: 'visible', getElementById: () => null,
  documentElement: { setAttribute: (k, v) => { attrs[k] = v; }, classList: { add() {}, remove() {} }, style: { setProperty() {} } },
  querySelector: (sel) => (sel === 'meta[name="color-scheme"]' ? { setAttribute: (k, v) => { metaAttrs[k] = v; } } : null),
};

// state.js reads the stored settings once when it loads: a fresh copy per case.
let copies = 0;
const bootSettings = async (settings) => {
  data.clear();
  if (settings) data.set('loom.settings', JSON.stringify(settings));
  return (await import(`../../js/state.js?boot${++copies}`)).app.settings;
};

test('boot validation: upgrading users stay dark with the Argo default schemes; bad values fall back', async () => {
  const upgraded = await bootSettings({ termFont: 15 });
  assert.deepEqual([upgraded.uiAppearance, upgraded.termThemeDark, upgraded.termThemeLight, upgraded.browserDarkMode], ['dark', 'argo-dark', 'argo-light', 'app']);
  const bad = await bootSettings({ uiAppearance: 'sepia', termThemeDark: 'github-light', termThemeLight: 'dracula', browserDarkMode: 'force' });
  assert.deepEqual([bad.uiAppearance, bad.termThemeDark, bad.termThemeLight, bad.browserDarkMode], ['dark', 'argo-dark', 'argo-light', 'app'], 'the old force reads as 跟随 Argo 外观');
  const kept = await bootSettings({ uiAppearance: 'system', termThemeDark: 'nord', termThemeLight: 'github-light', browserDarkMode: 'dark' });
  assert.deepEqual([kept.uiAppearance, kept.termThemeDark, kept.termThemeLight, kept.browserDarkMode], ['system', 'nord', 'github-light', 'dark']);
  const fresh = await bootSettings(null);
  assert.equal(fresh.uiAppearance, DEFAULT_APPEARANCE);
});

test('applying the appearance: attribute, meta, one event per change, the shell told once per setting', async () => {
  data.clear();
  data.set('loom.settings', JSON.stringify({ uiAppearance: 'light' }));
  const { app } = await import('../../js/state.js');
  const { bus } = await import('../../js/util.js');
  const mod = await import('../../js/appearance.js');
  const seen = [];
  bus.on('appearance', (a) => seen.push(a));
  mod.initAppearance();
  assert.equal(attrs['data-theme'], 'light');
  assert.equal(metaAttrs.content, 'light');
  assert.deepEqual(sent, [{ type: 'appearance', hostID: A, mode: 'light', persist: true }]);
  mod.applyAppearance();
  assert.equal(sent.length, 1, 'an unchanged setting is not posted again');
  assert.deepEqual(seen, ['light'], 'one event for the first paint, none for a repeat');
  app.settings.uiAppearance = 'system';
  mod.applyAppearance();
  assert.deepEqual(sent.at(-1), { type: 'appearance', hostID: A, mode: 'system', persist: true });
  assert.equal(attrs['data-theme'], 'dark', 'system with a dark OS');
  flip(false);
  assert.equal(attrs['data-theme'], 'light', 'the OS flipped: no reload');
  assert.equal(metaAttrs.content, 'light');
  assert.equal(mod.effectiveAppearance(), 'light');
  assert.equal(sent.length, 2, 'following the OS needs no message: the shell keeps NSAppearance on system');
  assert.deepEqual(seen, ['light', 'dark', 'light']);
  app.settings.uiAppearance = 'dark';
  mod.applyAppearance();
  assert.equal(attrs['data-theme'], 'dark');
  assert.deepEqual(sent.at(-1), { type: 'appearance', hostID: A, mode: 'dark', persist: true });
});

test('a shell without the appearance capability is not sent a message it ignores', async () => {
  const { app } = await import('../../js/state.js');
  const mod = await import('../../js/appearance.js');
  const before = sent.length;
  window.loom.shell.caps = ['browser.dark.appearance'];
  app.settings.uiAppearance = 'light';
  mod.applyAppearance();
  assert.equal(attrs['data-theme'], 'light', 'the page itself still follows the setting');
  assert.equal(sent.length, before);
  window.loom.shell.caps = ['appearance'];
});

test('an unreadable settings record never overwrites the shell cache', async () => {
  const { app } = await import('../../js/state.js');
  const { store } = await import('../../js/util.js');
  const mod = await import('../../js/appearance.js');
  app.settings.uiAppearance = 'system';
  data.set('loom.settings', '{broken');
  store.get('loom.settings', {});
  mod.applyAppearance();
  assert.equal(sent.at(-1).mode, 'system');
  assert.equal(sent.at(-1).persist, false);
});
