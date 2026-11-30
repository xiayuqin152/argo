import test from 'node:test';
import assert from 'node:assert/strict';
import { BROWSER_DARK_MODES, DEFAULT_BROWSER_DARK_MODE, browserDarkMigrate, browserDarkMode, browserDarkHost, browserDarkSite, validBrowserDarkExceptions, browserDarkExceptionItem } from '../../js/browser-dark-model.js';
import * as xfer from '../../js/config-transfer-model.js';

test('网页暗色 follows Argo\'s appearance by default; the old force is read as that default', () => {
  assert.deepEqual(BROWSER_DARK_MODES, ['app', 'dark', 'site']);
  assert.equal(DEFAULT_BROWSER_DARK_MODE, 'app');
  for (const mode of BROWSER_DARK_MODES) assert.equal(browserDarkMode(mode), mode);
  // Before the light appearance existed `force` was the only darkening mode and the window was always dark.
  assert.equal(browserDarkMigrate('force'), 'app');
  assert.equal(browserDarkMode('force'), 'app');
  for (const bad of [undefined, null, '', 'Dark', 'auto', 1]) assert.equal(browserDarkMode(bad), 'app', String(bad));
});

test('sites are normalized HTTP(S) hostnames', () => {
  assert.equal(browserDarkSite('HTTPS://Coral.Example.Com:8443/map?x=1'), 'coral.example.com');
  assert.equal(browserDarkSite('http://127.0.0.1:8080/table'), '127.0.0.1');
  for (const bad of ['file:///tmp/a.html', 'about:blank', 'not a url', '']) assert.equal(browserDarkSite(bad), null, bad);
  for (const bad of ['Coral.corp.example', 'coral.example.com:443', 'https://coral.example.com', 'coral.example.com/a', '*.example.com']) assert.equal(browserDarkHost(bad), null, bad);
});

test('site exceptions are bounded, portable settings rather than URL patterns', () => {
  assert.equal(validBrowserDarkExceptions([]), true);
  assert.equal(validBrowserDarkExceptions(['coral.example.com', 'example.com']), true);
  assert.equal(validBrowserDarkExceptions(['Coral.corp.example']), false);
  assert.equal(validBrowserDarkExceptions(['coral.example.com', 1]), false);
  assert.equal(validBrowserDarkExceptions('coral.example.com'), false);
  assert.equal(validBrowserDarkExceptions(new Array(1001).fill('example.com')), false);
});

test('page menu is a per-site exception and follows the global mode', () => {
  const app = { browserDarkMode: 'app', browserDarkExceptions: ['coral.example.com'] };
  const expected = {
    label: '此站点不强制暗色', sub: 'coral.example.com', checked: true, disabled: false,
    title: '按站点保存：coral.example.com',
  };
  assert.deepEqual(browserDarkExceptionItem(app, 'https://coral.example.com/map'), expected);
  assert.deepEqual(browserDarkExceptionItem({ ...app, browserDarkMode: 'dark' }, 'https://coral.example.com/map'), expected, 'both darkening modes honor the exception');
  assert.deepEqual(browserDarkExceptionItem({ ...app, browserDarkMode: 'force' }, 'https://coral.example.com/map'), expected, 'a stored force is the app mode');
  assert.equal(browserDarkExceptionItem(app, 'https://other.example.com').checked, false);
  assert.equal(browserDarkExceptionItem(app, 'about:blank').disabled, true);
  const follow = browserDarkExceptionItem({ ...app, browserDarkMode: 'site' }, 'https://coral.example.com');
  assert.equal(follow.disabled, true);
  assert.equal(follow.title, '全局已选择「跟随网站」');
});

test('config transfer carries both dark settings and rejects malformed exceptions', () => {
  assert.ok(xfer.PAGE_SETTINGS.browserDarkMode);
  assert.ok(xfer.PAGE_SETTINGS.browserDarkExceptions);
  const incoming = xfer.pageEntries({ browserDarkMode: 'site', browserDarkExceptions: ['coral.example.com'] });
  const current = xfer.pageEntries({ browserDarkMode: 'app', browserDarkExceptions: [] });
  const plan = xfer.planPage(incoming, current);
  assert.deepEqual(plan.map((x) => x.status), ['differs', 'differs']);
  const chosen = xfer.chosen(plan, true);
  const applied = xfer.applyPage(plan, chosen, { browserDarkMode: 'app', browserDarkExceptions: [] });
  assert.deepEqual(applied.settings, { browserDarkMode: 'site', browserDarkExceptions: ['coral.example.com'] });
  const bad = xfer.planPage(xfer.pageEntries({ browserDarkMode: 'app', browserDarkExceptions: ['Coral.corp.example'] }), []);
  assert.equal(bad[0].status, 'new');
  assert.equal(bad[1].status, 'skipped');
  assert.match(bad[1].reason, /内容无效/);
});

test('an exported file from before the light appearance imports force as 跟随 Argo 外观', () => {
  const old = xfer.pageEntries({ browserDarkMode: 'force' });
  const same = xfer.planPage(old, xfer.pageEntries({ browserDarkMode: 'app' }));
  assert.deepEqual(same.map((x) => x.status), ['same'], 'force and app are the same setting');
  const plan = xfer.planPage(old, xfer.pageEntries({ browserDarkMode: 'dark' }));
  assert.deepEqual(plan.map((x) => x.status), ['differs']);
  const applied = xfer.applyPage(plan, xfer.chosen(plan, true), { browserDarkMode: 'dark' });
  assert.deepEqual(applied.settings, { browserDarkMode: 'app' }, 'written back as app, never as force');
});

test('site toggle persists loom.settings and publishes the complete native configuration', async () => {
  const A = 'aaaaaaaa-0000-4000-8000-000000000001';
  const data = new Map();
  const listeners = new Map(), sent = [];
  const storage = {
    getItem: (k) => data.has(k) ? data.get(k) : null,
    setItem: (k, v) => data.set(k, String(v)),
    removeItem: (k) => data.delete(k),
  };
  const prevWin = globalThis.window, prevDoc = globalThis.document, prevLS = globalThis.localStorage;
  globalThis.localStorage = storage;
  globalThis.window = {
    localStorage: storage,
    addEventListener: (ev, fn) => listeners.set(ev, fn),
    loomNative: { hostID: A },
    loom: { shell: { build: 1, caps: ['browser.dark.appearance'] } },
    webkit: { messageHandlers: { loom: { postMessage: (m) => sent.push(m) } } },
  };
  globalThis.document = { addEventListener: () => {}, hidden: false, visibilityState: 'visible', getElementById: () => null };
  try {
    const { app } = await import('../../js/state.js');
    const dark = await import('../../js/browser-dark.js');
    assert.equal(dark.publishBrowserDark(), true);
    assert.deepEqual(sent.at(-1), { type: 'browserDark', hostID: A, mode: 'app', appearance: 'dark', exceptions: [], persist: true });
    assert.equal(dark.toggleBrowserDarkException('HTTPS://Coral.Example.Com/map'), true);
    assert.deepEqual(app.settings.browserDarkExceptions, ['coral.example.com']);
    assert.deepEqual(JSON.parse(storage.getItem('loom.settings')).browserDarkExceptions, ['coral.example.com']);
    assert.equal(dark.publishBrowserDark(), true);
    assert.deepEqual(sent.at(-1), { type: 'browserDark', hostID: A, mode: 'app', appearance: 'dark', exceptions: ['coral.example.com'], persist: true });
    assert.equal(dark.toggleBrowserDarkException('https://coral.example.com/other'), true);
    assert.equal(dark.publishBrowserDark(), true);
    assert.deepEqual(sent.at(-1).exceptions, []);
    assert.equal(dark.publishBrowserDark(false), true);
    assert.equal(sent.at(-1).persist, false, 'a refused page save is preview-only and must not write the native cache');
    assert.equal(dark.publishBrowserDark(true), true);
    assert.equal(sent.at(-1).persist, true, 'the same configuration is published again for the persistence retry');
    // 界面外观 changes (or 跟随系统 flips): the pages follow at once, carrying the new look.
    const { bus } = await import('../../js/util.js');
    const before = sent.length;
    app.settings.uiAppearance = 'light';
    bus.emit('appearance', 'light');
    assert.equal(sent.length, before + 1);
    assert.deepEqual(sent.at(-1), { type: 'browserDark', hostID: A, mode: 'app', appearance: 'light', exceptions: [], persist: true });
    bus.emit('appearance', 'light');
    assert.equal(sent.length, before + 1, 'the same configuration is not posted twice');
    assert.equal(dark.browserDarkMessage(app.settings, A, true, 'dark').appearance, 'dark');
    app.settings.uiAppearance = 'dark';
    bus.emit('appearance', 'dark');
    assert.equal(sent.at(-1).appearance, 'dark');
    app.settings.browserDarkMode = 'site';
    assert.equal(dark.toggleBrowserDarkException('https://coral.example.com'), false);
    app.settings.browserDarkMode = 'app';
    app.settings.browserDarkExceptions = Array.from({ length: 1000 }, (_, i) => `host-${i}.example.com`);
    assert.equal(dark.toggleBrowserDarkException('https://host-1000.example.com'), false);
    assert.equal(app.settings.browserDarkExceptions.length, 1000, 'the menu never saves a list the native contract will reject');
    app.settings.browserDarkExceptions = [];
    const { store } = await import('../../js/util.js');
    data.set('loom.settings', '{not-json');
    store.get('loom.settings', {});
    assert.equal(dark.publishBrowserDark(), true);
    assert.equal(sent.at(-1).persist, false, 'an unreadable store cannot replace the native cache with page defaults');
  } finally {
    globalThis.window = prevWin; globalThis.document = prevDoc; globalThis.localStorage = prevLS;
  }
});
