// Reuse the research counterexample and real TerminalPane/input fixture;
// expose the pinned xterm CompositionHelper the same way viewport-harness does.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { setTimeout as turn } from 'node:timers/promises';
import { createDOM } from './support/overlay-dom.mjs';
import { createImeGuard, bindImeGuard } from '../../js/ime.js';

const read = path => fs.readFileSync(new URL(path, import.meta.url), 'utf8');
const terminalSource = read('../../js/terminals.js');
const part = (source, start, end) => {
  const a = source.indexOf(start), b = source.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, start);
  return source.slice(a, b).replace(/^export /gm, '');
};
const moduleURL = source => 'data:text/javascript;base64,' + Buffer.from(source).toString('base64');
const fixtureURL = new URL('./terminal-reading-input.test.mjs', import.meta.url);
let fixtureSource = fs.readFileSync(fixtureURL, 'utf8');
fixtureSource = fixtureSource.slice(0, fixtureSource.indexOf("for (const stage of ['empty', 'parsed'])"))
  .replace(/from '(\.[^']+)'/g, (_all, path) => `from ${JSON.stringify(new URL(path, fixtureURL).href)}`)
  .replaceAll('import.meta.url', JSON.stringify(fixtureURL.href))
  .replace('p, state, wire, fanout, warnings, dialogs, attachQueued, flush,',
    'context, frames, p, state, wire, fanout, warnings, dialogs, attachQueued, flush,');
const { fixture } = await import(moduleURL(fixtureSource + '\nexport { fixture };'));
const bundle = new URL('../../vendor/xterm/xterm.mjs', import.meta.url);
const xtermSource = fs.readFileSync(bundle, 'utf8').replace("from './deferred-reflow.mjs'",
  `from ${JSON.stringify(new URL('./deferred-reflow.mjs', bundle).href)}`);
assert.ok(xtermSource.includes('var $t=class{constructor(t,e,i,r,n,o)'));
const { CompositionHelper } = await import(moduleURL(xtermSource + '\nexport { $t as CompositionHelper };'));
const noop = () => {};

function inputFixture(t, opts = {}) {
  const f = fixture(t), dom = createDOM(), { p, context } = f;
  dom.Node.prototype.removeChild = function(child) { child.remove(); return child; };
  Object.assign(context, {
    createImeGuard: () => createImeGuard({ schedule: fn => context.requestAnimationFrame(fn) }),
    bindImeGuard, isMac: false, isShiftEnter: opts.isShiftEnter || (() => false),
    ...(opts.isCtrlEnter ? { isCtrlEnter: opts.isCtrlEnter } : {}),
  });
  vm.runInContext(part(terminalSource, 'const termImeBound = ', '// TM-04:'), context);
  p.onKey = opts.onKey || (() => false); // clipboard image lookup is outside this study.
  p.connect = () => { p.sock = { open: true, generation: 1, close: noop, sendJSON: noop }; };
  const attach = () => {
    const core = p.term._core;
    const el = dom.document.createElement('div'), ta = dom.document.createElement('textarea');
    el.className = 'xterm'; dom.document.body.append(el); el.append(ta);
    const view = dom.document.createElement('div'); el.append(view);
    core.textarea = ta; core.element = el;
    core._compositionHelper = new CompositionHelper(ta, view, core._bufferService,
      core.optionsService, core.coreService, { dimensions: { css: { cell: { width: 10, height: 18 } } } });
    core.updateCursorStyle = noop; core._showCursor = noop; // presentation only
    // The production open() registers blur before _bindKeys and bindTerminalIme.
    ta.addEventListener('blur', () => core._handleTextAreaBlur());
    core._bindKeys();
    context.bindTerminalIme(p.term, opts.newline || (() => null), e => p.onKey(e), opts.ctrlEnter || null);
    return { core, ta, el, helper: core._compositionHelper };
  };
  let input = attach();
  const event = (type, init = {}) => dom.dispatch(input.ta, type, init);
  const key = (name = 'Enter', extra = {}) => event('keydown', {
    key: name, code: name, keyCode: name === 'Enter' ? 13 : name.toUpperCase().charCodeAt(0), ...extra,
  });
  const frame = () => { const pending = [...f.frames.values()]; f.frames.clear(); for (const fn of pending) fn(); };
  return { ...f, dom, event, key, frame,
    get input() { return input; },
    async preedit(prefix = '', preedit = 'nihao') {
      input.ta.value = prefix; event('compositionstart');
      input.ta.value = prefix + preedit; event('compositionupdate', { data: preedit });
      await turn(20); // settle xterm's native compositionupdate timer
    },
    commit(value = '你好', data = value) { input.ta.value = value; event('compositionend', { data }); },
    ascii(char) {
      if (!key(char).defaultPrevented) {
        const press = event('keypress', { key: char, charCode: char.charCodeAt(0), which: char.charCodeAt(0) });
        if (!press.defaultPrevented) input.ta.value += char;
      }
    },
    blur() { event('blur'); event('focusout'); dom.document.activeElement = dom.document.body; },
    revive() { p.release(); p.revive(); input = attach(); return input; },
  };
}

test('control: confirmed CJK is sent once; marked and redispatched Enter do not submit', async t => {
  const f = inputFixture(t); await f.preedit();
  f.key('Process', { code: 'Enter', keyCode: 229, isComposing: true });
  f.commit();
  assert.equal(f.key().defaultPrevented, true);
  await turn(20);
  assert.deepEqual(f.wire, [{ text: '你好', user: true }]);
  f.key();
  assert.deepEqual(f.wire, [{ text: '你好', user: true }, { text: '\r', user: true }]);
});

test('the deferred timer still reads the final native textarea update after compositionend', async t => {
  const f = inputFixture(t); await f.preedit();
  f.event('compositionend', { data: '你好' });
  assert.deepEqual(f.wire, []);
  f.input.ta.value = '你好'; await turn(20);
  assert.deepEqual(f.wire, [{ text: '你好', user: true }]);
});

test('compositionend then blur sends committed CJK once before clearing the textarea', async t => {
  const f = inputFixture(t); await f.preedit();
  f.commit(); f.blur();
  assert.deepEqual(f.wire, [{ text: '你好', user: true }], 'blur must preserve the ended composition');
  assert.equal(f.input.ta.value, '');
  f.blur(); await turn(20);
  assert.deepEqual(f.wire, [{ text: '你好', user: true }], 'repeated blur and the old timer cannot resend');
  f.input.ta.focus(); f.key();
  assert.deepEqual(f.wire, [{ text: '你好', user: true }, { text: '\r', user: true }]);
});

test('timer then repeated blur keeps one commit and preserves focus-report ordering', async t => {
  const f = inputFixture(t); await f.preedit(); f.commit(); await turn(20);
  f.input.core.coreService.decPrivateModes.sendFocus = true;
  f.blur(); f.blur(); await turn(20);
  assert.deepEqual(f.wire.map(x => x.text), ['你好', '\x1b[O', '\x1b[O']);
});

test('blur sends pending text before the terminal focus-out report', async t => {
  const f = inputFixture(t); await f.preedit(); f.commit();
  f.input.core.coreService.decPrivateModes.sendFocus = true;
  f.blur(); await turn(20);
  assert.deepEqual(f.wire.map(x => x.text), ['你好', '\x1b[O']);
});

test('ASCII prefix and mixed committed text keep their original textarea boundaries', async t => {
  const f = inputFixture(t); f.ascii('a');
  await f.preedit('a'); f.commit('a你好X', '你好X'); f.blur(); await turn(20);
  f.input.ta.focus(); f.ascii('z');
  assert.deepEqual(f.wire, [
    { text: 'a', user: true }, { text: '你好X', user: true }, { text: 'z', user: true },
  ]);
});

test('deliberate Enter before the timer consumes all committed text once, then submits', async t => {
  const f = inputFixture(t); await f.preedit('', 'a');
  f.commit('你好ABC'); f.key(); f.blur(); await turn(20);
  assert.deepEqual(f.wire, [{ text: '你好ABC', user: true }, { text: '\r', user: true }]);
});

test('active composition blur never promotes preedit into committed input', async t => {
  const f = inputFixture(t); await f.preedit(); f.blur(); await turn(20);
  assert.deepEqual(f.wire, []);
  f.event('compositionend', { data: '' }); await turn(20);
  assert.deepEqual(f.wire, []);
  f.input.ta.focus(); f.ascii('a'); f.key();
  assert.deepEqual(f.wire, [{ text: 'a', user: true }, { text: '\r', user: true }]);
});

for (const blurFirst of [false, true]) {
  test(`cancelled composition never sends stale preedit (blurFirst=${blurFirst})`, async t => {
    const f = inputFixture(t); await f.preedit();
    if (blurFirst) f.blur();
    // compositionend.data is empty on cancel; the textarea may be updated later.
    f.commit('nihao', ''); f.blur(); await turn(20);
    assert.deepEqual(f.wire, [], 'cancel is not a committed nihao');
  });
}

test('cancelled composition also retires its timer without a blur', async t => {
  const f = inputFixture(t); await f.preedit();
  f.event('compositionend', { data: '' }); await turn(20);
  assert.deepEqual(f.wire, []);
});

test('blur before compositionend still accepts a later native commit exactly once', async t => {
  const f = inputFixture(t); await f.preedit(); f.blur();
  assert.deepEqual(f.wire, []);
  f.commit(); await turn(20); f.blur();
  assert.deepEqual(f.wire, [{ text: '你好', user: true }]);
});

test('next composition starts at the old end; blur cannot send its active preedit', async t => {
  const f = inputFixture(t); await f.preedit(); f.commit();
  f.event('compositionstart');
  f.input.ta.value = '你好shi'; f.event('compositionupdate', { data: 'shi' });
  f.blur(); await turn(20);
  assert.deepEqual(f.wire, [{ text: '你好', user: true }]);
  f.event('compositionend', { data: '' }); await turn(20);
  assert.deepEqual(f.wire, [{ text: '你好', user: true }]);
});

test('an old timer cannot consume the following ended composition', async t => {
  const f = inputFixture(t); await f.preedit(); f.commit(); f.blur();
  // This checkpoint runs after the old timer but before the next end's timer.
  const checkpoint = new Promise((resolve, reject) => setTimeout(() => {
    try { assert.deepEqual(f.wire, [{ text: '你好', user: true }]); resolve(); }
    catch (error) { reject(error); }
  }, 0));
  f.event('compositionstart'); f.commit('世界');
  await checkpoint; await turn(20);
  assert.deepEqual(f.wire, [{ text: '你好', user: true }, { text: '世界', user: true }]);
});

for (const next of ['blur', 'composition']) {
  test(`xterm's already-sent 229 fallback is not duplicated on ${next}`, async t => {
    const f = inputFixture(t);
    // Exercise the pinned helper's native-229 fallback, below Loom's Process-key guard.
    // It can finish after compositionend, before that end's deferred submission.
    f.input.helper.keydown({ keyCode: 229 });
    const listener = f.p.term.onData(data => {
      if (data !== 'A') return;
      listener.dispose();
      assert.equal(f.input.helper._dataAlreadySent, 'A');
      if (next === 'blur') f.blur();
      else { f.event('compositionstart'); f.commit('A你好', '你好'); }
    });
    t.after(() => listener.dispose());
    f.event('compositionstart'); f.commit('A');
    await turn(30);
    assert.deepEqual(f.wire, next === 'blur' ? [{ text: 'A', user: true }] : [
      { text: 'A', user: true }, { text: '你好', user: true },
    ]);
  });
}

for (const flushBeforeRelease of [false, true]) {
  test(`release/revive keeps the old core's data ownership (flushed=${flushBeforeRelease})`, async t => {
    const f = inputFixture(t); await f.preedit(); f.commit();
    if (flushBeforeRelease) f.blur();
    const old = f.input; f.revive(); await turn(20);
    assert.notEqual(f.input.core, old.core);
    const expected = flushBeforeRelease ? [{ text: '你好', user: true }] : [];
    assert.deepEqual(f.wire, expected, 'retired callbacks never send into the revived pane');
    f.key(); expected.push({ text: '\r', user: true });
    assert.deepEqual(f.wire, expected);
    await f.preedit(); f.commit(); await turn(20);
    expected.push({ text: '你好', user: true });
    assert.deepEqual(f.wire, expected);
  });
}

test('blur flush stays on its original pane and honors input ownership', async t => {
  const from = inputFixture(t), target = inputFixture(t);
  await from.preedit(); from.commit(); target.input.ta.focus(); from.blur(); await turn(20);
  assert.deepEqual(from.wire, [{ text: '你好', user: true }]);
  assert.deepEqual(target.wire, []);
  from.p.info.agent = { engine: 'test' }; from.state.handed = true;
  await from.preedit(); from.commit(); from.blur(); await turn(20);
  assert.deepEqual(from.wire, [{ text: '你好', user: true }], 'flush uses the existing InputHold policy');
});

for (const finish of ['blur', 'Enter', 'next composition', 'timer']) {
  test(`R1: ${finish} uses confirmed data while the textarea still contains preedit`, async t => {
    const f = inputFixture(t); await f.preedit();
    f.event('compositionend', { data: '你好' });
    if (finish === 'blur') f.blur();
    else if (finish === 'Enter') f.key();
    else if (finish === 'next composition') f.event('compositionstart');
    else await turn(20);
    const expected = [{ text: '你好', user: true }];
    if (finish === 'Enter') expected.push({ text: '\r', user: true });
    assert.deepEqual(f.wire, expected, 'ENDED_CJK_MUST_SURVIVE_BEFORE_FINAL_VALUE_UPDATE');
    if (finish === 'next composition') {
      f.commit('你好世界', '世界'); f.blur(); expected.push({ text: '世界', user: true });
    } else f.input.ta.value = '你好'; // late native update cannot revive the consumed record
    await turn(20);
    assert.deepEqual(f.wire, expected);
  });
}

test('R1: preedit starting with confirmed data does not establish a completed textarea boundary', async t => {
  const f = inputFixture(t); await f.preedit('前🙂:', 'nihao');
  f.event('compositionend', { data: 'ni' }); f.blur();
  f.input.ta.value = '前🙂:ni'; await turn(20);
  assert.deepEqual(f.wire, [{ text: 'ni', user: true }], 'the unconfirmed hao suffix must not be sent');
});

test('R1: confirmed textarea boundary preserves offset and already-sent astral text', async t => {
  const f = inputFixture(t);
  f.input.ta.value = '前🙂:';
  f.input.helper.keydown({ keyCode: 229 });
  const listener = f.p.term.onData(data => {
    if (data !== 'A🙂') return;
    assert.equal(f.input.helper._dataAlreadySent, 'A🙂');
    f.input.ta.value = '前🙂:A🙂你𠀀B'; f.blur();
  });
  t.after(() => listener.dispose());
  f.event('compositionstart'); f.commit('前🙂:A🙂', 'A🙂');
  await turn(30);
  assert.deepEqual(f.wire, [{ text: 'A🙂', user: true }, { text: '你𠀀B', user: true }]);
});

test('UX-05: direct-commit CJK punctuation via keyCode 229 reaches xterm and immediate Enter submits', async t => {
  const f = inputFixture(t);
  for (const [char, code] of [['，', 'Comma'], ['。', 'Period'], ['？', 'Slash'], ['！', 'Digit1'], ['……', 'Digit6']]) {
    f.key('Process', { code, keyCode: 229, isComposing: false });
    f.input.ta.value += char;
    await turn(20);
  }
  assert.deepEqual(f.wire.map(x => x.text), ['，', '。', '？', '！', '……']);
  f.key('Enter', { code: 'Enter', keyCode: 13 });
  assert.deepEqual(f.wire.map(x => x.text), ['，', '。', '？', '！', '……', '\r']);
});

test('UX-05: Space and Digit1 candidate commit allows immediate Enter without swallowing', async t => {
  for (const code of ['Space', 'Digit1']) {
    const f = inputFixture(t);
    await f.preedit();
    f.key('Process', { code, keyCode: 229, isComposing: true });
    f.commit('你好');
    f.key('Enter', { code: 'Enter', keyCode: 13 });
    await turn(20);
    assert.deepEqual(f.wire.map(x => x.text), ['你好', '\r'], `Enter immediately after ${code} commit must submit`);
  }
});

test('UX-05: first keystroke of pinyin composition (Process/229 before compositionstart) does not leak preedit', async t => {
  const f = inputFixture(t);
  f.key('Process', { code: 'KeyN', keyCode: 229, isComposing: false });
  f.event('compositionstart');
  f.input.ta.value = 'n';
  f.event('compositionupdate', { data: 'n' });
  await turn(20);
  assert.deepEqual(f.wire, [], 'preedit must not leak before compositionend');
  f.commit('你');
  await turn(20);
  assert.deepEqual(f.wire, [{ text: '你', user: true }]);
});

test('UX-05: non-composing late WKWebView Enter/229 and Process/229 with Enter codes stay blocked', async t => {
  const f = inputFixture(t);
  for (const init of [
    { key: 'Enter', code: 'Enter', keyCode: 229, isComposing: false },
    { key: 'Process', code: 'Enter', keyCode: 229, isComposing: false },
    { key: 'Process', code: 'NumpadEnter', keyCode: 229, isComposing: false },
  ]) {
    f.key(init.key, init);
    f.input.ta.value = 'x';
    await turn(20);
    f.input.ta.value = '';
  }
  assert.deepEqual(f.wire, [], 'late Enter/229 must never fall through to xterm');
});

test('bindTerminalIme flushes pending IME composition synchronously before Shift+Enter, Ctrl+Enter, and onKey', async t => {
  const { isShiftEnter, isCtrlEnter, ESC_CR, CTRL_ENTER } = await import('../../js/shiftenter.js');

  // Ctrl+Enter immediately after compositionend (before 0ms timer) sends CJK before CSI-u Ctrl+Enter.
  {
    const f = inputFixture(t, {
      isShiftEnter, isCtrlEnter,
      newline: () => ESC_CR,
      ctrlEnter: () => CTRL_ENTER,
    });
    await f.preedit();
    f.commit('你好');
    // Bare Control modifier keydown does not flush early.
    f.key('Control', { code: 'ControlLeft', keyCode: 17, ctrlKey: true });
    assert.deepEqual(f.wire, [], 'bare Control keydown waits for chord or timer');
    f.key('Enter', { code: 'Enter', keyCode: 13, ctrlKey: true });
    await turn(20);
    assert.deepEqual(f.wire.map(x => x.text), ['你好', CTRL_ENTER], 'committed CJK must precede Ctrl+Enter');
  }

  // Shift+Enter immediately after compositionend sends CJK before ESC CR.
  {
    const f = inputFixture(t, {
      isShiftEnter, isCtrlEnter,
      newline: () => ESC_CR,
      ctrlEnter: () => CTRL_ENTER,
    });
    await f.preedit();
    f.commit('世界');
    f.key('Enter', { code: 'Enter', keyCode: 13, shiftKey: true });
    await turn(20);
    assert.deepEqual(f.wire.map(x => x.text), ['世界', ESC_CR], 'committed CJK must precede Shift+Enter');
  }

  // onKey handler sees pending composition already flushed before its action runs.
  {
    const events = [];
    const f = inputFixture(t, {
      onKey(e) {
        if (e.ctrlKey && e.key === 'v') {
          events.push({ at: 'onKey', wire: f.wire.map(x => x.text) });
          return true;
        }
        return false;
      },
    });
    await f.preedit();
    f.commit('测试');
    f.key('v', { code: 'KeyV', keyCode: 86, ctrlKey: true });
    await turn(20);
    assert.deepEqual(events, [{ at: 'onKey', wire: ['测试'] }], 'onKey runs after committed CJK has been flushed');
    assert.deepEqual(f.wire.map(x => x.text), ['测试']);
  }
});

test('bindTerminalIme blocks IME Enter on keypress while preserving ordinary ASCII keypress during pending carry', async t => {
  // Composing or pending Enter keypress must not leak CR to xterm.
  {
    const f = inputFixture(t);
    await f.preedit();
    f.event('keypress', { key: 'a', charCode: 97, keyCode: 97, which: 97 });
    assert.deepEqual(f.wire, [], 'keypress during active guard.composing is blocked');
    f.key('Process', { code: 'Enter', keyCode: 229, isComposing: true });
    f.commit('你好');
    // WebKit may dispatch a keypress for the confirming Enter while guard.pending() is armed.
    f.event('keypress', { key: 'Enter', charCode: 13, keyCode: 13, which: 13 });
    f.event('keypress', { key: '', charCode: 13, keyCode: 0, which: 13 });
    await turn(20);
    assert.deepEqual(f.wire.map(x => x.text), ['你好'], 'pending IME Enter keypress must not emit CR');
  }

  // Ordinary ASCII keypress while guard.pending() is armed (before next frame) still reaches xterm.
  {
    const f = inputFixture(t);
    await f.preedit();
    f.key('Process', { code: 'Enter', keyCode: 229, isComposing: true });
    f.commit('你好');
    await turn(20);
    // Simulate a non-Enter keyup that keeps pending armed until the next animation frame (ime.test.mjs:99-109).
    f.event('keyup', { key: '1', keyCode: 49 });
    f.ascii('a');
    assert.deepEqual(f.wire.map(x => x.text), ['你好', 'a'], 'ordinary ASCII keypress passes through while pending carry waits for frame');
  }
});

test('CJK shifted punctuation (Shift+? -> ？, Shift+1 -> ！, Shift+; -> ：) sends on the first press in all WebKit event orders', async t => {
  // 1. WebKit dispatches Shift keydown (16), then synchronous insertText input (composed: true) BEFORE keydown(229).
  {
    const f = inputFixture(t);
    for (const [char, code] of [['？', 'Slash'], ['！', 'Digit1'], ['：', 'Semicolon']]) {
      f.key('Shift', { code: 'ShiftLeft', keyCode: 16, shiftKey: true });
      f.input.ta.value += char;
      f.event('input', { data: char, inputType: 'insertText', composed: true });
      f.key('Process', { code, keyCode: 229, shiftKey: true, isComposing: false });
      f.event('keyup', { key: 'Process', code, keyCode: 229, shiftKey: true });
      f.event('keyup', { key: 'Shift', code: 'ShiftLeft', keyCode: 16, shiftKey: false });
      await turn(20);
    }
    assert.deepEqual(f.wire.map(x => x.text), ['？', '！', '：'], 'first Shift+punctuation press must never be dropped');
  }

  // 2. Active Pinyin preedit ("wenhao") committed directly by pressing Shift+? ("问号？") — Order W1 (keydown 229 -> compositionend -> textarea + input).
  {
    const f = inputFixture(t);
    await f.preedit('', 'wenhao');
    f.key('Shift', { code: 'ShiftLeft', keyCode: 16, shiftKey: true });
    f.key('Process', { code: 'Slash', keyCode: 229, shiftKey: true, isComposing: true });
    // compositionend fires while textarea still holds preedit "wenhao", then WebKit writes "问号？".
    f.event('compositionend', { data: '问号' });
    f.input.ta.value = '问号？';
    f.event('input', { data: '？', inputType: 'insertText', composed: true });
    await turn(20);
    assert.deepEqual(f.wire.map(x => x.text), ['问号？'], 'Pinyin preedit + Shift+? commits phrase and ？ together on first press (Order W1)');
  }

  // 3. Active Pinyin preedit ("wenhao") committed directly by pressing Shift+? ("问号？") — Order W2 (compositionend -> textarea + input -> keydown 229).
  {
    const f = inputFixture(t);
    await f.preedit('', 'wenhao');
    f.key('Shift', { code: 'ShiftLeft', keyCode: 16, shiftKey: true });
    f.event('compositionend', { data: '问号' });
    f.input.ta.value = '问号？';
    f.event('input', { data: '？', inputType: 'insertText', composed: true });
    f.key('Process', { code: 'Slash', keyCode: 229, shiftKey: true, isComposing: false });
    await turn(20);
    assert.deepEqual(f.wire.map(x => x.text), ['问号？'], 'Pinyin preedit + Shift+? commits phrase and ？ in exact order without duplicate (Order W2)');
  }

  // 4. Standalone keydown(229, isComposing: true) without compositionstart + helper textarea selection replacement.
  {
    const f = inputFixture(t);
    f.input.ta.value = 'selected_old_copy';
    f.input.ta.selectionStart = 0;
    f.input.ta.selectionEnd = f.input.ta.value.length;
    f.key('Process', { code: 'Slash', keyCode: 229, shiftKey: true, isComposing: true });
    f.input.ta.value = '？';
    f.input.ta.selectionStart = 1;
    f.input.ta.selectionEnd = 1;
    await turn(20);
    assert.deepEqual(f.wire.map(x => x.text), ['？'], 'replacing selected helper textarea text with ？ must send ？ instead of DEL');
  }
});
