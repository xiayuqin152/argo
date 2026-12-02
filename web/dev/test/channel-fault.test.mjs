// The merged status-bar entry (workspace ports + Mac channels) must carry a
// channel's own fault state, not only the query error: label, channel-fault
// style, title/aria text and the popover signature. The channel view and the
// entry read the same summary.
// node --test web/dev/test/channel-fault.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { channelBytes, channelRefused, channelRows, channelState, channelSummary } from '../../js/channel-model.js';
import { indicatorHidden, portItemModel, portSignature } from '../../js/ports-model.js';

const read = (name) => fs.readFileSync(new URL('../../js/' + name, import.meta.url), 'utf8');
const tick = () => new Promise((r) => setImmediate(r));

function node(tag, ...args) {
  return {
    tag: String(tag).split('.')[0], selector: String(tag), args,
    classList: { toggle(name, on) { if (on === undefined) delete this[name]; else this[name] = on; } },
    attrs: {}, textContent: '', title: '', hidden: false, isConnected: true,
    setAttribute(k, v) { this.attrs[k] = v; },
    replaceChildren(...kids) { this.children = kids; },
    querySelectorAll() { return []; },
  };
}
const textOf = (v) => v == null || v === false ? ''
  : typeof v === 'string' || typeof v === 'number' ? String(v)
    : Array.isArray(v) ? v.map(textOf).join(' ')
      : typeof v === 'object' && Array.isArray(v.args) ? v.args.map(textOf).join(' ') : '';
function flatten(value, out = []) {
  if (Array.isArray(value)) for (const child of value) flatten(child, out);
  else if (value && typeof value === 'object' && Array.isArray(value.args)) {
    out.push(value);
    flatten(value.args, out);
  }
  return out;
}

// Runs the real channels module with only its DOM/network edges replaced.
function channelsSandbox({ reply, failure = null, deferRender: defer = () => false, activeHostID = () => 'dev', onFetch = null }) {
  const morphs = [], events = [], commands = {};
  let modalCalls = 0;
  const source = read('channels.js').replace(/^import .*;\n/gm, '').replace(/^export /gm, '');
  const sandbox = {
    h: node, icon: () => node('icon'),
    bus: { on() {}, emit(name) { events.push(name); } }, morph: (view, kids) => morphs.push({ view, kids }),
    activeHostID, inNativeShell: () => false,
    apiFor: (target) => ({ channels: async () => { onFetch?.(target); if (failure) throw failure; return reply; } }),
    channelRows, channelState, channelBytes, channelRefused, channelSummary,
    window: { addEventListener() {} }, document: { visibilityState: 'visible', addEventListener() {} },
    onLinkRecovery() {}, register(id, def) { commands[id] = def; }, modal: async () => { modalCalls++; }, toastError() {}, deferRender: defer,
    setTimeout: () => 1, clearTimeout() {}, queueMicrotask: (fn) => fn(),
  };
  vm.runInNewContext(
    source + '\nthis.channelStatus = channelStatus; this.channelSettings = channelSettings; this.channelsItem = channelsItem; this.render = render;',
    sandbox,
  );
  return { sandbox, morphs, events, commands, modalCalls: () => modalCalls };
}

// Runs the real ports renderItem/signature with the real channel summary.
function portsSandbox(summary, { ports = [], lastError = null } = {}) {
  const source = read('ports.js');
  const start = source.indexOf('function renderItem()');
  const end = source.indexOf('function signature()', start);
  const stop = source.indexOf('function hostSignature()', end);
  assert.ok(start >= 0 && end > start && stop > end, 'ports.js renderItem/signature layout changed');
  const item = node('button');
  const ctx = {
    app: { wsId: 'workspace' },
    item, ports, lastError, unowned: { rows: [], total: 0 }, h: node, icon: () => node('icon'),
    patchChildren: (parent, kids) => parent.replaceChildren(...kids), inert: (kids) => kids.filter(Boolean),
    indicatorHidden, portItemModel, portSignature,
    channelStatus: () => summary,
  };
  vm.runInNewContext(source.slice(start, stop) + '\nthis.renderItem = renderItem; this.signature = signature;', ctx);
  ctx.renderItem();
  return ctx;
}

const connected = () => channelRows({ channels: [{ name: 'adb', state: 'ready', bytesIn: 0, bytesOut: 0 }], bridges: [] });
const disconnected = () => channelRows({ channels: [{ name: 'adb', state: 'disconnected', bytesIn: 0, bytesOut: 0, lastError: 'Mac 已断开' }], bridges: [] });

test('a disconnected channel keeps its fault state in the merged status-bar entry', async () => {
  const { sandbox } = channelsSandbox({ reply: { channels: [{ name: 'adb', state: 'disconnected', bytesIn: 0, bytesOut: 0 }], bridges: [] } });
  sandbox.channelStatus();
  await tick();
  const summary = sandbox.channelStatus();
  assert.equal(summary.count, 1, 'a disconnected channel still counts');
  assert.equal(summary.fault, true);
  assert.deepEqual(summary.faults, [{ name: 'adb', state: 'disconnected', text: 'Mac 已断开' }]);

  const ports = portsSandbox(summary);
  assert.equal(ports.item.classList['channel-fault'], true, 'merged button is marked as faulty');
  const faultSeg = ports.item.children.find((n) => n?.selector === 'span.sb-count.fault.channels');
  assert.ok(faultSeg, 'the channel count segment carries the fault style');
  assert.equal(textOf(faultSeg.args), '1', 'the segment stays a compact count, not prose');
  assert.match(ports.item.title, /通道故障：adb（Mac 已断开）/);
  assert.match(ports.item.attrs['aria-label'], /通道故障：adb（Mac 已断开）/);
});

test('a ready channel and a disconnected channel differ in label, style and signature', () => {
  const ready = channelSummary({ rows: connected(), error: '', local: 0, native: false });
  const down = channelSummary({ rows: disconnected(), error: '', local: 0, native: false });
  const readyPorts = portsSandbox(ready);
  const downPorts = portsSandbox(down);
  const readySeg = readyPorts.item.children.find((n) => n?.selector === 'span.sb-count.channels');
  assert.ok(readySeg, 'ready channel renders a plain count segment');
  assert.equal(textOf(readySeg.args).trim(), '1');
  assert.notEqual(readyPorts.item.classList['channel-fault'], true);
  assert.equal(textOf(downPorts.item.children).trim(), '1', 'no 「通道」 prose on the bar');
  assert.ok(downPorts.item.children.some((n) => n?.selector === 'span.sb-count.fault.channels'), 'faulty channel gets the fault style');
  assert.equal(downPorts.item.classList['channel-fault'], true);
  assert.notEqual(readyPorts.signature(), downPorts.signature(), 'the popover repaints when the state changes');
  // An error state is a fault too.
  const failed = channelSummary({ rows: channelRows({ channels: [{ name: 'hdc', state: 'error', bytesIn: 0, bytesOut: 0 }], bridges: [] }), error: '', local: 0, native: false });
  assert.equal(failed.fault, true);
  assert.equal(failed.faultText, '通道故障：hdc（失败）');
});

test('a query failure is still reported as the channel fault', () => {
  const summary = channelSummary({ rows: [], error: '读取通道失败', local: 0, native: false });
  assert.equal(summary.fault, true);
  assert.equal(summary.faultText, '通道查询失败：读取通道失败');
  const ports = portsSandbox(summary);
  assert.equal(ports.item.classList['channel-fault'], true);
  assert.match(ports.item.title, /通道查询失败：读取通道失败/);
});

test('the channel view shows the same fault summary the entry uses', async () => {
  const { sandbox, morphs } = channelsSandbox({ reply: { channels: [{ name: 'adb', state: 'disconnected', bytesIn: 0, bytesOut: 0 }], bridges: [] } });
  sandbox.channelSettings();
  await tick();
  const text = textOf(morphs.map((m) => m.kids));
  assert.match(text, /通道故障：adb（Mac 已断开）/, 'view carries the entry summary');
  assert.match(text, /Mac 已断开/, 'the channel row still shows its own state');
});

test('macChannels opens the shared anchored popover instead of a modal', () => {
  const { commands, events, modalCalls } = channelsSandbox({ reply: { channels: [], bridges: [] } });
  commands.macChannels.run();
  assert.deepEqual(events, ['open-channels']);
  assert.equal(modalCalls(), 0);
});

test('channel rows stay compact: left status, right action, details folded by default', async () => {
  const { sandbox, morphs } = channelsSandbox({ reply: {
    channels: [{ name: 'adb', state: 'ready', tcp: 15037, bytesIn: 1024, bytesOut: 2048 }],
    bridges: [{ name: 'adb' }, { name: 'hdc', target: '127.0.0.1:8710' }],
  } });
  sandbox.channelSettings();
  await tick();
  const nodes = flatten(morphs.at(-1).kids);
  const dot = nodes.find((n) => n.selector === 'span.channel-state-dot');
  assert.equal(dot.args[0].dataset.state, 'ready');
  const details = nodes.filter((n) => n.selector === 'details.channel-details');
  assert.equal(details.length, 2);
  for (const detail of details) assert.equal(detail.args[0].open, false);
  assert.equal(nodes.filter((n) => n.selector === 'label.channel-port').length, 1, 'the disabled bridge keeps its port input');
  assert.match(textOf(nodes), /Mac 通道/);
  assert.match(textOf(nodes), /远程 TCP 监听 127.0.0.1:15037/);
});

test('a pointer press defers the channel panel repaint so the popover keeps its height', async () => {
  const queued = [];
  const { sandbox, morphs } = channelsSandbox({
    reply: { channels: [{ name: 'adb', state: 'ready', bytesIn: 0, bytesOut: 0 }], bridges: [] },
    deferRender: (fn) => { queued.push(fn); return true; },
  });
  sandbox.channelSettings();
  await tick();
  const paintedBefore = morphs.length;
  const queuedBefore = queued.length;
  // While a press is active the render is queued, not applied: no morph runs.
  sandbox.render();
  assert.equal(morphs.length, paintedBefore, 'the press guard blocks the live repaint');
  assert.equal(queued.length, queuedBefore + 1, 'the render itself is queued for the release');
  // The queued render is the same function, so the release replays fresh data.
  assert.equal(typeof queued.at(-1), 'function');
});

test('three faults are named, more are counted without listing every one', () => {
  const rows = ['a', 'b', 'c', 'd'].map((name) => ({ name, state: 'disconnected' }));
  assert.equal(channelSummary({ rows }).faultText, '通道故障：a（Mac 已断开）、b（Mac 已断开）、c（Mac 已断开） 等 4 个');
  assert.equal(portItemModel({ ports: [], channels: channelSummary({ rows }) }).fault, true);
});

test('channelStatus does not re-enter morphView once initialized and refreshes on host switch', async () => {
  let host = 'dev-a';
  const fetches = [];
  const { sandbox, morphs } = channelsSandbox({
    reply: { channels: [{ name: 'adb', state: 'ready', bytesIn: 0, bytesOut: 0 }], bridges: [] },
    activeHostID: () => host,
    onFetch: (target) => fetches.push(target),
  });
  sandbox.channelStatus();
  sandbox.channelSettings();
  await tick();
  const morphsAfterInit = morphs.length;
  const fetchesAfterInit = fetches.length;
  // Repeated read-only queries on the same host must not re-morph mounted views.
  for (let i = 0; i < 6; i++) {
    const s = sandbox.channelStatus();
    assert.equal(s.count, 1);
  }
  assert.equal(morphs.length, morphsAfterInit, 'channelStatus must not trigger morphView storms');
  assert.equal(fetches.length, fetchesAfterInit, 'same host does not trigger extra fetches');
  // Switching activeHostID triggers a refresh for the new host.
  host = 'dev-b';
  sandbox.channelStatus();
  await tick();
  assert.equal(fetches.at(-1), 'dev-b');
});

test('ports renderItem memoizes unchanged state and repaints on state change', () => {
  let summary = channelSummary({ rows: connected(), error: '', local: 0, native: false });
  const source = read('ports.js');
  const start = source.indexOf('function renderItem()');
  const stop = source.indexOf('function hostSignature()', start);
  let iconCalls = 0, patchCalls = 0, attrCalls = 0;
  const item = node('button');
  const origSetAttr = item.setAttribute.bind(item);
  item.setAttribute = (k, v) => { attrCalls++; origSetAttr(k, v); };
  const ctx = {
    app: { wsId: 'workspace' },
    item, ports: [], lastError: null, unowned: { rows: [], total: 0 }, h: node,
    icon: () => { iconCalls++; return node('icon'); },
    patchChildren: (parent, kids) => { patchCalls++; parent.replaceChildren(...kids); },
    inert: (kids) => kids.filter(Boolean),
    indicatorHidden, portItemModel, portSignature,
    channelStatus: () => summary,
  };
  vm.runInNewContext(source.slice(start, stop) + '\nthis.renderItem = renderItem; this.signature = signature;', ctx);
  ctx.renderItem();
  assert.equal(iconCalls, 1);
  assert.equal(patchCalls, 1);
  assert.equal(attrCalls, 1);
  // Identical state is a no-op.
  ctx.renderItem();
  ctx.renderItem();
  assert.equal(iconCalls, 1, 'unchanged renderItem skips icon cloning');
  assert.equal(patchCalls, 1, 'unchanged renderItem skips patchChildren');
  assert.equal(attrCalls, 1, 'unchanged renderItem skips aria-label writes');
  // Channel state change invalidates the memo and repaints.
  summary = channelSummary({ rows: disconnected(), error: '', local: 0, native: false });
  ctx.renderItem();
  assert.equal(iconCalls, 2);
  assert.equal(patchCalls, 2);
  assert.equal(attrCalls, 2);
  assert.equal(item.classList['channel-fault'], true);
});
