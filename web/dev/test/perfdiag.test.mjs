import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as model from '../../js/perfdiag-model.js';

// Exercise the real sampler, result dialog and copy/download actions with only
// external page services stubbed. No browser, socket or server is started.
async function page() {
  const pane = (hostID, visible, extra = {}) => ({
    hostID, id: 'same-terminal-id', key: 'terminal:same-terminal-id', ws: 'same-workspace-id',
    el: { offsetParent: visible ? {} : null }, opened: true, released: false,
    term: {
      options: { scrollback: 10000 }, rows: 30,
      buffer: {
        normal: { baseY: 1234, length: 1264, getLine() { assert.fail('no terminal text reads'); } },
        active: { type: 'normal', getCell() { assert.fail('no terminal text reads'); } },
      },
    },
    ...extra,
  });
  const visible = pane('host-a', true);
  const hidden = pane('host-b', false);
  hidden.term.buffer.active = { type: 'alternate', baseY: 0, length: 30 };
  const released = pane('host-c', false, { term: null, opened: false, released: true });
  const uninitialized = pane('host-d', false, { term: null, opened: false });
  const pool = new Map([visible, hidden, released, uninitialized].map((p) => [p.hostID, p]));
  const keys = [...pool.keys()];
  const app = { settings: Object.freeze({ termScrollback: 5000 }), wsId: 'current-workspace' };
  const copied = [], downloaded = [], requests = [], dialogs = [], timers = new Set(), frames = new Set();
  const h = (tag, ...children) => ({ tag, children });
  const window = { addEventListener() {}, removeEventListener() {} };
  const document = {
    documentElement: { clientWidth: 800, clientHeight: 600 }, body: null,
    visibilityState: 'visible', hasFocus: () => true,
    getElementById: () => null, getElementsByTagName: () => [],
  };
  const context = vm.createContext({
    window, document, performance, navigator: { userAgent: 'test', hardwareConcurrency: 1 },
    innerWidth: 800, innerHeight: 600, outerWidth: 800, outerHeight: 600,
    screen: { width: 800, height: 600 }, devicePixelRatio: 1,
    setTimeout(fn, ms) {
      const id = setTimeout(() => { timers.delete(id); fn(); }, ms);
      timers.add(id);
      return id;
    },
    clearTimeout(id) { timers.delete(id); clearTimeout(id); },
    requestAnimationFrame() { const id = frames.size + 1; frames.add(id); return id; },
    cancelAnimationFrame(id) { frames.delete(id); },
    setInterval() { assert.fail('no continuous sampler is needed'); }, clearInterval() {},
  });
  const stubs = {
    './api.js': { api: {}, apiFor: (hostID) => ({
      perfDiag: async (report) => {
        requests.push({ hostID, report });
        const text = JSON.stringify({ client: report, server: { pid: 123 } });
        // Live values change while the server saves the report. The dialog
        // and both exports must keep the just-sampled numbers.
        visible.term.options.scrollback = 20000;
        visible.term.rows = 48;
        visible.term.buffer.normal.baseY = 7777;
        app.settings = Object.freeze({ termScrollback: 20000 });
        return { path: '/fixture/diag/perf-snapshot.json', text };
      },
    }) },
    './host-client.js': { pageHostID: () => 'page-host' },
    './state.js': { app },
    './bridge.js': { inNativeShell: () => false, post() { assert.fail('no native traffic'); } },
    './util.js': { h },
    './ui.js': { toast() {}, toastError(...args) { assert.fail(JSON.stringify(args)); }, modal: async (o) => { dialogs.push(o); } },
    './clipboard.js': { copyText: (text) => copied.push(text) },
    './perf.js': { snapshot: () => ({}), termSnapshot: () => ({}) },
    './terminals.js': {
      allPanes: () => [visible, { kind: 'browser', key: 'browser:a' }].map((p) => p === visible ? { ...p, kind: 'terminal' } : p),
      termPool: { panes: pool, touch() { assert.fail('diagnostics must not touch LRU'); } },
      downloadText: (name, text) => downloaded.push({ name, text }),
    },
    './hostres.js': { hostResources: () => null },
    './clicktiming.js': { start: () => ({ stop: () => null }) },
    './perfdiag-model.js': model,
    './vscode.js': { editorTiming: { start() {}, stop: () => null } },
    './page-identity.js': { pageIdentity: () => ({ served: { build: 4438 }, pageHostID: 'page-host', activeHostID: 'other-host' }) },
  };
  const m = new vm.SourceTextModule(fs.readFileSync(new URL('../../js/perfdiag.js', import.meta.url), 'utf8'), { context });
  await m.link((name) => {
    assert.ok(stubs[name], 'expected dependency ' + name);
    const exports = stubs[name];
    return new vm.SyntheticModule(Object.keys(exports), function () {
      for (const [key, value] of Object.entries(exports)) this.setExport(key, value);
    }, { context });
  });
  await m.evaluate();
  return { diag: m.namespace, visible, hidden, pool, keys, app, copied, downloaded, requests, dialogs, timers, frames };
}

const plain = (x) => JSON.parse(JSON.stringify(x));
const textOf = (x) => Array.isArray(x) ? x.map(textOf).join(' ') : x && typeof x === 'object' ? textOf(x.children || []) : String(x ?? '');

test('terminal snapshot covers the existing visible and hidden cache across hosts without changing the registry', async () => {
  const p = await page();
  const buffers = plain(p.diag.terminalBuffersNow());
  assert.equal(buffers.length, 4);
  assert.deepEqual(buffers.map((b) => [b.hostID, b.id, b.visible]), [
    ['host-a', 'same-terminal-id', true], ['host-b', 'same-terminal-id', false],
    ['host-c', 'same-terminal-id', false], ['host-d', 'same-terminal-id', false],
  ]);
  assert.equal(buffers[1].activeBuffer, 'alternate');
  assert.deepEqual(buffers[1].normal, { baseY: 1234, length: 1264 });
  assert.equal(buffers[2].unavailableReason, 'released');
  assert.equal(buffers[3].unavailableReason, 'not-initialized');
  assert.deepEqual([...p.pool.keys()], p.keys);
  assert.equal(p.visible.term.options.scrollback, 10000);
  assert.equal(p.app.settings.termScrollback, 5000);
  assert.equal(p.timers.size, 0, 'reading diagnostics starts no sampler');
});

test('sampling, visible summary and both exports use the same content-free terminal snapshot', async () => {
  const p = await page();
  const res = await p.diag.run({ ms: 1 });
  assert.equal(p.requests.length, 1);
  assert.equal(p.requests[0].hostID, 'page-host');
  const stored = JSON.parse(res.text).client;
  assert.deepEqual(stored.page.identity, { served: { build: 4438 }, pageHostID: 'page-host', activeHostID: 'other-host' });
  assert.deepEqual(stored.terminalBuffers, plain(p.requests[0].report.terminalBuffers));
  assert.equal(stored.terminalBuffers[0].settingsScrollback, 5000);
  assert.equal(stored.terminalBuffers[0].scrollback, 10000);
  assert.equal(stored.terminalBuffers[0].rows, 30);
  assert.equal(stored.terminalBuffers[0].normal.baseY, 1234);
  assert.equal(p.visible.term.rows, 48, 'the live instance has moved on');
  const dialog = p.dialogs[0];
  const summary = textOf(dialog.body);
  assert.match(summary, /普通终端池（不含任务过程窗格） 4 个/);
  assert.match(summary, /采样结束时的普通终端池实例（含隐藏缓存，不含任务过程窗格）/);
  assert.match(summary, /终端 host-a \/ same-terminal-id/);
  assert.match(summary, /终端 host-b \/ same-terminal-id/);
  assert.match(summary, /设置目标 5000 行；实例回看上限 10000 行/);
  assert.match(summary, /normal 历史区 baseY 1234 行；屏幕 rows 30 行/);
  assert.doesNotMatch(summary, /7777|20000|屏幕 rows 48/);
  assert.doesNotMatch(res.text, /getLine|getCell|PRIVATE|terminal content/);
  assert.equal(dialog.buttons[0].onClick(), false);
  assert.equal(dialog.buttons[1].onClick(), false);
  assert.deepEqual(p.copied, [res.text]);
  assert.deepEqual(p.downloaded, [{ name: 'perf-snapshot.json', text: res.text }]);
  assert.equal(p.timers.size, 0);
  assert.equal(p.frames.size, 0);
  assert.deepEqual([...p.pool.keys()], p.keys);
});
