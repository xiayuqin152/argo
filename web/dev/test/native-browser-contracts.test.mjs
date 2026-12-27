// node --test web/dev/test/ — native browser behaviours that need an AppKit
// shell cannot run here, so these tests lock the wiring in the Loom target.
//
// C1-02: the recording lives natively (BrowserTabs) while the page's
// `recording` lives in the document. A reload replaces the document, so the
// shell has to end the session itself; otherwise the tab stays in takeover and
// the record button silently does nothing.
// C1-08: noticeUserInput must consult the LoomKit filter, or zoom/find/copy
// would take the page over from an Agent (D51).
// The pure decision itself is unit-tested in LoomKit (BrowserTakeoverTests).
import test from 'node:test';
import assert from 'node:assert/strict';
import vm from 'node:vm';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import * as M from '../../js/browser-model.js';

const REPO = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../../..');
const read = (rel) => fs.readFileSync(path.join(REPO, rel), 'utf8');
const section = (source, start, end) => {
  const first = source.indexOf(start), last = source.indexOf(end, first);
  assert.ok(first >= 0 && last > first, start);
  return source.slice(first, last);
};

test('actionability recovery uses the failed view tab even when another page is current', () => {
  const automation = read('mac/Sources/Loom/BrowserAutomation.swift');
  assert.match(automation, /BrowserActionability\.failure\(op: op, ref: ref, tab: view\.tabID, reason: a\.reason, detail: a\.detail, timeoutMs: timeout\)/);
});

test('硬刷新从用户工具栏和 Agent 到达 WKWebView，普通刷新保留', () => {
  const toolbar = read('mac/Sources/Loom/BrowserTabs.swift').split('case "reload":')[1].split('case "stop":')[0];
  const agent = read('mac/Sources/Loom/BrowserAutomation.swift').split('case "reload":')[1].split('case "stop":')[0];
  assert.match(toolbar, /if body\["hard"\] as\? Bool == true \{ view\.reloadFromOrigin\(\) \} else \{ view\.reload\(\) \}/);
  assert.match(agent, /if r\.bool\("hard"\) \{ view\.reloadFromOrigin\(\) \} else \{ view\.reload\(\) \}/);
  assert.match(read('mac/Sources/LoomKit/Browser.swift'), /"reload": \["hard", "snapshot", "diff", "timeout"\]/);
  assert.match(read('mac/Sources/LoomKit/CommandMenu.swift'), /id: "browserHardReload"[^\n]+key: "", modifiers: \[\]/);
});

test('Mac key equivalents pass the key source; menu clicks stay a menu source', () => {
  const menu = read('mac/Sources/LoomKit/CommandMenu.swift');
  assert.ok(menu.includes(`shell.command(name, \\(keyDown && command ? "'key'" : "'menu'"))`), 'CommandMenu.script must pass key/menu to the page');
});

// The text between the braces that open at `signature` (Swift strings skipped
// so a brace in a message cannot unbalance the scan).
function functionBody(src, signature) {
  const start = src.indexOf(signature);
  assert.notEqual(start, -1, `找不到 ${signature}，源码结构已变`);
  const open = src.indexOf('{', start);
  assert.notEqual(open, -1, `${signature} 没有函数体`);
  let depth = 0;
  for (let i = open; i < src.length; i++) {
    const c = src[i];
    if (c === '"') {
      for (i++; i < src.length; i++) {
        if (src[i] === '\\') { i++; continue; }
        if (src[i] === '"') break;
      }
      continue;
    }
    if (c === '{') depth++;
    else if (c === '}' && --depth === 0) return src.slice(open + 1, i);
  }
  assert.fail(`${signature} 的函数体没有闭合`);
}

const SWIFT = 'mac/Sources/Loom/BrowserTabs.swift';

// Run the real pane close method; only HTTP, the recording decision and the
// local bridge are adapted. No host socket or browser process is needed.
function groupCloseFixture({ autoReply = true, native = true, postOK = true } = {}) {
  const source = read('web/js/browser.js');
  const requests = [], messages = [], errors = [], timers = new Map();
  let requested, sentCapture, sentConfirm, resolveDelete, rejectDelete, timerSeq = 0;
  const preparing = new Promise(resolve => { sentCapture = resolve; });
  const confirming = new Promise(resolve => { sentConfirm = resolve; });
  const started = new Promise(resolve => { requested = resolve; });
  const response = new Promise((resolve, reject) => { resolveDelete = resolve; rejectDelete = reject; });
  const context = vm.createContext({
    crypto: { randomUUID: () => 'request-1' }, inShell: () => native,
    setTimeout: fn => { const id = ++timerSeq; timers.set(id, fn); return id; },
    clearTimeout: id => timers.delete(id),
    apiFor: hostID => ({ closeBrowserGroup: (ws, group) => {
      requests.push({ hostID, ws, group }); requested(); return response;
    } }),
    nativeAction: message => {
      const copy = JSON.parse(JSON.stringify(message)); messages.push(copy);
      if (message.op === 'groupClosePrepare') sentCapture();
      if (message.op === 'groupClosed') sentConfirm();
      if (autoReply && postOK && message.op !== 'groupCloseCancel') {
        context.onNativeBrowser({ ...copy, type: 'groupCloseResult', ok: true });
      }
      return postOK;
    },
    toastError: (message, error) => errors.push({ message, status: error.status }),
    closeHistoryPopover() {}, recording: null, nativeFocus: new Map(),
    bpanes: { bound: () => new Map() }, watchMain() {},
  });
  vm.runInContext(source.slice(source.indexOf('// One bounded close transaction'), source.indexOf('function nativeControl(')), context);
  vm.runInContext(source.slice(source.indexOf('export function onNativeBrowser('), source.indexOf('export const paneCount')).replace('export ', ''), context);
  // Reuse the real methods without coupling their extraction to option names.
  const { beforeClose, dispose } = vm.runInContext(`(class {
    ${section(source, '  async beforeClose(', '\n  logo()')}
    ${section(source, '  dispose(', '\n}\nregisterPaneType(')}
  }).prototype`, context);
  const pane = { key: 'browser:p1', id: 'p1', hostID: 'host-a', ws: 'w1', st: { group: 'g1' }, serverClosed: false,
    leaveRecording: async () => true, cancelReloadHold() {}, findUI: { close() {} },
    ro: { disconnect() {} }, el: { remove() {} }, sendFrame() {} };
  return { context, pane, requests, messages, errors, started, preparing, confirming, close: () => beforeClose.call(pane), resolveDelete, rejectDelete,
    answer: (fields = {}) => context.onNativeBrowser({ ...messages.at(-1), type: 'groupCloseResult', ok: true, ...fields }),
    expire: () => { for (const fn of [...timers.values()]) fn(); }, dispose: options => dispose.call(pane, options),
    pending: () => vm.runInContext('groupCloseRequests.size', context), timers };
}

const groupDeleteResult = () => ({ ok: true, closure: {
  epoch: 'e1', revision: 13, live: [], tabs: [{ id: 't1', created: '2026-11-13T01:00:00Z' }, { id: 't2', created: '2026-11-13T01:01:00Z' }],
} });

// Exercise the directory -> closePane -> beforeClose/dispose interaction too.
// UI rendering is inert; the pane map and close transaction are real decisions.
function groupCloseLifecycleFixture(options) {
  const f = groupCloseFixture(options), { context, pane } = f;
  const panes = new Map([[pane.key, pane]]), noop = () => {};
  Object.assign(context, {
    panes, bpanes: { values: () => panes.values(), bound: () => ({ delete: () => panes.delete(pane.key) }) },
    count: noop, dismiss: noop, saveUiNow: noop, app: { ui: {}, terms: new Map() },
    asksBeforeClose: () => false, focusRef: () => ({ wsID: 'w1' }), stillFocused: () => true,
    tabOf: () => null, forgetTerminal: noop, termCtx: new Map(), spaces: new Map(),
    ctxUi: () => ({ tabs: [] }), renderContext: noop, cur: () => null, bus: { emit: noop },
    document: { activeElement: null }, workspace: 'w1', tabs: [], groups: [{ id: 'g1', ws: 'w1' }],
    tabsSig: null, catalogWarning: null, showCatalogWarning: noop, known: new Set(), activity: new Map(),
    histories: new Map(), zooms: new Map(), loadErrors: new Map(), assistance: new Map(), snapshots: new Map(),
    pushed: false, revision: 10, host: null, syncTakeoverControl: noop,
    restoreBorrowedDefaults: noop, renderAll: noop, scheduleFrames: noop,
  });
  context.M = M;
  const source = read('web/js/browser.js'), terminals = read('web/js/terminals.js');
  const closeStart = terminals.indexOf('async function closePane('), dropStart = terminals.indexOf('function dropClosedPane(');
  vm.runInContext(source.slice(source.indexOf('function onTabs(ev)'), source.indexOf('\nfunction onHost(')), context);
  vm.runInContext(terminals.slice(closeStart, terminals.indexOf('\n// FT13-02', closeStart)), context);
  vm.runInContext(terminals.slice(dropStart, terminals.indexOf('\n// FT16-02', dropStart)), context);
  Object.assign(pane, { kind: 'browser', started: true, addr: {}, addrDrop: { hidden: true },
    group: () => context.groups.find(g => g.id === pane.st.group), beforeClose: f.close, dispose: f.dispose });
  return { ...f, present: () => panes.has(pane.key),
    closePane: () => context.closePane(pane.key, { ask: false }),
    feed: () => context.onTabs({ type: 'tabs', ws: 'w1', revision: 13, tabs: [], groups: [] }) };
}

const settleGroupClose = () => new Promise(resolve => setImmediate(resolve));

test('group close lifecycle waits for receipt and native ACK with either directory/HTTP order', async () => {
  for (const order of ['feed-first', 'http-first']) {
    const f = groupCloseLifecycleFixture({ autoReply: false });
    const closing = f.closePane(); await f.preparing; f.answer(); await f.started;
    if (order === 'feed-first') {
      f.feed(); await settleGroupClose();
      assert.equal(f.pane.serverClosed, true);
      assert.equal(!!f.pane.disposed, false);
      assert.deepEqual(f.messages.map(m => m.op), ['groupClosePrepare']);
    }
    f.resolveDelete(groupDeleteResult()); await f.confirming;
    if (order === 'http-first') f.feed();
    await settleGroupClose();
    assert.equal(f.errors.length, 0, 'the committed directory must not cancel the transaction');
    assert.equal(!!f.pane.disposed, false, 'pane must also wait for native confirmation');
    await f.closePane(); // serverClosed cannot bypass the pending-request check
    assert.equal(f.errors.length, 1);
    assert.equal(f.pending(), 1); assert.equal(f.present(), true);
    f.answer(); await closing; await settleGroupClose();
    assert.equal(f.pane.disposed, true); assert.equal(f.present(), false);
    assert.equal(f.requests.length, 1);
    assert.deepEqual(f.messages.map(m => m.op), ['groupClosePrepare', 'groupClosed', 'groupCloseCancel']);
    assert.equal(f.pending(), 0); assert.equal(f.timers.size, 0);
  }
});

test('group close lifecycle removes a missing pane after failure or cancellation without using its feed as a receipt', async () => {
  for (const end of ['http-error', 'invalid-receipt', 'timeout', 'dispose']) {
    const f = groupCloseLifecycleFixture();
    const closing = f.closePane(); await f.started;
    f.feed(); await settleGroupClose();
    assert.equal(!!f.pane.disposed, false);
    if (end === 'http-error') f.rejectDelete(new Error('HTTP failed'));
    if (end === 'invalid-receipt') f.resolveDelete({ ok: true });
    if (end === 'timeout') f.expire();
    if (end === 'dispose') f.dispose();
    await closing; await settleGroupClose();
    assert.equal(f.pane.disposed, true); assert.equal(f.present(), false);
    assert.equal(f.errors.length, 1);
    assert.deepEqual(f.messages.map(m => m.op), ['groupClosePrepare', 'groupCloseCancel']);
    assert.equal(f.requests.length, 1);
    assert.equal(f.pending(), 0); assert.equal(f.timers.size, 0);
    f.resolveDelete(groupDeleteResult()); await settleGroupClose();
    assert.equal(f.messages.length, 2, 'late HTTP success must not restart a cancelled transaction');
  }
});

test('group close lifecycle keeps a failed pane without a missing-group feed', async () => {
  const f = groupCloseLifecycleFixture();
  const closing = f.closePane(); await f.started;
  f.rejectDelete(new Error('HTTP failed')); await closing;
  assert.equal(!!f.pane.disposed, false); assert.equal(f.present(), true);
  assert.deepEqual(f.messages.map(m => m.op), ['groupClosePrepare', 'groupCloseCancel']);
  assert.equal(f.pending(), 0); assert.equal(f.timers.size, 0);
});

test('group close lifecycle still removes a directory-only missing pane without DELETE or native release', async () => {
  const f = groupCloseLifecycleFixture();
  f.feed(); await settleGroupClose();
  assert.equal(f.pane.disposed, true); assert.equal(f.present(), false);
  assert.deepEqual(f.requests, []); assert.deepEqual(f.messages, []);
  assert.equal(f.pending(), 0); assert.equal(f.timers.size, 0);
});

test('successful group DELETE releases its original native group only after the response', async () => {
  const f = groupCloseFixture();
  const closing = f.close();
  await f.started;
  assert.deepEqual(f.requests, [{ hostID: 'host-a', ws: 'w1', group: 'g1' }]);
  assert.deepEqual(f.messages.map(m => m.op), ['groupClosePrepare'], 'capture has no local close authority');
  // The active host and pane state can change while ordinary HTTP is pending.
  f.pane.hostID = 'host-b'; f.pane.ws = 'w2'; f.pane.st.group = 'g2';
  const result = groupDeleteResult();
  f.resolveDelete(result);
  assert.equal(await closing, true);
  assert.deepEqual(f.messages.map(m => m.op), ['groupClosePrepare', 'groupClosed', 'groupCloseCancel']);
  assert.deepEqual(f.messages[1], { type: 'browser', op: 'groupClosed', hostID: 'host-a', ws: 'w1', group: 'g1', requestId: 'request-1', closure: result.closure });
  assert.equal(f.pending(), 0);
});

test('failed group DELETE and cancelled recording never release a native group', async () => {
  for (const status of [403, 404, 500, undefined]) {
    const f = groupCloseFixture();
    const closing = f.close();
    await f.started;
    f.rejectDelete(Object.assign(new Error('delete failed'), { status }));
    assert.equal(await closing, status === 404, '404 retains the existing already-absent pane behavior');
    assert.deepEqual(f.messages.map(m => m.op), ['groupClosePrepare', 'groupCloseCancel']);
    assert.equal(f.pending(), 0);
    assert.equal(f.errors.length, status === 404 ? 0 : 1);
  }
  for (const state of ['cancelled', 'serverClosed', 'ungrouped']) {
    const f = groupCloseFixture();
    if (state === 'cancelled') f.pane.leaveRecording = async () => false;
    if (state === 'serverClosed') f.pane.serverClosed = true;
    if (state === 'ungrouped') f.pane.st.group = null;
    assert.equal(await f.close(), state !== 'cancelled');
    assert.deepEqual(f.requests, []);
    assert.deepEqual(f.messages, []);
  }
});

test('group assigned while recording confirmation is pending still follows the close path', async () => {
  const f = groupCloseFixture();
  f.pane.st.group = null;
  f.pane.leaveRecording = async () => { f.pane.st.group = 'g1'; return true; };
  const closing = f.close();
  await f.started;
  assert.deepEqual(f.requests, [{ hostID: 'host-a', ws: 'w1', group: 'g1' }]);
  f.resolveDelete(groupDeleteResult());
  assert.equal(await closing, true);
  assert.equal(f.messages[0]?.group, 'g1');
});

test('group DELETE requires a complete receipt before any native release', async () => {
  const valid = groupDeleteResult();
  for (const result of [undefined, { ok: true }, { ...valid, ok: false },
    { ok: true, closure: { ...valid.closure, revision: true } },
    { ok: true, closure: { ...valid.closure, revision: 0 } },
    { ok: true, closure: { ...valid.closure, epoch: null } },
    { ok: true, closure: { ...valid.closure, tabs: null } },
    { ok: true, closure: { ...valid.closure, live: null } },
    { ok: true, closure: { ...valid.closure, live: [{ id: 't3' }] } },
    { ok: true, closure: { ...valid.closure, live: [valid.closure.tabs[0]] } },
    { ok: true, closure: { ...valid.closure, live: [{ id: 't3', created: '' }, { id: 't3', created: '' }] } },
    { ok: true, closure: { ...valid.closure, tabs: [{ id: 't1' }] } },
    { ok: true, closure: { ...valid.closure, tabs: [valid.closure.tabs[0], valid.closure.tabs[0]] } }]) {
    const f = groupCloseFixture();
    const closing = f.close();
    await f.started;
    f.resolveDelete(result);
    assert.equal(await closing, false);
    assert.deepEqual(f.messages.map(m => m.op), ['groupClosePrepare', 'groupCloseCancel']);
    assert.equal(f.pending(), 0);
    assert.equal(f.errors.length, 1);
  }
  const f = groupCloseFixture();
  const closing = f.close();
  await f.started;
  f.resolveDelete({ ok: true, closure: { epoch: '', revision: 5, tabs: [], live: [] } });
  assert.equal(await closing, true, 'a successfully deleted empty group has a valid empty receipt');
  assert.deepEqual(f.messages[1].closure.tabs, []);
});

test('group close waits for correctly scoped capture and release replies', async () => {
  const f = groupCloseFixture({ autoReply: false });
  const closing = f.close();
  await f.preparing;
  assert.equal(f.requests.length, 0);
  for (const wrong of [{ hostID: 'host-b' }, { ws: 'w2' }, { group: 'g2' }, { requestId: 'other' }, { op: 'groupClosed' }]) {
    f.answer(wrong); await Promise.resolve();
    assert.equal(f.requests.length, 0);
  }
  f.answer(); await f.started;
  f.resolveDelete(groupDeleteResult());
  await f.confirming;
  assert.equal(f.messages.at(-1).op, 'groupClosed');
  assert.equal(f.pending(), 1, 'successful HTTP still waits for native completion');
  f.answer();
  assert.equal(await closing, true);
  assert.equal(f.pending(), 0);
  assert.equal(f.timers.size, 0);
});

test('group close errors timeouts and disposal clean requests and reject late success', async () => {
  for (const stage of ['capture', 'http', 'release']) {
    const f = groupCloseFixture({ autoReply: false });
    const closing = f.close(); await f.preparing;
    if (stage !== 'capture') { f.answer(); await f.started; }
    if (stage === 'release') {
      f.resolveDelete(groupDeleteResult());
      await f.confirming;
    }
    f.expire();
    assert.equal(await closing, false, stage);
    assert.equal(f.pending(), 0); assert.equal(f.timers.size, 0);
    const count = f.messages.length;
    f.resolveDelete(groupDeleteResult()); f.answer();
    await Promise.resolve();
    assert.equal(f.messages.length, count, 'late HTTP/bridge success cannot resume the cancelled close');
  }
  for (const stage of ['capture', 'http']) {
    const f = groupCloseFixture({ autoReply: false });
    const closing = f.close(); await f.preparing;
    if (stage === 'http') { f.answer(); await f.started; }
    f.dispose();
    assert.equal(await closing, false);
    assert.equal(f.pending(), 0); assert.equal(f.timers.size, 0);
    assert.equal(f.messages.at(-1).op, 'groupCloseCancel');
  }
  // Cancellation between an answer and its await continuation must prevent
  // the next side effect even if that answer's Promise already resolved.
  const raced = groupCloseFixture({ autoReply: false });
  const racedClose = raced.close(); await raced.preparing;
  raced.answer(); raced.dispose();
  assert.equal(await racedClose, false);
  assert.equal(raced.requests.length, 0);
  assert.equal(raced.pending(), 0);
  const refused = groupCloseFixture({ postOK: false });
  assert.equal(await refused.close(), false);
  assert.equal(refused.requests.length, 0);
  assert.equal(refused.pending(), 0);
  const rejected = groupCloseFixture({ autoReply: false });
  const closing = rejected.close(); await rejected.preparing;
  rejected.answer({ ok: false, error: 'capture refused' });
  assert.equal(await closing, false);
  assert.equal(rejected.requests.length, 0); assert.equal(rejected.pending(), 0);
  const web = groupCloseFixture({ native: false });
  const webClose = web.close(); await web.started; web.resolveDelete(groupDeleteResult());
  assert.equal(await webClose, true); assert.deepEqual(web.messages, []);
});

test('native group confirmation uses the existing host route and release without inventing a catalog', () => {
  const source = read(SWIFT);
  const command = functionBody(source, 'private func pageCommand(');
  assert.match(command, /case "groupClosed":\s*confirmGroupClosed\(body\)/);
  const close = functionBody(source, 'private func confirmGroupClosed(');
  assert.match(close, /groupClosures\.confirm\(body, catalog: catalog\)/);
  assert.match(close, /closeAgentTab\(id\)/);
  assert.doesNotMatch(close, /hostConnected|hostReady|onUserClose|applyCatalog\(|catalog\s*=|catalog\.[\w.]+\s*=/);
  const drop = functionBody(source, 'func closeAgentTab(');
  assert.match(drop, /views\.removeValue\(forKey: id\).*drop\(view\)/);
  assert.match(functionBody(source, 'private func drop('), /release\(view\)/);
  assert.match(functionBody(source, 'private func release('), /view\.stopLoading\(\)/);
  assert.match(functionBody(source, 'func webView(for id:'), /!groupClosures\.contains\(id\)/);
  const apply = functionBody(source, 'func applyCatalog(');
  assert.match(apply, /groupClosures\.reconcile\(next, epoch: epoch\)/);
  assert.match(apply, /for id in Array\(views.keys\).*\|\| groupClosures\.contains\(id\)/);
  assert.doesNotMatch(functionBody(source, 'func hostStopped('), /groupClosures\s*=|cancelGroupCloses/);
  for (const method of ['func pageDidReset()', 'func shutdown()']) assert.match(functionBody(source, method), /cancelGroupCloses\(\)/);
  const route = functionBody(read('mac/Sources/Loom/LoomWindow.swift'), 'private func routeBrowser(');
  assert.match(route, /guard let host, let tabs = browsers\[host\]/);
  assert.match(route, /tabs\.handlePage\(type, body\)/);
});

test('ordinary hide and host retirement retain native pages', () => {
  const source = read(SWIFT);
  const layout = functionBody(source, 'private func layout()');
  assert.match(layout, /park\(view\)/);
  assert.doesNotMatch(layout, /drop\(|release\(|groupClosures/);
  assert.doesNotMatch(functionBody(source, 'private func handleFrame('), /confirmGroupClosed|groupClosures\.confirm/);
  const page = read('web/js/browser.js');
  const dispose = section(page, '  dispose(', '\n}\nregisterPaneType(');
  assert.match(dispose, /this\.sendFrame\(true\)/);
  assert.doesNotMatch(dispose, /groupClosed|closeBrowserGroup/);
  assert.match(dispose, /groupCloseRequest\?\.cancel/);
});

test('页面重载时原生侧结束演示录制（C1-02）', () => {
  const body = functionBody(read(SWIFT), 'func pageDidReset()');
  assert.match(body, /stopDemo\(error:\s*"[^"]+"\)/,
    'pageDidReset 必须调用 stopDemo(error:)：页面侧 recording 已随文档消失，原生侧也要丢弃');
});

test('已有录制时 startDemo 给出提示而不是静默返回（C1-02）', () => {
  const body = functionBody(read(SWIFT), 'private func startDemo(_ tab: String)');
  const guard = body.indexOf('guard !demoStarting');
  assert.notEqual(guard, -1, 'startDemo 的结构已变');
  const existing = body.slice(0, guard);
  assert.match(existing, /if let demo/, 'startDemo 必须先单独处理 demo 已存在的情况');
  assert.match(existing, /pushEvent\(/, 'demo 已存在时不能静默 return，要让页面/工具栏看到状态');
  assert.match(existing, /"error"|"error":/, 'demo 已存在时要给出可见提示');
});

test('noticeUserInput 用 LoomKit 的 BrowserTakeover 过滤查看类快捷键（C1-08）', () => {
  const body = functionBody(read(SWIFT), 'private func noticeUserInput(_ event: NSEvent)');
  const guard = body.indexOf('BrowserTakeover.keyDownTakesOver');
  assert.notEqual(guard, -1, 'noticeUserInput 必须调用 BrowserTakeover.keyDownTakesOver；过滤逻辑不能写在 app 里或缺失');
  assert.match(body, /event\.type == \.keyDown/, '过滤只应用于 keyDown；点击照常触发接管');
  for (const flag of ['command', 'shift', 'option', 'control']) {
    assert.match(body, new RegExp(`modifierFlags\\.contains\\(\\.${flag}\\)`), `过滤条件缺少 .${flag}`);
  }
  assert.match(body, /charactersIgnoringModifiers/, '过滤条件缺少 charactersIgnoringModifiers');
});
