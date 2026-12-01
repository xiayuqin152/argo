import test from 'node:test';
import assert from 'node:assert/strict';
import vm from 'node:vm';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { normalizeUrl, ownerRun, sanitizeTabs, groupTabs, tabLabel, linkAction, nextTabFor, activityFrom, isActive, SEARCH_URL, rectsOverlap, tabsSnapshot, sameTabsSnapshot } from '../../js/browser-model.js';
import { createImeGuard, isImeOwned } from '../../js/ime.js';
import { pageEvents } from './events-harness.mjs';

test('address bar normalizes hosts/searches and preserves percent escaping', () => {
  for (const [input, want] of [['https://a.com/x?y=1', 'https://a.com/x?y=1'], [' localhost:3000 ', 'http://localhost:3000'], ['127.0.0.2', 'http://127.0.0.2'], ['192.0.2.2', 'https://192.0.2.2'], ['example.com:8443', 'https://example.com:8443']]) assert.equal(normalizeUrl(input), want);
  assert.equal(normalizeUrl('中文 搜索'), SEARCH_URL + encodeURIComponent('中文 搜索'));
  assert.equal(normalizeUrl('日本語 検索'), SEARCH_URL + encodeURIComponent('日本語 検索'));
  for (const host of [
    '例子.公司', '例えば.テスト', '例子.com', 'example.公司', 'example。com', 'ｅｘａｍｐｌｅ．ｃｏｍ',
    'é.com', 'example.ć', 'xn--9ca.com', 'example.xn--55qx5d', '例子:8080', '例子:443', '例子:0443', 'example:443',
  ]) assert.equal(normalizeUrl(host), 'https://' + host, host);
  for (const host of ['ｌｏｃａｌｈｏｓｔ:3000', '１２７．０．０．１:3000', '１０．０．０．１', '例子.local']) {
    assert.equal(normalizeUrl(host), 'http://' + host, host);
  }
  assert.equal(new URL(normalizeUrl('例子。公司')).hostname, 'xn--fsqu00a.xn--55qx5d');
  assert.equal(new URL(normalizeUrl('例えば．テスト')).hostname, 'xn--r8j3dr99h.xn--zckzah');
  assert.equal(new URL(normalizeUrl('example.ć')).hostname, 'example.xn--4da');
  assert.equal(normalizeUrl('例子.公司/路径?q=搜索'), 'https://例子.公司/路径?q=搜索');
  assert.equal(normalizeUrl('例子.公司/a%20b?x=%2F'), 'https://例子.公司/a%20b?x=%2F');
  assert.equal(normalizeUrl('例子:443/a%20b?x=%2F'), 'https://例子:443/a%20b?x=%2F');
  for (const query of ['中文', '日本語', 'user@example.com', 'example.com@evil.test', '//example.com', '\\\\example.com', '例子:65536', '例子:abc']) {
    assert.equal(normalizeUrl(query), SEARCH_URL + encodeURIComponent(query), query);
  }
  for (const bad of ['', 'javascript:alert(1)', 'file:///etc/passwd', 'data:text/html,x', 'about:blank', 'http:foo']) assert.equal(normalizeUrl(bad), null);
  // A user-entered URL is not decoded repeatedly.
  assert.equal(normalizeUrl('https://example.test/a%20b?x=%2F'), 'https://example.test/a%20b?x=%2F');
  assert.equal(normalizeUrl('https://example.test/a%2541'), 'https://example.test/a%2541');
});
test('address IME Escape is not reused by global Agent/pick handlers', () => {
  const browser = fs.readFileSync(new URL('../../js/browser.js', import.meta.url), 'utf8');
  const main = fs.readFileSync(new URL('../../js/main.js', import.meta.url), 'utf8');
  const pickLine = browser.split('\n').find((line) => line.includes("nativeBrowser('pick'") && line.includes("document.addEventListener('keydown'"));
  const mainLine = main.split('\n').find((line) => line.includes('agents.drawerOpen()') && line.includes("window.addEventListener('keydown'"));
  assert.ok(pickLine && mainLine);
  const arrow = (line) => {
    const source = line.slice(line.indexOf('(e) =>'), line.lastIndexOf(');'));
    return source.endsWith(', true') ? source.slice(0, -6) : source;
  };
  for (const marked of [{ isComposing: true, keyCode: 229 }, { isComposing: false, keyCode: 229 }]) {
    const calls = [];
    const pickEscape = vm.runInNewContext(arrow(pickLine), {
      picking: 'tab-1', isImeOwned, nativeBrowser: (op, fields) => calls.push([op, fields]),
    });
    const mainEscape = vm.runInNewContext(arrow(mainLine), {
      agents: { drawerOpen: () => true, closeDrawer: () => calls.push(['closeDrawer']) }, paletteOpen: () => false, isImeOwned,
    });
    const e = { key: 'Escape', ...marked, defaultPrevented: false, target: { closest: () => null }, preventDefault() { this.defaultPrevented = true; } };
    const ime = createImeGuard(); ime.start();
    assert.equal(ime.ownsKeyDown(e), true);
    pickEscape(e); // document capture
    mainEscape(e); // window bubble: the address handler returns without cancelling an IME Escape
    assert.deepEqual(calls, []);
  }
});

test('UD-04: agentWaiting survives sanitization only while the tab is taken over', () => {
  const [held, back] = sanitizeTabs([{ id: 't1', ws: 'w1', owner: 'agent:r1', takeover: true, agentWaiting: true }, { id: 't2', ws: 'w1', owner: 'agent:r1', takeover: false, agentWaiting: true }], 'w1');
  assert.equal(held.agentWaiting, true);
  assert.equal(back.agentWaiting, false);
  assert.equal(sanitizeTabs([{ id: 't3', ws: 'w1', takeover: true }], 'w1')[0].agentWaiting, false);
});

test('catalog scope, order, active, ownership, name and takeover survive sanitization', () => {
  const tabs = sanitizeTabs([{ id: 't1', ws: 'w1', order: 0, owner: 'user', active: true, name: 'Saved' }, { id: 't1', ws: 'w1' }, { id: 't2', ws: 'w1', owner: 'agent:r1', takeover: true, title: 'Page' }, { id: 't3', ws: 'w2' }], 'w1');
  assert.deepEqual(tabs.map((t) => t.id), ['t1', 't2']);
  assert.equal(tabs[0].active, true); assert.equal(tabs[1].takeover, true);
  assert.deepEqual(groupTabs(tabs).agents.map((g) => g.run), ['r1']);
  assert.equal(ownerRun('agent:'), null);
  assert.equal(tabLabel({ name: 'Saved', title: 'Page' }), 'Saved');
  assert.equal(tabLabel({ title: 'Page' }), 'Page');
  assert.equal(nextTabFor('t1', tabs, tabs.slice(1)), null);
});
test('links and activity use the current UI contract', () => {
  for (const shell of [true, false]) {
    assert.equal(linkAction({ meta: true }, { mac: true, shell }), 'loom');
    assert.equal(linkAction({ meta: true, shift: true }, { mac: true, shell }), 'external');
    assert.equal(linkAction({ meta: true }, { mac: true, shell, swap: true }), 'external');
    assert.equal(linkAction({ meta: true, shift: true }, { mac: true, shell, swap: true }), 'loom');
    assert.equal(linkAction({ ctrl: true }, { mac: false, shell }), 'loom');
    assert.equal(linkAction({ ctrl: true, shift: true }, { mac: false, shell }), 'external');
    assert.equal(linkAction({ ctrl: true }, { mac: false, shell, swap: true }), 'external');
    assert.equal(linkAction({ ctrl: true, shift: true }, { mac: false, shell, swap: true }), 'loom');
    assert.equal(linkAction({}, { shell }), null);
    assert.equal(linkAction({ meta: true, alt: true }, { mac: true, shell }), 'loom');
  }
  const activity = activityFrom({ type: 'browserActivity', run: 'r1', tab: 't2', at: '1970-01-01' }, 100);
  assert.equal(isActive(activity, 15099), true); assert.equal(isActive(activity, 15100), false);
});
// BrowserConnection is the pane's subscription to the "browser" feed of the
// window's event socket (events.js); the transport and its retry cycle belong
// to that socket, so these run both modules together over a fake LiveSocket.
const tabsEvent = (ws = 'w', extra = {}) => ({ type: 'tabs', ws, revision: 1, tabs: [{ id: 't1', ws }], active: 't1', host: { connected: true, ready: true, stale: false, available: false, leaseActive: false, reason: 'denied' }, ...extra });
function pane(ws = 'w') {
  const p = pageEvents([{ file: 'browser-client.js', names: ['BrowserConnection'] }]);
  const messages = [], states = [];
  const connection = new p.BrowserConnection({ ws, client: { hostID: 'self' }, onMessage: (m) => messages.push(m), onState: (s) => states.push(s) });
  return { ...p, connection, messages, states };
}
const lastState = (x) => x.states.at(-1).state;

test('the pane subscribes to the browser feed of its workspace and gets the directory as the first message', () => {
  const x = pane();
  x.connection.start();
  assert.equal(lastState(x), 'connecting');
  assert.equal(x.sockets.length, 1);
  x.sock().up();
  assert.deepEqual(JSON.parse(JSON.stringify(x.subscribes())), [{ type: 'subscribe', src: 'browser', ws: 'w', sub: 1 }]);
  assert.equal(lastState(x), 'open');
  x.frame('browser', 'w', tabsEvent());
  assert.deepEqual(x.messages.map((m) => m.type), ['tabs']);
  x.connection.close();
});
test('switching the pane to another workspace reuses the window socket and drops the old workspace frames', () => {
  const x = pane('w1');
  x.connection.start(); x.sock().up();
  x.connection.close();
  const next = new x.BrowserConnection({ client: { hostID: 'self' }, ws: 'w2', onMessage: (m) => x.messages.push(m), onState: (s) => x.states.push(s) });
  next.start();
  assert.equal(x.sockets.length, 1, 'no new socket for the new workspace');
  assert.equal(x.subscribes().at(-1).ws, 'w2');
  x.frame('browser', 'w1', tabsEvent('w1'));
  assert.deepEqual(x.messages, [], 'a frame for the workspace the pane left never arrives');
  x.frame('browser', 'w2', tabsEvent('w2'));
  assert.equal(x.messages.length, 1);
  next.close();
});
test('a closed pane cannot end the subscription of the pane that replaced it', () => {
  const x = pane('w1');
  x.connection.start(); x.sock().up();
  const next = new x.BrowserConnection({ client: { hostID: 'self' }, ws: 'w2', onMessage: (m) => x.messages.push(m) });
  next.start();
  x.sock().sent.length = 0;
  x.connection.close();
  assert.deepEqual(x.sock().sent, [], 'the old pane leaves nothing behind that unsubscribes the new one');
  x.frame('browser', 'w2', tabsEvent('w2'));
  assert.equal(x.messages.length, 1);
  next.close();
});
test('transport loss shows the retry state; the third failure stops it; the window socket reopening restores the feed', () => {
  const x = pane();
  x.connection.start(); x.sock().up(); x.frame('browser', 'w', tabsEvent());
  x.sock().down('retry', '已断开，1 秒后重连（1/3）');
  assert.equal(lastState(x), 'retry');
  assert.match(x.states.at(-1).message, /1\/3/);
  x.sock().sent.length = 0;
  x.sock().up();
  assert.equal(x.subscribes().length, 1, 'every reconnect subscribes again for a fresh directory');
  assert.equal(lastState(x), 'open');
  x.frame('browser', 'w', tabsEvent('w', { revision: 2 }));
  assert.equal(x.messages.length, 2);
  x.sock().down('exhausted', '自动重连已停止（3/3）');
  assert.equal(lastState(x), 'stopped');
  x.connection.close();
});
test('a refusal stops the pane without blind retries; the user retry subscribes again', () => {
  const x = pane();
  x.connection.start(); x.sock().up(); x.sock().sent.length = 0;
  x.fail('browser', 'w', 'notfound', '工作区不存在');
  assert.equal(x.connection.blocked, true);
  assert.equal(lastState(x), 'stopped');
  x.advance(60_000);
  assert.equal(x.subscribes().length, 0, 'no automatic subscribe after a refusal');
  x.connection.retry();
  assert.equal(x.connection.blocked, false);
  assert.equal(x.subscribes().length, 1);
  assert.equal(lastState(x), 'open');
  x.connection.close();
});
test('a browser event without the exact ws stops the pane and leaves the feed', () => {
  const x = pane();
  x.connection.start(); x.sock().up();
  x.frame('browser', 'w', { type: 'tabs', tabs: [] });
  assert.equal(x.connection.blocked, true);
  assert.equal(lastState(x), 'stopped');
  assert.equal(x.sock().sent.at(-1).type, 'unsubscribe');
  x.frame('browser', 'w', tabsEvent());
  assert.deepEqual(x.messages, [], 'nothing is delivered after the protocol error');
  x.connection.close();
});
test('an event naming another workspace inside a matching envelope is a protocol error', () => {
  const x = pane();
  x.connection.start(); x.sock().up();
  x.frame('browser', 'w', tabsEvent('other'));
  assert.equal(x.connection.blocked, true);
  assert.equal(x.messages.length, 0);
  x.connection.close();
});

// Exercise the pane's real connection renderer with the real feed. The small
// DOM stub records exactly the status text and buttons the method produces.
function connectionUI(x) {
  const source = fs.readFileSync(path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'js', 'browser.js'), 'utf8');
  const cut = (from, to) => {
    const start = source.indexOf(from);
    assert.notEqual(start, -1, from);
    const end = source.indexOf(to, start);
    assert.notEqual(end, -1, to);
    return source.slice(start, end);
  };
  const methods = [
    cut('  renderConnection() {', '\n  renderDownloads()'),
    cut('  clearLoadError(id) {', '\n  retryLoad(t)'),
    cut('  retryLoad(t) {', '\n  external()'),
  ].join(',\n');
  const ui = { manual: 0, nativeCalls: [], loadErrors: new Map() };
  const context = {
    host: { connected: true, ready: true, stale: false, available: true, leaseActive: false },
    state: x.states.at(-1), sock: x.connection,
    manualReconnect: () => { ui.manual++; x.sock().retry(); x.bus.emit('manual-reconnect'); },
    REASON_TEXT: { denied: '未授权' }, reasonText: (_reason, fallback) => fallback,
    h: (tag, ...args) => ({ tag, args }), loadErrors: ui.loadErrors,
    M: { normalizeUrl }, isHttpUrl: () => true,
    nativeBrowser: (op, fields) => { ui.nativeCalls.push({ op, fields }); return true; },
  };
  const connectionState = { hidden: false, children: [], replaceChildren(...children) { this.children = children; } };
  const pane = Object.assign({
    native: true, connectionState, addr: { focus() {}, select() {} }, render() {},
  }, vm.runInNewContext(`({${methods}})`, context));
  return Object.assign(ui, {
    context, pane,
    render: () => { context.state = x.states.at(-1); pane.renderConnection(); },
    text: () => connectionState.children.filter((n) => n.tag === 'span').map((n) => n.args[0]).join(''),
    retryButton: () => connectionState.children.find((n) => n.tag === 'button.btn.sm'),
  });
}

test('browser directory feed retry/stopped stays visible and recovers independently of host and page errors', () => {
  const x = pane();
  x.connection.start(); x.sock().up();
  const ui = connectionUI(x);
  ui.render();
  assert.equal(ui.pane.connectionState.hidden, true, 'a healthy host and feed keep the banner hidden');

  x.sock().down('retry', '目录连接中断（1/3）');
  ui.render();
  assert.equal(ui.pane.connectionState.hidden, false);
  assert.match(ui.text(), /浏览器目录.*目录连接中断（1\/3）/);
  assert.equal(ui.retryButton(), undefined, 'automatic retry needs no manual button');

  x.sock().up();
  x.frame('browser', 'w', tabsEvent('w', { revision: 2 }));
  ui.render();
  assert.equal(ui.pane.connectionState.hidden, true, 'open plus a fresh snapshot clears the retry message');
  assert.equal(ui.retryButton(), undefined);

  x.sock().down('exhausted', '目录自动重连已停止（3/3）');
  ui.render();
  assert.equal(ui.pane.connectionState.hidden, false);
  assert.match(ui.text(), /浏览器目录.*目录自动重连已停止（3\/3）/);
  ui.loadErrors.set('t1', { message: '页面加载失败', url: 'http://127.0.0.1:3000' });
  ui.retryButton().args[0].onclick();
  assert.equal(ui.manual, 1, 'a stopped transport uses the shared manual reconnect');
  assert.equal(ui.loadErrors.has('t1'), true, 'feed retry does not clear a page load error');
  assert.equal(ui.nativeCalls.length, 0, 'feed retry does not navigate the page');
  x.sock().up();
  x.frame('browser', 'w', tabsEvent('w', { revision: 3 }));
  ui.render();
  assert.equal(ui.pane.connectionState.hidden, true);

  x.connection.protocolError('目录格式错误');
  ui.render();
  assert.equal(ui.pane.connectionState.hidden, false);
  assert.match(ui.text(), /目录格式错误/);
  const beforeRetry = x.subscribes().length;
  ui.retryButton().args[0].onclick();
  assert.equal(ui.manual, 1, 'a refused feed uses its own retry, not a workspace reconnect');
  assert.equal(x.subscribes().length, beforeRetry + 1);
  assert.equal(lastState(x), 'open');
  assert.equal(ui.loadErrors.has('t1'), true);
  x.frame('browser', 'w', tabsEvent('w', { revision: 4 }));
  ui.render();
  assert.equal(ui.pane.connectionState.hidden, true);

  ui.pane.retryLoad({ id: 't1', url: 'http://127.0.0.1:3000' });
  assert.equal(ui.loadErrors.has('t1'), false, 'the page error keeps its own recovery');
  assert.deepEqual(JSON.parse(JSON.stringify(ui.nativeCalls)), [{ op: 'navigate', fields: { tab: 't1', url: 'http://127.0.0.1:3000' } }]);
  assert.equal(x.subscribes().length, beforeRetry + 1, 'page retry does not resubscribe the directory');

  ui.context.host = { connected: false, ready: false, stale: true, available: false, leaseActive: false };
  ui.render();
  assert.equal(ui.pane.connectionState.hidden, false);
  assert.equal(ui.text(), '本地浏览器未连接；Agent 网页操作不可用。');
  assert.equal(ui.retryButton(), undefined, 'a Mac host outage is not a directory feed retry');
  x.connection.close();
});

// WCAG AA for the browser pane's own color pairs.
const css = fs.readFileSync(path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'css', 'app.css'), 'utf8');
const rootCss = css.slice(css.indexOf(':root {'), css.indexOf('}', css.indexOf(':root {')));
const tok = (name) => rootCss.match(new RegExp(`--${name}:\\s*(#[0-9a-f]{6})\\b`, 'i'))[1];
const rgb = (hex) => [1, 3, 5].map((i) => parseInt(hex.slice(i, i + 2), 16));
const mix = (a, pct, b) => { const x = rgb(a), y = rgb(b); return '#' + x.map((c, i) => Math.round(c * pct + y[i] * (1 - pct)).toString(16).padStart(2, '0')).join(''); };
const lum = (hex) => { const [r, g, b] = rgb(hex).map((c) => c / 255).map((c) => (c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4)); return 0.2126 * r + 0.7152 * g + 0.0722 * b; };
const ratio = (a, b) => { const [x, y] = [lum(a), lum(b)].sort((p, q) => q - p); return (x + 0.05) / (y + 0.05); };
test('browser pane colors >= 4.5:1', () => {
  const amber = tok('agent-working');
  const cases = [
    ['busy badge', amber, mix(amber, 0.15, tok('pane'))],
    ['sidebar badge', amber, mix(amber, 0.15, tok('worktree-sidebar'))],
    ['agent bar', tok('foreground'), mix(amber, 0.09, tok('pane'))],
    ['address', tok('foreground'), tok('secondary')],
    ['placeholder', tok('muted-foreground'), tok('secondary')],
    ['tab', tok('muted-foreground'), tok('pane')],
    ['hint', tok('muted-foreground'), tok('pane')],
  ];
  for (const [what, fg, bg] of cases) assert.ok(ratio(fg, bg) >= 4.5, `${what}: ${ratio(fg, bg).toFixed(2)}`);
});

test('a picked element becomes a compact draft reference plus a details file', async () => {
  const { pickDetails, pickDraft } = await import('../../js/browser-model.js');
  const sel = { tab: 't3', url: 'https://example.com/login?token=***', title: '登录', pageRef: '@page:example.com/login#[data-testid="save"]',
    selector: '[data-testid="save"]', ref: 'e123456', role: 'button', name: '保存', shadow: false, rect: [10, 20, 80, 30],
    styles: [['display', 'inline-block'], ['color', 'rgb(1, 2, 3)']], html: '<button data-testid="save">保存 ```</button>', tag: 'button' };
  assert.equal(pickDraft(sel, ['/up/a/element.md', '/up/my shots/element.png']),
    '@page:example.com/login#[data-testid="save"] @/up/a/element.md @"/up/my shots/element.png" ');
  const md = pickDetails(sel, { shot: '/up/a/element.png' });
  for (const want of [
    '- 引用：@page:example.com/login#[data-testid="save"]',
    '- 页面：登录  https://example.com/login?token=***',
    '- CSS 选择器：`[data-testid="save"]`',
    '- 角色：button「保存」',
    '- 直接操作：`argo browser --tab t3 click @e123456`（MCP：browser_click ref=e123456 tab=t3；页面刷新或跳转后 ref 失效）',
    '- 重新定位：`argo browser --tab t3 find --role button --name "保存"`',
    '- 位置：视口内 x=10 y=20，80×30（CSS 像素）',
    '- 截图：/up/a/element.png',
    '- display: inline-block',
    '````html\n<button data-testid="save">保存 ```</button>\n````',
  ]) assert.ok(md.includes(want), `missing ${want}\n${md}`);
  const bare = pickDetails({ ...sel, ref: '', role: '', name: '', html: '', styles: [], screenshotError: '元素不在可见区域，未附带截图', shadow: true });
  assert.ok(!bare.includes('直接操作') && !bare.includes('## HTML') && bare.includes('- 截图：元素不在可见区域') && bare.includes('shadow DOM'), bare);
});

test('overlay rectangles move the native pane only when they really overlap it', () => {
  const pane = { x: 260, y: 60, width: 900, height: 700 };
  // A sidebar context menu and a toast in a corner are outside the pane.
  assert.equal(rectsOverlap({ x: 4, y: 200, width: 220, height: 320 }, pane), false);
  assert.equal(rectsOverlap({ x: 1200, y: 950, width: 220, height: 40 }, pane), false);
  // Touching edges are not an overlap.
  assert.equal(rectsOverlap({ x: 0, y: 60, width: 260, height: 700 }, pane), false);
  assert.equal(rectsOverlap({ x: 1160, y: 0, width: 100, height: 60 }, pane), false);
  // A palette backdrop covers the viewport; a context menu may cover a corner.
  assert.equal(rectsOverlap({ x: 0, y: 0, width: 1440, height: 1000 }, pane), true);
  assert.equal(rectsOverlap({ x: 900, y: 100, width: 200, height: 120 }, pane), true);
  // A zero-sized pane never triggers coverage.
  assert.equal(rectsOverlap({ x: 0, y: 0, width: 100, height: 100 }, { x: 10, y: 10, width: 0, height: 0 }), false);
});

test('tabsSnapshot skips base64 favicon serialization while detecting metadata and in-place mutations', () => {
  const bigFavicon = 'data:image/png;base64,' + 'A'.repeat(2048);
  const tab = sanitizeTabs([{ id: 't1', ws: 'w1', title: 'Page', favicon: bigFavicon }], 'w1')[0];
  const groups = [{ id: 'g1', ws: 'w1', name: 'Main' }];
  const ev = { active: 't1', revision: 1, host: { connected: true } };
  const s1 = tabsSnapshot([tab], groups, ev);
  assert.ok(!s1.meta.includes(bigFavicon), 'favicon payload must not be serialized into meta');
  assert.equal(sameTabsSnapshot(s1, tabsSnapshot([{ ...tab }], [{ ...groups[0] }], ev)), true);
  // In-place mutation (applyTakeover / rename) must not alias the prior snapshot.
  tab.takeover = true;
  assert.equal(sameTabsSnapshot(s1, tabsSnapshot([tab], groups, ev)), false);
  tab.takeover = false;
  groups[0].name = 'Renamed';
  assert.equal(sameTabsSnapshot(s1, tabsSnapshot([tab], groups, ev)), false);
  groups[0].name = 'Main';
  // Favicon change is detected by equality.
  assert.equal(sameTabsSnapshot(s1, tabsSnapshot([{ ...tab, favicon: 'data:image/png;base64,BBB' }], groups, ev)), false);
  assert.equal(sameTabsSnapshot(s1, null), false);
});

test('nextTabFor selects right then left same-owner neighbour in O(N)', () => {
  const mk = (id, owner = 'user') => ({ id, owner });
  const prev = [mk('u1'), mk('a1', 'agent:r1'), mk('u2'), mk('a2', 'agent:r1'), mk('u3')];
  assert.equal(nextTabFor('u2', prev, prev), 'u2', 'keeps current if still present');
  assert.equal(nextTabFor('u2', prev, [mk('u1'), mk('a1', 'agent:r1'), mk('a2', 'agent:r1'), mk('u3')]), 'u3', 'picks right same-owner neighbour first');
  assert.equal(nextTabFor('u3', prev, [mk('u1'), mk('a1', 'agent:r1'), mk('a2', 'agent:r1')]), 'u1', 'falls back to left same-owner neighbour');
  assert.equal(nextTabFor('a1', prev, [mk('u1'), mk('u2'), mk('a2', 'agent:r1')]), 'a2', 'matches agent owner');
  assert.equal(nextTabFor('u2', prev, [mk('a1', 'agent:r1')]), null, 'never crosses to another owner');
  assert.equal(nextTabFor('missing', prev, prev), null);
});

test('renderConnection skips repeated replaceChildren for unchanged hidden or visible state', () => {
  const x = pane();
  x.connection.start(); x.sock().up();
  const ui = connectionUI(x);
  let replaceCount = 0;
  const origReplace = ui.pane.connectionState.replaceChildren.bind(ui.pane.connectionState);
  ui.pane.connectionState.replaceChildren = (...args) => { replaceCount++; return origReplace(...args); };
  ui.render();
  assert.equal(replaceCount, 1, 'initial transition to hidden clears once');
  ui.render();
  ui.render();
  assert.equal(replaceCount, 1, 'repeated hidden renders skip replaceChildren');
  x.sock().down('retry', '目录连接中断（1/3）');
  ui.render();
  assert.equal(replaceCount, 2);
  ui.render();
  assert.equal(replaceCount, 2, 'repeated identical retry renders skip replaceChildren');
  x.sock().up();
  ui.render();
  assert.equal(replaceCount, 3, 'transition back to hidden clears stale error DOM');
  ui.render();
  assert.equal(replaceCount, 3);
  x.connection.close();
});

test('renderPanes defers offscreen and inactive-workspace pane renders via _updateDirty', () => {
  const source = fs.readFileSync(path.join(path.dirname(fileURLToPath(import.meta.url)), '..', '..', 'js', 'browser.js'), 'utf8');
  const start = source.indexOf('const renderPanes =');
  const end = source.indexOf('\nconst findPane =', start);
  let visible = new Set(['browser:vis']);
  const mkPane = (key, ws) => ({ key, ws, _updateDirty: false, renders: 0, render() { this.renders++; } });
  const pVis = mkPane('browser:vis', 'w1');
  const pOff = mkPane('browser:off', 'w1');
  const pOther = mkPane('browser:other', 'w2');
  const c = vm.createContext({
    app: { wsId: 'w1' },
    bpanes: new Map([[pVis.key, pVis], [pOff.key, pOff], [pOther.key, pOther]]),
    visiblePane: (k) => visible.has(k),
    refreshTabs: () => {},
  });
  vm.runInContext(source.slice(start, end) + '; this.renderPanes = renderPanes;', c);
  c.renderPanes();
  assert.equal(pVis.renders, 1); assert.equal(pVis._updateDirty, false);
  assert.equal(pOff.renders, 0); assert.equal(pOff._updateDirty, true);
  assert.equal(pOther.renders, 0); assert.equal(pOther._updateDirty, true);
  visible.add('browser:off');
  c.renderPanes();
  assert.equal(pOff.renders, 1); assert.equal(pOff._updateDirty, false);
});
