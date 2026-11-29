// Repeated no-action toasts retain one node, but its latest occurrence owns a
// full lifetime. The fake clock exercises the production toast/holdTimer code.
import test from 'node:test';
import assert from 'node:assert/strict';
import vm from 'node:vm';
import fs from 'node:fs';
import { createToastLog } from '../../js/toast-log.js';

const uiSource = fs.readFileSync(new URL('../../js/ui.js', import.meta.url), 'utf8');
const from = uiSource.indexOf('// ---------- toasts ----------');
const to = uiSource.indexOf('// ---------- folder picker', from);
assert.ok(from >= 0 && to > from);
const toastSection = uiSource.slice(from, to).replaceAll('export ', '');

function harness() {
  let now = 0, seq = 0;
  const timers = new Map();
  const clock = {
    setTimeout(fn, ms = 0) { const id = ++seq; timers.set(id, { at: now + Math.max(0, ms), fn }); return id; },
    clearTimeout(id) { timers.delete(id); },
    advance(ms) {
      const end = now + ms;
      for (;;) {
        const due = [...timers.entries()].filter(([, t]) => t.at <= end).sort((a, b) => a[1].at - b[1].at || a[0] - b[0])[0];
        if (!due) break;
        const [id, timer] = due;
        timers.delete(id); now = timer.at; timer.fn();
      }
      now = end;
    },
  };
  const region = () => ({ append() {}, prepend() {} });
  const status = region(), alert = region();
  const box = { querySelector: (selector) => selector === ':scope > .toasts-status' ? status : selector === ':scope > .toasts-alert' ? alert : null };
  const live = [];
  const document = {
    activeElement: null, body: { append() {} },
    querySelector: (selector) => selector === '.toasts' ? box : null,
    querySelectorAll: (selector) => selector === '.toasts .toast' ? live.filter((t) => t.isConnected) : [],
  };
  const context = {
    document, sessionStorage: null, createToastLog,
    setTimeout: clock.setTimeout, clearTimeout: clock.clearTimeout,
    h: () => { throw new Error('a duplicate must reuse its existing node'); },
    icon: () => null, failureDetails: () => [], whenText: () => '', modKey: '⌘',
  };
  vm.createContext(context);
  vm.runInContext(toastSection + '\nglobalThis.toast = toast; globalThis.holdTimer = holdTimer;', context);
  const old = {
    textContent: '保存失败：同一原因', isConnected: true, _action: false, listeners: new Map(),
    querySelector: () => null, matches: () => false, contains: () => false,
    addEventListener(type, fn) { this.listeners.set(type, fn); },
    remove() { this.isConnected = false; },
  };
  live.push(old);
  context.holdTimer(old, 6000);
  old._log = vm.runInContext("toastLog.add('err', '保存失败：同一原因')", context);
  return { context, clock, live, old };
}

test('the latest identical error returns one existing node and restarts its full lifetime', () => {
  const { context, clock, live, old } = harness();
  let restarts = 0;
  const restart = old._restart;
  old._restart = (ms) => { restarts++; restart(ms); };

  clock.advance(5900);
  const repeated = context.toast(old.textContent, 'err');
  assert.equal(repeated, old);
  assert.equal(restarts, 1);
  assert.equal(live.filter((t) => t.isConnected).length, 1);
  assert.equal(vm.runInContext('toastLog.list().length', context), 1, 'the original log entry stays deduplicated');
  assert.equal(vm.runInContext('toastLog.list()[0]', context), old._log);
  clock.advance(100);
  assert.equal(old.isConnected, true, 'the first deadline no longer closes the repeated notice');
  clock.advance(5899);
  assert.equal(old.isConnected, true);
  clock.advance(1);
  assert.equal(old.isConnected, false, 'the repeated notice gets exactly 6000 ms');
});

for (const kind of ['hover', 'focus', 'details']) test(`a duplicate preserves ${kind} hold and restarts only after release`, () => {
  const { context, clock, old } = harness();
  const outside = {};
  if (kind === 'hover') old.listeners.get('mouseenter')();
  else if (kind === 'focus') old.listeners.get('focusin')({ relatedTarget: outside });
  else old.listeners.get('toggle')({ target: { open: true } });

  clock.advance(5900);
  assert.equal(context.toast(old.textContent, 'err'), old);
  clock.advance(10000);
  assert.equal(old.isConnected, true, 'a held toast does not count down');

  if (kind === 'hover') old.listeners.get('mouseleave')();
  else if (kind === 'focus') old.listeners.get('focusout')({ relatedTarget: outside });
  else old.listeners.get('toggle')({ target: { open: false } });
  clock.advance(5999);
  assert.equal(old.isConnected, true);
  clock.advance(1);
  assert.equal(old.isConnected, false, 'release starts a fresh full lifetime');
});
