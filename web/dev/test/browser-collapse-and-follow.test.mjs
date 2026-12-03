import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as M from '../../js/browser-model.js';

const read = (rel) => fs.readFileSync(new URL(`../../${rel}`, import.meta.url), 'utf8');
const section = (src, start, end) => {
  const i = src.indexOf(start);
  const j = src.indexOf(end, i + start.length);
  assert.ok(i >= 0 && j > i, `missing slice ${start} .. ${end}`);
  return src.slice(i, j);
};

test('shouldFollowActivity prevents tab hijacking when user is interacting or locked on another tab', () => {
  const agentTab = { id: 't1', owner: 'agent:run-1', takeover: false };
  const userTab = { id: 'u1', owner: 'user', takeover: false };
  const takenOver = { id: 't1', owner: 'agent:run-1', takeover: true };

  // Never switch when target is absent or already shown.
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: null }), false);
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: 't1' }), false);

  // Never hijack when user clicked/selected a tab, owns the tab, took over, or interacts with chrome.
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: 't2', userLocked: true }), false);
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: 't2', interactive: true }), false);
  assert.equal(M.shouldFollowActivity({ currentTab: userTab, targetTab: 't2' }), false);
  assert.equal(M.shouldFollowActivity({ currentTab: takenOver, targetTab: 't2' }), false);

  // Throttle rapid passive Agent multi-tab ping-pong within cooldown.
  const now = 10_000;
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: 't2', lastSwitchAt: now - 500, now }), false);
  assert.equal(M.shouldFollowActivity({ currentTab: agentTab, targetTab: 't2', lastSwitchAt: now - M.ACTIVITY_FOLLOW_COOLDOWN_MS, now }), true);

  // An empty pane follows immediately when untouched.
  assert.equal(M.shouldFollowActivity({ currentTab: null, targetTab: 't2', lastSwitchAt: now - 100, now }), true);
});

test('agentBadgeModel prioritizes ask > busy > hidden-with-tabs and hides when pane is already open & idle', () => {
  assert.equal(M.agentBadgeModel({ ask: { tab: 't1' }, busy: true, tabCount: 3, paneOpen: false })?.kind, 'ask');
  assert.equal(M.agentBadgeModel({ busy: true, tabCount: 3, paneOpen: true })?.kind, 'busy');
  const hiddenSingle = M.agentBadgeModel({ tabCount: 1, paneOpen: false });
  assert.equal(hiddenSingle?.kind, 'hidden');
  assert.equal(hiddenSingle?.terminalLabel, '展开浏览器');
  const hiddenMulti = M.agentBadgeModel({ tabCount: 3, paneOpen: false });
  assert.equal(hiddenMulti?.kind, 'hidden');
  assert.equal(hiddenMulti?.terminalLabel, '展开浏览器 (3)');
  assert.equal(hiddenMulti?.label, '浏览器 · 3');
  assert.equal(M.agentBadgeModel({ tabCount: 3, paneOpen: true }), null);
  assert.equal(M.agentBadgeModel({ tabCount: 0, paneOpen: false }), null);

  const tabs = [
    { id: 't1', owner: 'agent:r1' },
    { id: 't2', owner: 'agent:r1' },
    { id: 't3', owner: 'agent:r2' },
    { id: 'u1', owner: 'user' },
  ];
  assert.equal(M.agentTabCount(tabs, 'r1'), 2);
  assert.equal(M.agentTabCount(tabs, 'r2'), 1);
  assert.equal(M.agentTabCount(tabs, 'r3'), 0);
});

test('closePane with keepBrowser skips beforeClose (preserves server tab group) while removing the pane locally', async () => {
  const terminals = read('js/terminals.js');
  const closeSrc = section(terminals, 'async function closePane(', '// FT13-02');
  let beforeCloseCalls = 0, dropped = 0;
  const pane = {
    kind: 'browser',
    key: 'browser:b1',
    id: 'b1',
    hostID: 'h1',
    beforeClose: async () => { beforeCloseCalls++; return true; },
  };
  const env = vm.createContext({
    panes: new Map([[pane.key, pane]]),
    focusRef: () => ({ hostID: 'h1', wsID: 'w1' }),
    stillFocused: () => true,
    asksBeforeClose: () => false,
    dropClosedPane: () => { dropped++; },
    WeakMap,
  });
  vm.runInContext(closeSrc, env);

  await env.closePane(pane.key, { ask: false, keepBrowser: true });
  assert.equal(beforeCloseCalls, 0, 'collapsing a browser pane must not invoke beforeClose / DELETE group');
  assert.equal(dropped, 1, 'collapsed pane must still be dropped from the split tree');

  await env.closePane(pane.key, { ask: false });
  assert.equal(beforeCloseCalls, 1, 'normal closePane still invokes beforeClose');
});

test('loom-dark.js registers privileged native fetch on both DarkReader.setFetchMethod and DarkReader.Plugins.fetch', async () => {
  const glue = fs.readFileSync(new URL('../../../mac/Resources/browser/loom-dark.js', import.meta.url), 'utf8');
  const nativeCalls = [];
  let registeredFetchMethod = null;
  let enabled = false;
  const DarkReader = {
    setFetchMethod(fn) { registeredFetchMethod = fn; },
    enable() { enabled = true; },
    disable() { enabled = false; },
    isEnabled: () => enabled,
  };
  const DarkReaderDetector = {
    stopDarkThemeDetector() {},
    runDarkThemeDetector(cb) { cb(false); },
  };
  const env = vm.createContext({
    URL,
    Response,
    Map,
    Set,
    Array,
    Object,
    Error,
    Promise,
    String,
    location: { protocol: 'https:', hostname: 'wj.example.com', href: 'https://wj.example.com/q/1' },
    document: { documentElement: {}, readyState: 'complete' },
    DarkReader,
    DarkReaderDetector,
    webkit: {
      messageHandlers: {
        argoDarkFetch: {
          async postMessage(payload) {
            nativeCalls.push(payload);
            if (payload.responseType === 'data-url') {
              return { ok: true, status: 200, contentType: 'image/png', dataURL: 'data:image/png;base64,AA==' };
            }
            return { ok: true, status: 200, contentType: 'text/css', text: '.card { background: #fff; }' };
          },
        },
      },
    },
  });
  env.globalThis = env;
  vm.runInContext(glue, env);

  assert.equal(typeof registeredFetchMethod, 'function');
  assert.equal(typeof DarkReader.Plugins?.fetch, 'function');

  // Cross-origin CSS via Plugins.fetch (deduped for concurrent identical requests)
  const [css1, css2] = await Promise.all([
    DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/app.css', responseType: 'text', mimeType: 'text/css' }),
    DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/app.css', responseType: 'text', mimeType: 'text/css' }),
  ]);
  assert.equal(css1, '.card { background: #fff; }');
  assert.equal(css2, '.card { background: #fff; }');
  assert.equal(nativeCalls.length, 1, 'concurrent identical CSS fetches are coalesced');

  // Cross-origin image via Plugins.fetch as data-url
  const img = await DarkReader.Plugins.fetch({ url: 'https://cdn.example.com/bg.png', responseType: 'data-url' });
  assert.equal(img, 'data:image/png;base64,AA==');

  // Fallback setFetchMethod also returns a valid Response backed by native handler
  const resp = await registeredFetchMethod('https://cdn.example.com/other.css');
  assert.equal(await resp.text(), '.card { background: #fff; }');
});
