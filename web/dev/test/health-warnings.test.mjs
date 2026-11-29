// OR-012: a health warning toasts once per tab session, not on every reload.
// FT16-01: runtime warnings arrive by push, never toast, and carry retry /
// settings actions.
import test from 'node:test';
import assert from 'node:assert/strict';
import { bus } from '../../js/util.js';
import {
  freshWarnings, warningKey, setHealthWarnings, healthWarnings, applyHealthPush, applyHealthRead,
  healthSocketOpened, warningMenuItems, retryWarning,
} from '../../js/health-warnings.js';

function storage() {
  const m = new Map();
  return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: (k) => m.delete(k) };
}

test('the same warning is fresh only once per tab session', () => {
  const s = storage();
  const disk = [{ component: 'state', message: '状态文件已隔离' }];
  assert.deepEqual(freshWarnings(disk, s).map((w) => w.message), ['状态文件已隔离']);
  // A reload in the same tab sees the same warning again: no second toast.
  assert.deepEqual(freshWarnings([...disk], s), []);
  // A new warning still shows.
  assert.deepEqual(freshWarnings([...disk, { component: 'rg', message: '搜索工具缺失' }], s).map((w) => w.message), ['搜索工具缺失']);
  // Component + message is the identity, not the message alone.
  assert.deepEqual(freshWarnings([{ component: 'other', message: '状态文件已隔离' }], s).map((w) => w.component), ['other']);
  // A runtime warning is never toasted, not even the first time.
  assert.deepEqual(freshWarnings([{ component: 'notify', key: 't1', kind: 'runtime', message: '连续 3 次发送失败' }], s), []);
  // A corrupted store never swallows a warning.
  s.setItem('loom.seenHealthWarnings', '{not json');
  assert.deepEqual(freshWarnings(disk, s).map((w) => w.message), ['状态文件已隔离']);
});

test('the visible list keeps only real warnings and can be cleared', () => {
  setHealthWarnings([{ component: 'a', message: '磁盘快满' }, null, { component: 'b' }, { message: '' }]);
  assert.deepEqual(healthWarnings().map((w) => w.message), ['磁盘快满']);
  setHealthWarnings([]);
  assert.deepEqual(healthWarnings(), []);
  assert.equal(warningKey({ component: 'x', message: 'y' }), 'x\u0000y');
});

const rt = (message, extra = {}) => ({ component: 'notify', key: 't1', kind: 'runtime', message, retry: '发一条测试消息', settings: 'notify', ...extra });

test('pushes apply in seq order per socket; a read only fills in before the first push', () => {
  let emits = 0;
  const off = bus.on('health-warnings', () => { emits++; });
  healthSocketOpened();
  applyHealthRead([rt('boot')]);
  assert.deepEqual(healthWarnings().map((w) => w.message), ['boot']);
  assert.equal(applyHealthPush({ type: 'health', seq: 5, warnings: [rt('five')] }), true);
  assert.equal(applyHealthPush({ type: 'health', seq: 4, warnings: [rt('four')] }), false, 'an older frame is dropped');
  applyHealthRead([]); // a late boot or retry answer must not undo the push
  assert.deepEqual(healthWarnings().map((w) => w.message), ['five']);
  const before = emits;
  applyHealthPush({ type: 'health', seq: 6, warnings: [rt('five')] });
  assert.equal(emits, before, 'the same list does not wake the status bar');
  // A new socket (reconnect, or a restarted loomd counting from 0) starts over.
  healthSocketOpened();
  assert.equal(applyHealthPush({ type: 'health', seq: 0, warnings: [{ component: 'browser', message: '只在窗格里显示' }] }), true);
  assert.deepEqual(healthWarnings(), []);
  off?.();
});

test('the menu lists each warning with its retry and settings actions', () => {
  const calls = [];
  const items = warningMenuItems([rt('通知目标「群[*?]」连续 3 次发送失败'), { component: 'state', message: '状态文件已隔离' }], {
    retry: (w) => calls.push(['retry', w.key]), settings: (cat) => calls.push(['settings', cat]),
  });
  assert.deepEqual(items.map((it) => (it === '-' ? '-' : it.header || it.label)),
    ['通知目标「群[*?]」连续 3 次发送失败', '重试（发一条测试消息）', '去设置 → 通知', '-', '状态文件已隔离']);
  items[1].onClick();
  items[2].onClick();
  assert.deepEqual(calls, [['retry', 't1'], ['settings', 'notify']]);
  const busy = warningMenuItems([rt('x')], { retry() {}, settings() {}, busy: new Set(['notify\u0000t1']) });
  assert.deepEqual([busy[1].label, busy[1].disabled], ['正在重试…', true]);
});

test('a retry reports only a failure, sends once while in flight, and uses the answer before any push', async () => {
  const reports = [];
  const sent = [];
  let finish;
  const request = (component, key) => { sent.push([component, key]); return new Promise((resolve, reject) => { finish = { resolve, reject }; }); };
  healthSocketOpened();
  const first = retryWarning(rt('x'), { request, report: (m) => reports.push(m) });
  void retryWarning(rt('x'), { request, report: (m) => reports.push(m) }); // ignored while the first runs
  assert.deepEqual(sent, [['notify', 't1']]);
  finish.resolve({ ok: true, warnings: [] });
  await first;
  assert.deepEqual(healthWarnings(), []);
  assert.deepEqual(reports, []);

  const failed = retryWarning(rt('x'), { request, report: (m) => reports.push(m) });
  finish.reject(Object.assign(new Error('HTTP 500'), { status: 502, body: { warnings: [rt('连续 4 次')] } }));
  await failed;
  assert.deepEqual(reports, ['重试失败：HTTP 500']);
  assert.deepEqual(healthWarnings().map((w) => w.message), ['连续 4 次']);

  const gone = retryWarning(rt('x'), { request, report: (m) => reports.push(m) });
  finish.reject(Object.assign(new Error('已恢复'), { status: 409, body: { warnings: [] } }));
  await gone;
  assert.equal(reports.length, 1, 'a warning that already recovered is not an error');
});
