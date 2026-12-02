// Workspace port preview model: response validation, labels, indicator text
// and refresh cadence. The status bar/popover DOM is covered by
// web/dev/e2e-ports.mjs against real loomd + Chromium.
// node --test web/dev/test/ports.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  OPEN_REFRESH_MS, IDLE_REFRESH_MS, normalizePorts, portLabel, portSignature, portUrl,
  indicatorText, indicatorHidden, refreshDelay, createPortNotices, portNoticeText, normalizeEphemeral,
  normalizeUnowned, unownedText, portItemModel,
} from '../../js/ports-model.js';

const item = (over = {}) => ({
  port: 8080, address: '127.0.0.1', loopback: true, pid: 42, process: 'python3',
  terminal: 't1', title: 'dev', ...over,
});

test('normalizePorts keeps well-formed rows, fills defaults and sorts', () => {
  const out = normalizePorts({
    ports: [
      item({ port: 9090, terminal: 't2', title: '' }),
      item(),
      item({ port: 70000 }), // out of range
      item({ port: '8080' }), // wrong type
      null,
    ],
  });
  assert.deepEqual(out.map((p) => p.port), [8080, 9090]);
  assert.equal(out[0].process, 'python3');
  assert.equal(out[0].loopback, true);
  assert.equal(out[1].title, '');
});

test('normalizePorts never invents data for a missing or empty response', () => {
  assert.deepEqual(normalizePorts(null), []);
  assert.deepEqual(normalizePorts({}), []);
  assert.deepEqual(normalizePorts({ ports: [] }), []);
});

test('portUrl only builds localhost URLs for a valid port', () => {
  assert.equal(portUrl(8080), 'http://localhost:8080/');
  assert.equal(portUrl('9090'), 'http://localhost:9090/');
  assert.equal(portUrl(0), '');
  assert.equal(portUrl(65536), '');
  assert.equal(portUrl('x'), '');
});

test('row label matches the requested ":port 进程名 · 终端标题" form', () => {
  assert.equal(portLabel(item()), ':8080 python3 · dev');
  assert.equal(portLabel(item({ title: '' })), ':8080 python3');
  assert.equal(portLabel(item({ process: '', title: '' })), ':8080');
});

test('indicator is hidden at zero and never turns a failure into zero', () => {
  assert.equal(indicatorText([], null), '⇄ 0');
  assert.equal(indicatorText([item(), item({ port: 9090 })], null), '⇄ 2');
  assert.equal(indicatorText([], '扫描失败'), '⇄ !');
  assert.equal(indicatorHidden([], null), true);
  assert.equal(indicatorHidden([item()], null), false);
  assert.equal(indicatorHidden([], '扫描失败'), false);
});

test('signature changes only when visible data changes', () => {
  const a = item();
  assert.equal(portSignature([a], null), portSignature([{ ...a }], null));
  assert.notEqual(portSignature([a], null), portSignature([{ ...a, port: 9090 }], null));
  assert.notEqual(portSignature([a], null), portSignature([a], '失败'));
});

test('refresh cadence: 4s open, 10s closed, stopped while hidden', () => {
  assert.equal(refreshDelay(true, 'visible'), OPEN_REFRESH_MS);
  assert.equal(refreshDelay(false, 'visible'), IDLE_REFRESH_MS);
  assert.equal(refreshDelay(true, 'hidden'), 0);
  assert.equal(refreshDelay(false, 'hidden'), 0);
});

test('v1.43 worktree segment fields survive normalization and labels', () => {
  const out = normalizePorts({ ports: [item({ port: 20011, worktree: '/w/feat-x', worktreeName: 'feat-x', portRange: '20010-20019' })] });
  assert.equal(out[0].worktree, '/w/feat-x');
  assert.equal(out[0].worktreeName, 'feat-x');
  assert.equal(out[0].portRange, '20010-20019');
  assert.equal(portLabel(out[0]), ':20011 python3 · dev · 工作树 feat-x');
  assert.notEqual(portSignature(out, null), portSignature(normalizePorts({ ports: [item({ port: 20011 })] }), null));
  assert.equal(normalizePorts({ ports: [item()] })[0].worktree, '');
});

// FT57-02: one scan per step; `want` is the ports announced by that scan.
// Each step is one scan; `at` is the clock in seconds, `look` the terminal the
// user watches, `eph` the server's ephemeral range for that scan.
function runNotices(steps) {
  let at = 0;
  const looking = new Set();
  const observe = createPortNotices({ looking: (t) => looking.has(t), now: () => at * 1000 });
  steps.forEach((s, i) => {
    at = s.at ?? at + 10;
    looking.clear();
    if (s.look) looking.add(s.look);
    const got = observe(s.ws || 'w1', s.ports, s.eph ?? null).map((p) => `${p.terminal}:${p.port}`);
    assert.deepEqual(got, s.want, `step ${i}`);
  });
}

test('port notices: baseline, two scans in a row, v4 + v6 rows are one notice', () => {
  const a = item({ port: 5173 });
  runNotices([
    { ports: [item()], want: [] },                                   // page load: running servers are the baseline
    { ports: [item(), a, { ...a, address: '::1' }], want: [] },      // first sighting: not yet
    { ports: [item(), a, { ...a, address: '::1' }], want: ['t1:5173'] }, // second scan in a row: one notice
    { ports: [item(), a], want: [] },                                // still there
    { ports: [item(), item({ port: 5174 })], want: [] },             // a short-lived port (one scan)…
    { ports: [item()], want: [] },                                   // …never announced
    { ws: 'w2', ports: [item({ port: 3000, terminal: 't9' })], want: [] }, // other workspace: own baseline
    { ws: 'w2', ports: [item({ port: 3000, terminal: 't9' })], want: [] },
  ]);
});

test('port notices: seen is recycled when the port goes away', () => {
  const a = item({ port: 5173 });
  runNotices([
    { ports: [], want: [] },
    { ports: [a], want: [] },
    { ports: [a], want: ['t1:5173'] },
    { ports: [], want: [] },                 // server stopped
    { ports: [a], want: [], at: 200 },       // restarted…
    { ports: [a], want: ['t1:5173'] },       // …told again
    { ports: [item({ port: 5173, terminal: 't2' })], want: [] }, // t1's pair gone, t2 new
    { ports: [item({ port: 5173, terminal: 't2' })], want: ['t2:5173'] },
  ]);
});

test('port notices: ports in the ephemeral range stay quiet unless in a worktree segment', () => {
  const eph = { low: 32768, high: 60999 };
  const rnd = item({ port: 41234 });
  const seg = item({ port: 41240, terminal: 't2', worktree: '/w/x', worktreeName: 'x' });
  const edge = [item({ port: 32767, terminal: 't3' }), item({ port: 61000, terminal: 't4' })];
  runNotices([
    { ports: [], want: [], eph },
    { ports: [rnd, seg, ...edge], want: [], eph },
    { ports: [rnd, seg, ...edge], want: ['t2:41240', 't3:32767', 't4:61000'], eph },
    { ports: [rnd, item({ port: 41235 })], want: [], eph },
    { ports: [rnd, item({ port: 41235 })], want: [], eph },
    { ports: [item({ port: 41236 })], want: [] },          // range unknown: no filter…
    { ports: [item({ port: 41236 })], want: ['t1:41236'] }, // …announced as before
  ]);
});

test('port notices: at most one per terminal per minute, the rest wait', () => {
  const p = (port, terminal = 't1') => item({ port, terminal });
  runNotices([
    { ports: [], want: [], at: 0 },
    { ports: [p(3000), p(3001), p(4000, 't2')], want: [], at: 10 },
    { ports: [p(3000), p(3001), p(4000, 't2')], want: ['t1:3000', 't2:4000'], at: 20 },
    { ports: [p(3000), p(3001), p(3002)], want: [], at: 30 },
    { ports: [p(3000), p(3001), p(3002)], want: [], at: 79 },   // t1 told at 20: still within the minute
    { ports: [p(3000), p(3001), p(3002)], want: ['t1:3001'], at: 80 },
    { ports: [p(3000), p(3001), p(3002)], want: ['t1:3002'], at: 140 },
  ]);
});

test('port notices: a terminal the user watches counts as seen', () => {
  const a = item({ port: 4001, terminal: 't3' });
  runNotices([
    { ports: [], want: [] },
    { ports: [a], want: [] },
    { ports: [a], want: [], look: 't3' },  // user watches t3 when it qualifies: skipped…
    { ports: [a], want: [] },              // …and not announced later
  ]);
});

test('normalizeEphemeral accepts only a sane low-high range', () => {
  assert.deepEqual(normalizeEphemeral({ ephemeral: { low: 32768, high: 60999 } }), { low: 32768, high: 60999 });
  for (const bad of [null, {}, { ephemeral: { low: 0, high: 10 } }, { ephemeral: { low: 9000, high: 8000 } },
    { ephemeral: { low: '1', high: 70000 } }, { ephemeral: { low: 1024, high: 65536 } }]) {
    assert.equal(normalizeEphemeral(bad), null, JSON.stringify(bad));
  }
});

test('port notice text names who, port and process', () => {
  assert.equal(portNoticeText(item({ port: 5174, process: 'node' }), '「前端」'), '「前端」在 :5174 起了服务（node）');
  assert.equal(portNoticeText(item({ process: '' }), ''), '一个终端在 :8080 起了服务');
});

// FT57-03: the 「不属于任何终端」 line: port + process rows, total from the server.
test('normalizeUnowned keeps port and process and the server total', () => {
  const out = normalizeUnowned({ unownedTotal: 120, unowned: [
    { port: 8080, address: '127.0.0.1', process: 'python3', pid: 7 },
    { port: 0, process: 'x' }, { port: '80' }, null,
  ] });
  assert.deepEqual(out, { rows: [{ port: 8080, process: 'python3' }], total: 120 });
  assert.deepEqual(normalizeUnowned({}), { rows: [], total: 0 });
  assert.equal(normalizeUnowned({ unowned: [{ port: 1 }], unownedTotal: 'x' }).total, 1);
  assert.equal(unownedText(2), '另有 2 个监听端口不属于任何终端（可能是后台化的进程）');
  assert.notEqual(portSignature([], null, out), portSignature([], null, { ...out, total: 121 }));
});

// The merged status-bar entry is icon + numbers only: a zero side renders no
// segment, faults render 「!」 in red style, and the full wording stays in the
// tooltip/aria text.
const ch = (over = {}) => ({ count: 0, error: '', local: 0, visible: false, faults: [], fault: false, faultText: '', ...over });

test('portItemModel compact segments: both counts, zero sides hidden', () => {
  const both = portItemModel({ ports: [item(), item({ port: 9090 })], channels: ch({ count: 3, visible: true }) });
  assert.deepEqual(both.segments, [{ kind: 'ports', value: 2, fault: false }, { kind: 'channels', value: 3, fault: false }]);
  assert.equal(both.fault, false);
  assert.match(both.text, /2 个监听端口/);
  assert.match(both.text, /3 个设备通道/);

  const portsOnly = portItemModel({ ports: [item()], channels: ch() });
  assert.deepEqual(portsOnly.segments, [{ kind: 'ports', value: 1, fault: false }]);
  const channelsOnly = portItemModel({ ports: [], channels: ch({ count: 1, visible: true }) });
  assert.deepEqual(channelsOnly.segments, [{ kind: 'channels', value: 1, fault: false }]);
  assert.deepEqual(portItemModel({ ports: [], channels: ch() }).segments, []);
});

test('portItemModel faults render a bang segment instead of the count wording', () => {
  const scanFail = portItemModel({ ports: [], lastError: '扫描超时', channels: ch({ count: 2, visible: true }) });
  assert.deepEqual(scanFail.segments, [{ kind: 'ports', value: '!', fault: true }, { kind: 'channels', value: 2, fault: false }]);
  assert.equal(scanFail.fault, true);
  assert.match(scanFail.text, /端口扫描失败：扫描超时/);

  const channelFault = portItemModel({ ports: [item()], channels: ch({ count: 1, visible: true, fault: true, faultText: '通道故障：adb（Mac 已断开）', faults: [{ name: 'adb', state: 'disconnected' }] }) });
  assert.deepEqual(channelFault.segments, [{ kind: 'ports', value: 1, fault: false }, { kind: 'channels', value: 1, fault: true }]);
  assert.equal(channelFault.fault, true);
  assert.match(channelFault.text, /通道故障：adb（Mac 已断开）/);

  const queryError = portItemModel({ ports: [], channels: ch({ count: 0, visible: true, error: '读取失败', fault: true }) });
  assert.deepEqual(queryError.segments, [{ kind: 'channels', value: '!', fault: true }]);
});

test('length-prefixed signatures stay collision-free with delimiters and newlines', () => {
  // Delimiters inside adjacent fields must not collide across field boundaries.
  const a = portSignature([item({ process: 'a,b', terminal: 'c' })], null);
  const b = portSignature([item({ process: 'a', terminal: 'b,c' })], null);
  assert.notEqual(a, b);

  // Delimiters and newlines in titles/errors must not collide with extra rows.
  const oneWithDelim = portSignature([item({ title: 'dev|1:x;2,3\nnext' })], 'err:1|2');
  const otherDelim = portSignature([item({ title: 'dev|1:x' })], 'err:1|2;2,3\nnext');
  assert.notEqual(oneWithDelim, otherDelim);

  // Channel fault names with delimiters must not collide with multiple faults.
  const singleFault = portItemModel({
    ports: [],
    channels: ch({ count: 1, visible: true, faults: [{ name: 'a,ready;b', state: 'error' }] }),
  }).signature;
  const twoFaults = portItemModel({
    ports: [],
    channels: ch({ count: 1, visible: true, faults: [{ name: 'a', state: 'ready' }, { name: 'b', state: 'error' }] }),
  }).signature;
  assert.notEqual(singleFault, twoFaults);
});
