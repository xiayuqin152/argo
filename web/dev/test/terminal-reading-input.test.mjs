// Real xterm input/paste events and Pane/Flow/Batch. Only transport and UI choices are controlled.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { switchTimings } from '../../js/terminal-switch-timing.js';
import { Terminal } from '../../vendor/xterm/xterm.mjs';
import { Unicode11Addon } from '../../vendor/xterm/addon-unicode11.mjs';
import { TermFlow } from '../../js/termflow.js';
import { TermBatch } from '../../js/termbatch.js';
import { InputHold } from '../../js/clip-model.js';
import { frameBatcher, joinBytes, splitInput, INPUT_MAX } from '../../js/inputbatch.js';
import { stripPasteMarkers, pasteDecision, pasteGuard, pasteLarge, pasteMatchesSelection, referenceFor } from '../../js/linkage.js';
import { tidyAgentCopy } from '../../js/termselect.js';
import { isMouseReport } from '../../js/broadcast.js';

const noop = () => {};
const bytes = text => new TextEncoder().encode(text);
const drain = term => new Promise(resolve => term.write('', resolve));
const turn = () => new Promise(setImmediate);
const lines = (start = 0) => Array.from({ length: 120 }, (_, i) => `ROW-${String(i + start).padStart(6, '0')}-xxxxxxxxx\r\n`).join('');
const deferred = () => { let resolve; const promise = new Promise(yes => { resolve = yes; }); return { promise, resolve }; };
const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const klass = source.slice(source.indexOf('class TerminalPane {'), source.indexOf("registerPaneType('terminal'"));
class Addon { activate() {} dispose() {} fit() {} restart() {} output() {} scroll() {} }

function fixture(t) {
  const frames = new Map(), ready = [], wire = [], fanout = [], warnings = [], dialogs = [];
  let frameID = 0, choice;
  const schedule = fn => { frames.set(++frameID, fn); return frameID; };
  const cancel = id => frames.delete(id);
  const batch = new TermBatch({ schedule, cancel, scheduleHidden: schedule, cancelHidden: cancel, isHidden: () => false });
  const state = { handed: false };
  const context = vm.createContext({
    app: { settings: { termScrollback: 300, termLineHeight: 1 }, wsId: 'workspace' },
    switchTimings, Terminal, Unicode11Addon, TermFlow, AbortController, Uint8Array, TextEncoder, TextDecoder,
    WORD_SEPARATOR: '', HIGHLIGHT_LIMIT: 100, fontFamilyFor: () => 'monospace', termFontSize: () => 14,
    optionIsMeta: () => false, minContrast: () => 4.5, screenReader: () => false,
    OverlayScrollbarFitAddon: Addon, SearchAddon: Addon, TermMask: Addon,
    bindXtermTheme: () => noop, shortcutOf: () => '', bgPump: noop, bgNoteInput: noop,
    requestAnimationFrame: schedule, cancelAnimationFrame: id => frames.delete(id), clearTimeout, queueMicrotask,
    document: { hidden: false }, termBatch: batch, termStat: () => ({ writes: 0, writeBytes: 0 }),
    closeTerminalSearch: noop, closeTermHints: noop, pool: { touch: noop }, poolKey: id => id,
    floating: null, isFloating: () => false, enc: new TextEncoder(), bus: { emit: noop },
    inputHold: () => state.handed, isXtermMouseReport: isMouseReport, INPUT_MAX, splitInput,
    stripPasteMarkers, pasteDecision, pasteGuard, pasteLarge, pasteMatchesSelection, referenceFor, tidyAgentCopy,
    pasteWatchers: [], agentPaste: null, activeHostID: () => 'scratch', lastSelection: () => null,
    termCtx: { bound: () => ({ get: () => 'ctx' }) }, tabOf: () => null, broadcasts: new Map(),
    pasteModes: p => ({ pane: p, bracketedMode: p.bracketedMode, alternate: false }),
    h: () => ({}), noteBroadcastConfirmed: noop,
    modal: options => { dialogs.push(options); assert.ok(choice); return choice.promise; },
    toast: text => warnings.push(text), toastError: (text, error) => { throw Error(text + error); },
  });
  const Pane = vm.runInContext(klass + '\nTerminalPane', context);
  const p = Object.create(Pane.prototype);
  Object.assign(p, {
    id: 'reading-input', key: 'terminal:reading-input', kind: 'terminal', hostID: 'scratch', info: { alive: true },
    host: { isConnected: true, offsetWidth: 800, offsetHeight: 240, append: noop, textContent: '' },
    el: { remove: noop, querySelector: () => null }, newOut: { hidden: true }, topNote: { hidden: true },
    endPointerDrag: noop, dropWebgl: noop, cancelGeometryInput: noop, cancelCwdObservation: noop,
    reattachWebgl: noop, refit: noop, opened: true, isOnScreen: () => false,
    sock: { open: true, generation: 1, close() { this.open = false; }, sendJSON: noop },
    claimOnActivity: noop, fanOut: (text, options) => fanout.push({ text, ...options }),
    cwdSoon: noop, observeStartup: noop, broadcastTargets: () => ({ targets: [] }),
  });
  p.inputHold = new InputHold({ run: ({ d, user, source }) => p.takeInput(d, user, source), settle: noop });
  p.wheelFrame = frameBatcher(all => p.sendNow(all), schedule, joinBytes);
  const record = (parts, user) => { for (const b of parts) wire.push({ text: new TextDecoder().decode(b), user }); return Promise.resolve(true); };
  p.inputQueue = () => ({ push: (b, user) => record([b], user), pushAll: record });
  p.blocks = { feed: (b, done) => p.write(b, done), reset: noop };
  p.makeTerm();
  p.term._core.textarea = { value: '' }; // xterm paste clears its native textarea.
  const attachQueued = text => {
    p.syncing = true; p.flow.open();
    const b = bytes(text);
    assert.equal(p.flow.snapshot({ offset: 0, end: b.length, cols: 20, rows: 6, sizes: [], resume: false, prefix: 0 }), true);
    p.flow.data(b);
  };
  const flush = async () => { batch.flushAll(); await drain(p.term); };
  t.after(() => {
    p.release(); frames.clear();
    assert.equal(batch.pending, 0);
  });
  return {
    p, state, wire, fanout, warnings, dialogs, attachQueued, flush,
    ask() { choice = deferred(); return choice; },
    async pending(stage) {
      attachQueued(lines()); await flush(); p.term.scrollToLine(40);
      p.blocks.feed = (b, done) => p.write(b, () => ready.push(done));
      attachQueued(lines(1000));
      if (stage === 'parsed') await flush();
      assert.equal(p.readBack, true);
    },
    async finish(cancelled) {
      await flush(); assert.equal(ready.length, 1); ready.shift()(); await drain(p.term);
      assert.equal(p.term.buffer.active.baseY, 115);
      assert.equal(p.term.buffer.active.viewportY, cancelled ? 115 : 0);
      assert.equal(p.readBack, false);
    },
  };
}

for (const stage of ['empty', 'parsed']) {
  for (const kind of ['native', 'raw', 'processed', 'wheel-batched']) {
    test(`accepted ${kind} input cancels replay restoration in ${stage} screen`, async t => {
      const f = fixture(t), { p } = f; await f.pending(stage);
      if (kind === 'processed') {
        p.info.agent = { engine: 'test' };
        assert.equal(p.pasteText('one\ntwo'), true);
      } else if (kind === 'raw') p.pasteRaw('paste-body');
      else {
        if (kind === 'wheel-batched') p.batchInput();
        p.term.input('K', true);
      }
      assert.equal(p.readBack, false, 'local acceptance supersedes pending restoration without a scroll event');
      if (kind === 'wheel-batched') { assert.equal(f.wire.length, 0); p.wheelFrame.flush(); }
      const expected = kind === 'processed' ? '\x1b[200~one\rtwo\x1b[201~' : kind === 'raw' ? 'paste-body' : 'K';
      assert.deepEqual(f.wire, [{ text: expected, user: true }]);
      assert.equal(p.term.options.scrollOnUserInput, true);
      await f.finish(true);
    });
  }

  test(`protocol replies and suppressed mouse reports keep restoration in ${stage} screen`, async t => {
    const f = fixture(t), { p } = f; await f.pending(stage);
    p.suppressMouseReports = true;
    p.term.input('\x1b[<0;1;1M', true);
    assert.equal(f.wire.length, 0); assert.equal(p.readBack, true);
    p.term.input('reply', false);
    assert.deepEqual(f.wire, [{ text: 'reply', user: false }]);
    assert.equal(p.readBack, true);
    await f.finish(false);
  });

  test(`held and refused native/raw input keeps restoration in ${stage} screen`, async t => {
    const f = fixture(t), { p } = f; await f.pending(stage);
    p.info.agent = { engine: 'test' }; f.state.handed = true;
    p.term.input('K', true); p.pasteRaw('paste-body');
    assert.equal(f.wire.length, 0); assert.equal(p.readBack, true);
    const answer = deferred(); p.inputHold.decide(answer.promise);
    f.state.handed = false;
    p.term.input('held', true); assert.equal(p.readBack, true);
    p.inputHold.drop(); answer.resolve(null); await turn();
    assert.equal(f.wire.length, 0); assert.equal(p.readBack, true);
    p.term.options.disableStdin = true; p.term.input('disabled', true);
    assert.equal(f.wire.length, 0); assert.equal(p.readBack, true);
    await f.finish(false);
  });
}

test('held raw input cancels restoration only when released to the input queue', async t => {
  const f = fixture(t), { p } = f; await f.pending('empty');
  const answer = deferred(); p.inputHold.decide(answer.promise); p.pasteRaw('held-paste');
  assert.equal(f.wire.length, 0); assert.equal(p.readBack, true);
  answer.resolve(null); await turn();
  assert.deepEqual(f.wire, [{ text: 'held-paste', user: true }]);
  assert.equal(p.readBack, false); await f.finish(true);
});

for (const action of ['cancel', 'expired', 'one', 'run']) {
  test(`text confirmation ${action} preserves or cancels restoration at acceptance`, async t => {
    const f = fixture(t), { p } = f; await f.pending('parsed');
    const answer = f.ask(); let valid = true;
    await p.pasteText('stale', { valid: () => false });
    assert.equal(p.readBack, true); assert.equal(f.wire.length, 0);
    await p.pasteText('native-fallback'); // False leaves text for xterm; it has not accepted bytes yet.
    assert.equal(p.readBack, true); assert.equal(f.wire.length, 0);
    assert.equal(p.pasteText('one\ntwo', { valid: () => valid }), true);
    assert.equal(f.dialogs.length, 1); assert.equal(p.readBack, true);
    if (action === 'expired') valid = false;
    answer.resolve(action === 'cancel' ? null : action === 'expired' ? 'run' : action);
    await turn();
    const accepted = action === 'one' || action === 'run';
    assert.equal(p.readBack, !accepted);
    assert.deepEqual(f.wire, accepted ? [{ text: action === 'one' ? 'one two' : 'one\rtwo', user: true }] : []);
    await f.finish(accepted);
  });
}

test('empty and oversized byte input keep pending restoration before size rejection', async t => {
  const f = fixture(t), { p } = f; await f.pending('empty');
  p.sendInput(new Uint8Array(0), true);
  assert.equal(p.readBack, true);
  f.wire.length = 0;
  p.sendInput(new Uint8Array(INPUT_MAX + 1), true);
  assert.equal(p.readBack, true); assert.equal(f.wire.length, 0);
  assert.match(f.warnings.at(-1), /8 MiB/);
  await f.finish(false);
});

test('oversized processed paste is rejected without cancelling restoration', async t => {
  const f = fixture(t), { p } = f; await f.pending('empty');
  p.info.agent = { engine: 'test' };
  assert.equal(p.pasteText('x'.repeat(INPUT_MAX) + '\n'), true);
  assert.equal(p.readBack, true); assert.equal(f.wire.length, 0);
  assert.match(f.warnings.at(-1), /8 MiB/);
  await f.finish(false);
});

test('input at the existing byte limit is accepted and cancels restoration', async t => {
  const f = fixture(t), { p } = f; await f.pending('empty');
  p.sendInput(new Uint8Array(INPUT_MAX), true);
  assert.equal(p.readBack, false);
  assert.equal(f.wire.reduce((n, item) => n + item.text.length, 0), INPUT_MAX);
  assert.ok(f.wire.every(item => item.user === true));
  assert.deepEqual(f.warnings, []);
  await f.finish(true);
});

test('UX-27: unmanaged CLI gets bracketed multi-line paste, TUI copy cleanup, and VS Code reference paste using unmanaged cwd', async t => {
  const f = fixture(t), { p, wire, dialogs } = f;
  p.ws = 'workspace';
  p.info = { alive: true, cwd: '/repo', cwdNow: '/repo', unmanaged: { engine: 'claude', cwd: '/repo/sub' } };
  assert.equal(p.bracketedMode, false);

  // Single line without newline returns false (no needless bracketing).
  assert.equal(p.pasteText('plain'), false);
  assert.deepEqual(wire, []);

  // Multi-line paste wraps in bracketed paste without pasteGuard confirmation.
  assert.equal(p.pasteText('line1\nline2'), true);
  assert.equal(dialogs.length, 0);
  assert.deepEqual(wire, [{ text: '\x1b[200~line1\rline2\x1b[201~', user: true }]);

  // Single line with trailing newline wraps in bracketed paste.
  wire.length = 0;
  assert.equal(p.pasteText('cmd\n'), true);
  assert.deepEqual(wire, [{ text: '\x1b[200~cmd\r\x1b[201~', user: true }]);

  // TUI copy cleanup strips Claude ⏺/⎿ markers on unmanaged panes, not plain shells.
  p.term.hasSelection = () => true;
  p.term.getSelection = () => '⏺ 第一行\n  第二行';
  p.term.getSelectionPosition = () => ({ start: { x: 0 } });
  const tidied = p.tidySelection();
  assert.ok(tidied && !tidied.includes('⏺'), 'unmanaged Agent cleans TUI markers');
  p.info.unmanaged = null;
  assert.equal(p.tidySelection(), null, 'plain shell keeps raw copy');
});
