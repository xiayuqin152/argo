import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';

const readJS = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const readCSS = (file) => fs.readFileSync(new URL(`../../css/${file}`, import.meta.url), 'utf8');

test('Spec #1: monitor.js sets aria-modal="true", stops Escape propagation, and traps Tab/Shift+Tab within .monitor-backdrop', () => {
  const src = readJS('monitor.js');
  assert.match(src, /'aria-modal': 'true'/);
  assert.match(src, /if \(e\.key === 'Escape' && !e\.defaultPrevented\) \{ e\.preventDefault\(\); e\.stopPropagation\(\); closeMonitor\(\); return; \}/);
  assert.match(src, /if \(e\.key === 'Tab' && !e\.defaultPrevented && !e\.metaKey && !e\.ctrlKey && !e\.altKey\) \{/);
});

test('Spec #2: quickcommands.js palette traps Tab/Shift+Tab on input and yields to menuOpen()', () => {
  const src = readJS('quickcommands.js');
  assert.match(src, /if \(!dialog\.isTop\(\) \|\| \(typeof menuOpen === 'function' && menuOpen\(\)\)\) return;/);
  assert.match(src, /else if \(e\.key === 'Tab' && !e\.metaKey && !e\.ctrlKey && !e\.altKey\) \{ e\.preventDefault\(\); e\.stopPropagation\(\); if \(document\.activeElement !== input\) input\.focus\(\); \}/);
});

test('Spec #3: activity-timeline binds IME guard + Escape search-clear + Tab focus trap, and stacks at z-index 860 above .restore-bar', () => {
  const js = readJS('activity-timeline.js');
  const css = readCSS('activity-timeline.css');
  assert.match(css, /#activity-timeline\s*\{\s*position:\s*fixed;\s*inset:\s*0;\s*z-index:\s*860;/);
  assert.match(js, /if \(searchIme && typeof bindImeGuard === 'function'\) bindImeGuard\(q, searchIme\);/);
  assert.match(js, /if \(searchEl && \(document\.activeElement === searchEl \|\| e\.target === searchEl\) && \(searchEl\.value \|\| state\.q\)\) \{/);
  assert.match(js, /if \(e\.key === 'Tab' && !e\.metaKey && !e\.ctrlKey && !e\.altKey\) \{/);
});

test('Spec #4: fork.js retryHandOff guards against host switches while preserving cross-host floating-pane forks', async () => {
  const src = readJS('fork.js');
  const start = src.indexOf('// The fork runs;');
  const end = src.indexOf('// openSessionFork');
  assert.ok(start > 0 && end > start);

  let currentHost = 'host-b';
  const hostListeners = [];
  const modals = [];
  const toasts = [];
  let markReject = null;
  let agentsChanged = 0;

  const ctx = vm.createContext({
    activeHostID: () => currentHost,
    apiFor: (hID) => ({
      markHanded: () => new Promise((_res, rej) => { markReject = { hID, rej }; }),
    }),
    bus: {
      on: (ev, fn) => { if (ev === 'host') hostListeners.push(fn); return () => { const i = hostListeners.indexOf(fn); if (i >= 0) hostListeners.splice(i, 1); }; },
      emit: (ev) => { if (ev === 'agents-changed') agentsChanged++; },
    },
    modal: async (opts) => { modals.push(opts); return modals.length === 1; },
    toast: (msg, kind) => toasts.push({ msg, kind }),
    h: (_tag, text) => ({ text }),
  });
  vm.runInContext(`${src.slice(start, end)}\nglobalThis.retryHandOff = retryHandOff;`, ctx);

  // Cross-host floating pane: activeHostID is host-b, sourceHostID is host-a -> first modal MUST still open on host-b!
  const p = ctx.retryHandOff('run-1', 'run-2', 'busy', 'host-a');
  for (let i = 0; i < 6 && !markReject; i++) await Promise.resolve();
  assert.equal(modals.length, 1, 'initial retry modal opens even when sourceHostID !== activeHostID');
  assert.equal(markReject.hID, 'host-a');

  // Switch UI from host-b to host-c while markHanded is in flight, then reject:
  currentHost = 'host-c';
  for (const fn of [...hostListeners]) fn();
  markReject.rej(new Error('network down'));
  await p;

  assert.equal(modals.length, 1, 'stale modal must NOT reopen over host-c after host switch');
  assert.equal(toasts.length, 1);
  assert.equal(toasts[0].kind, 'err');
  assert.match(toasts[0].msg, /未能标为已交接：network down/);
  assert.equal(hostListeners.length, 0, 'bus listener cleaned up in finally');
  assert.equal(agentsChanged, 0);
});
