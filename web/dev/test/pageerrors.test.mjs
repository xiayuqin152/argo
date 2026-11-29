import test, { mock } from 'node:test';
import assert from 'node:assert/strict';
import { redact, clip, describe, ErrorRing, headline, reportText, REPEAT_MS, RING_MAX, HOUR_MS } from '../../js/pageerrors-model.js';

// pageerrors.js listens on window and posts through bridge.js; a minimal window
// that records what reaches the shell's message handler.
class FakeErrorEvent extends Event {
  constructor(error, message) { super('error'); this.error = error; this.message = message; }
}
globalThis.ErrorEvent = FakeErrorEvent;
globalThis.window = new EventTarget();
const posted = [];
const shell = { messageHandlers: { loom: { postMessage: (m) => posted.push(structuredClone(m)) } } };
const capture = await import('../../js/pageerrors.js');

test('redact: origins, queries, credentials, user text; code names and paths stay', () => {
  const cases = [
    ['at f (http://127.0.0.1:3430/js/main.js?t=SECRET:10:5)', 'at f (/js/main.js:10:5)'],
    ['f@http://127.0.0.1:3430/js/a.js#x:7:2', 'f@/js/a.js:7:2'],
    ['at blob:http://127.0.0.1:1/0d1e-2f', 'at /0d1e-2f'],
    ['load failed token=abc&x=1', 'load failed token=[已隐去]&x=1'],
    ['Authorization: Bearer abc.def', 'Authorization: Bearer [已隐去]'],
    ['id 9f86d081884c7d659a2feaa0c55ad015a3bf4f1b', 'id [已隐去]'],
    [`Unexpected token 'h', "hello world" is not valid JSON`, `Unexpected token 'h', "…" is not valid JSON`],
    ['JSON Parse error: Unexpected identifier “我的密码”', 'JSON Parse error: Unexpected identifier "…"'],
    [`Cannot read properties of null (reading 'foo')`, `Cannot read properties of null (reading 'foo')`],
    [`undefined is not an object (evaluating 'a.b[0].c')`, `undefined is not an object (evaluating 'a.b[0].c')`],
    [`Unexpected '我 输入的 字'`, `Unexpected '…'`],
    ['Invalid regular expression: /用户(输入/: Unterminated group', 'Invalid regular expression: /…/: Unterminated group'],
    ['at /js/vendor/xterm-addon-webgl.js:1:2 renderTerminalSelectionOverlay', 'at /js/vendor/xterm-addon-webgl.js:1:2 renderTerminalSelectionOverlay'],
  ];
  for (const [input, want] of cases) assert.equal(redact(input), want, input);
});

test('clip cuts at a code point, never inside a surrogate pair', () => {
  assert.equal(clip('ab😀cd', 3), 'ab😀…');
  assert.equal(clip('ab😀', 3), 'ab😀');
});

test('describe: V8 frames without the message header, WebKit frames as they are', () => {
  const v8 = new TypeError('first line\nsecond line');
  const d = describe(v8);
  assert.equal(d.name, 'TypeError');
  assert.equal(d.message, 'first line\nsecond line');
  assert.ok(d.stack.length > 0 && d.stack.every((l) => l.startsWith('at ')), JSON.stringify(d.stack));
  assert.ok(d.stack.every((l) => !l.includes('file://')), 'node file URLs lose their origin too');
  const deep = new Error('x');
  deep.stack = 'Error: x\n' + Array.from({ length: 30 }, (_, i) => `    at f${i} (http://h:1/js/a.js:${i}:1)`).join('\n');
  assert.equal(describe(deep).stack.length, 20);
  const wk = { name: 'TypeError', message: "null is not an object (evaluating 'o.x')", stack: 'ft27Throw@http://127.0.0.1:9/js/main.js:3:40\n@http://127.0.0.1:9/js/main.js:4:1' };
  assert.deepEqual(describe(wk).stack, ['ft27Throw@/js/main.js:3:40', '@/js/main.js:4:1']);
});

test('describe: a thrown non-Error keeps only its type; a value-less event keeps the browser text', () => {
  assert.deepEqual(describe('用户输入的内容', 'Uncaught 用户输入的内容'), { name: '非 Error（string）', message: '', stack: [] });
  assert.equal(describe({ secret: 1 }).name, '非 Error（Object）');
  assert.deepEqual(describe(null, 'Script error.'), { name: 'Error', message: 'Script error.', stack: [] });
});

const err = (message, frame = 'at f (/js/a.js:1:1)', kind = 'error') => ({ kind, name: 'TypeError', message, stack: [frame], build: 'b', view: 'v' });

test('ErrorRing folds a repeat within a minute, numbers included; then starts a new record', () => {
  const ring = new ErrorRing();
  assert.equal(ring.add(err('index 3'), 0).isNew, true);
  const again = ring.add(err('index 4'), REPEAT_MS - 1);
  assert.equal(again.isNew, false);
  assert.equal(again.record.count, 2);
  assert.equal(again.record.lastAt, REPEAT_MS - 1);
  assert.equal(ring.add(err('index 3'), REPEAT_MS).isNew, true, 'a minute after the first time is a new record');
  assert.equal(ring.add(err('index 3', 'at g (/js/b.js:1:1)'), REPEAT_MS).isNew, true, 'another place is another error');
  assert.equal(ring.add(err('index 3', undefined, 'rejection'), REPEAT_MS).isNew, true, 'a rejection is not the same as a throw');
});

test(`ErrorRing keeps the newest ${RING_MAX}`, () => {
  const ring = new ErrorRing();
  for (let i = 0; i < RING_MAX + 5; i++) ring.add(err(`e${'x'.repeat(i)}`), i);
  const list = ring.list();
  assert.equal(list.length, RING_MAX);
  assert.equal(list[0].at, 5);
});

test('headline and report: the last hour only, newest first, folded counts', () => {
  const ring = new ErrorRing();
  ring.add(err('old'), 0);
  ring.add(err('a'), HOUR_MS);
  ring.add(err('a'), HOUR_MS + 1000);
  ring.add(err('b', 'at h (/js/c.js:2:2)'), HOUR_MS + 2000);
  const now = HOUR_MS + 3000;
  assert.equal(headline(ring.list(), now), '最近 1 小时 2 条（共 3 次）');
  assert.equal(headline([], now), '最近 1 小时没有');
  const lines = reportText(ring.list(), now).split('\n');
  assert.equal(lines[0], '页面脚本错误：最近 1 小时 2 条（共 3 次）');
  assert.match(lines[1], /TypeError: b$/);
  assert.ok(lines.some((l) => / ×2（至 .*） TypeError: a$/.test(l)));
  assert.ok(!lines.some((l) => /: old$/.test(l)));
});

test('capture: a new record reaches the shell at once, a folded repeat once after its minute, pagehide flushes', (t) => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  window.webkit = shell;
  posted.length = 0;
  capture.setPageErrorContext(() => ({ build: 'Argo 1 · Mac 2', view: 'pane:terminal' }));
  const boom = new TypeError('cap-1');
  window.dispatchEvent(new FakeErrorEvent(boom, 'Uncaught TypeError: cap-1'));
  assert.equal(posted.length, 1);
  assert.equal(posted[0].type, 'pageError');
  assert.deepEqual(Object.keys(posted[0].error).sort(), ['at', 'build', 'count', 'id', 'kind', 'lastAt', 'message', 'name', 'stack', 'view']);
  assert.equal(posted[0].error.build, 'Argo 1 · Mac 2');
  assert.equal(posted[0].error.view, 'pane:terminal');
  const at = posted[0].error.at;
  capture.record('error', boom, '', at + 10);
  capture.record('error', boom, '', at + 20);
  assert.equal(posted.length, 1, 'repeats wait for the minute');
  t.mock.timers.tick(REPEAT_MS);
  assert.equal(posted.length, 2);
  assert.equal(posted[1].error.id, posted[0].error.id);
  assert.equal(posted[1].error.count, 3);
  capture.record('error', boom, '', at + REPEAT_MS - 1);
  window.dispatchEvent(new Event('pagehide'));
  assert.equal(posted.length, 3, 'the page going away sends the pending count');
  assert.equal(posted[2].error.count, 4);
  t.mock.timers.tick(REPEAT_MS);
  assert.equal(posted.length, 3, 'and its timer is gone');
});

test('capture: rejections; resource errors ignored; a throwing context or no shell still records', () => {
  window.webkit = shell;
  posted.length = 0;
  capture.setPageErrorContext(() => { throw new Error('context broke'); });
  const rejection = new Event('unhandledrejection');
  rejection.reason = new Error('cap-2 token=zzz');
  window.dispatchEvent(rejection);
  assert.equal(posted.length, 1);
  assert.equal(posted[0].error.kind, 'rejection');
  assert.equal(posted[0].error.message, 'cap-2 token=[已隐去]');
  assert.equal(posted[0].error.view, null);
  window.dispatchEvent(new Event('error')); // an <img> or <script src> failure is a plain Event
  assert.equal(posted.length, 1);
  delete window.webkit;
  const before = capture.pageErrors().length;
  window.dispatchEvent(new FakeErrorEvent(new RangeError('cap-3'), ''));
  assert.equal(posted.length, 1, 'outside the shell nothing is posted');
  assert.equal(capture.pageErrors().length, before + 1, 'but the ring has it');
  assert.equal(capture.pageErrors().at(-1).key, undefined, 'records leave without their folding key');
});
