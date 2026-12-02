import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { Terminal as Xterm } from '../../vendor/xterm/xterm.mjs';
import { orderedInput, splitInput, INPUT_CHUNK, INPUT_MAX, INPUT_HTTP_TIMEOUT_MS } from '../../js/inputbatch.js';
import { parseOsc52, osc52Accepted, isControlV, InputHold, clipboardImageFile, OSC52_MAX, pastedImages, tooManyImagesText, PASTE_IMAGE_TYPES, PASTE_IMAGE_MAX } from '../../js/clip-model.js';

const b64 = (s) => Buffer.from(s, 'utf8').toString('base64');

test('OSC 52 write decodes base64 UTF-8 text for every selection name', () => {
  assert.deepEqual(parseOsc52('c;' + b64('hi')), { kind: 'write', text: 'hi' });
  assert.deepEqual(parseOsc52(';' + b64('默认')), { kind: 'write', text: '默认' });
  assert.deepEqual(parseOsc52('p;' + b64('x')), { kind: 'write', text: 'x' });
  assert.deepEqual(parseOsc52('s0;' + b64('y')), { kind: 'write', text: 'y' });
  // tmux/screen may wrap long base64; whitespace is not part of the payload.
  const wrapped = b64('a long line of text').replace(/(.{8})/g, '$1\n');
  assert.deepEqual(parseOsc52('c;' + wrapped), { kind: 'write', text: 'a long line of text' });
});

test('OSC 52 query and clear are never acted on', () => {
  assert.deepEqual(parseOsc52('c;?'), { kind: 'ignore', why: 'query' });
  assert.deepEqual(parseOsc52(';?'), { kind: 'ignore', why: 'query' });
  assert.deepEqual(parseOsc52('c;'), { kind: 'ignore', why: 'clear' });
});

test('OSC 52 malformed payloads are ignored', () => {
  for (const bad of ['', 'c', 'x;' + b64('a'), 'c;!!!', 'c;abcde', 'c;' + '='.repeat(4), null, 42]) {
    assert.equal(parseOsc52(bad).kind, 'ignore', JSON.stringify(bad));
  }
});

test('OSC 52 write is limited to 1 MiB of decoded bytes', () => {
  assert.equal(OSC52_MAX, 1 << 20);
  const atLimit = Buffer.alloc(OSC52_MAX, 'a').toString('base64');
  const r = parseOsc52('c;' + atLimit);
  assert.equal(r.kind, 'write');
  assert.equal(r.text.length, OSC52_MAX);
  assert.deepEqual(parseOsc52('c;' + Buffer.alloc(OSC52_MAX + 1, 'a').toString('base64')), { kind: 'tooLarge' });
  // Refused by length before decoding, even when the base64 is not valid.
  assert.deepEqual(parseOsc52('c;' + '!'.repeat(4 * Math.ceil(OSC52_MAX / 3) + 4)), { kind: 'tooLarge' });
});

test('only a live, visible, focused pane in the active window may write', () => {
  const ok = { replaying: false, visible: true, focusedPane: true, windowActive: true };
  assert.equal(osc52Accepted(ok), true);
  assert.equal(osc52Accepted({ ...ok, replaying: true }), false, 'replayed old output');
  assert.equal(osc52Accepted({ ...ok, visible: false }), false, 'background tab or workspace');
  assert.equal(osc52Accepted({ ...ok, focusedPane: false }), false, 'another split pane is focused');
  assert.equal(osc52Accepted({ ...ok, windowActive: false }), false, 'window not active');
});

test('⌃V is plain control+v only', () => {
  const k = (o) => ({ type: 'keydown', key: 'v', ctrlKey: true, ...o });
  assert.equal(isControlV(k()), true);
  assert.equal(isControlV(k({ key: 'V' })), true);
  assert.equal(isControlV(k({ metaKey: true })), false, '⌘⌃V');
  assert.equal(isControlV(k({ ctrlKey: false, metaKey: true })), false, '⌘V');
  assert.equal(isControlV(k({ shiftKey: true })), false);
  assert.equal(isControlV(k({ altKey: true })), false);
  assert.equal(isControlV(k({ isComposing: true })), false);
  assert.equal(isControlV(k({ type: 'keyup' })), false);
  assert.equal(isControlV(k({ key: 'c' })), false);
});

test('input behind a pending ⌃V keeps its order', async () => {
  const out = [];
  const hold = new InputHold({ run: (x) => out.push(x), settle: (a) => out.push('⌃V:' + a) });
  assert.equal(hold.push('a'), false, 'nothing pending: forward now');
  let answer;
  hold.decide(new Promise((r) => { answer = r; }));
  assert.equal(hold.holding, true);
  assert.equal(hold.push('b'), true);
  hold.decide(Promise.resolve('second'));
  assert.equal(hold.push('c'), true);
  await new Promise((r) => setTimeout(r, 5));
  assert.deepEqual(out, [], 'nothing overtakes the first ⌃V');
  answer('first');
  await new Promise((r) => setTimeout(r, 5));
  assert.deepEqual(out, ['⌃V:first', 'b', '⌃V:second', 'c']);
  assert.equal(hold.holding, false);
  assert.equal(hold.push('d'), false);
});

test('a failed answer settles as none and a dropped hold sends nothing', async () => {
  const out = [];
  const hold = new InputHold({ run: (x) => out.push(x), settle: (a) => out.push(a) });
  hold.decide(Promise.reject(new Error('x')));
  hold.push('k');
  await new Promise((r) => setTimeout(r, 5));
  assert.deepEqual(out, [null, 'k']);
  let answer;
  hold.decide(new Promise((r) => { answer = r; }));
  hold.push('lost');
  hold.drop();
  answer('late');
  await new Promise((r) => setTimeout(r, 5));
  assert.deepEqual(out, [null, 'k']);
  assert.equal(hold.holding, false);
});

test('clipboard image becomes a PNG File for the existing upload', async () => {
  const png = Buffer.from('89504e470d0a1a0a', 'hex');
  const f = clipboardImageFile(png.toString('base64'));
  assert.equal(f.type, 'image/png');
  assert.deepEqual(Buffer.from(await f.arrayBuffer()), png);
  assert.equal(clipboardImageFile(''), null);
  assert.equal(clipboardImageFile(undefined), null);
  assert.equal(clipboardImageFile('@@@'), null);
  assert.equal(clipboardImageFile(' '), null);

  // Verify both Uint8Array.fromBase64 and atob fallback paths behave identically.
  const origFromBase64 = Uint8Array.fromBase64;
  try {
    let usedFromBase64 = false;
    Uint8Array.fromBase64 = (str) => {
      usedFromBase64 = true;
      if (str === ' ') return new Uint8Array(0);
      if (str === '@@@') throw new SyntaxError('invalid base64');
      return new Uint8Array(Buffer.from(str, 'base64'));
    };
    const fast = clipboardImageFile(png.toString('base64'));
    assert.equal(usedFromBase64, true);
    assert.deepEqual(Buffer.from(await fast.arrayBuffer()), png);
    assert.equal(clipboardImageFile(' '), null);
    assert.equal(clipboardImageFile('@@@'), null);

    Uint8Array.fromBase64 = undefined;
    const fallback = clipboardImageFile(png.toString('base64'));
    assert.deepEqual(Buffer.from(await fallback.arrayBuffer()), png);
    assert.equal(clipboardImageFile(' '), null);
    assert.equal(clipboardImageFile('@@@'), null);
  } finally {
    if (origFromBase64 === undefined) delete Uint8Array.fromBase64;
    else Uint8Array.fromBase64 = origFromBase64;
  }
});

test('mixed pasted image files expose skipped formats without classifying text as an image', () => {
  const png = { type: 'image/png' }, tiff = { type: 'image/tiff' };
  const pick = pastedImages([png, tiff, { type: 'text/plain' }, { type: '' }]);
  assert.deepEqual(pick.images, [png]);
  assert.equal(pick.unsupported, 1);
  for (const files of [[], null, [{ type: 'text/plain' }]]) assert.equal(pastedImages(files).unsupported, 0);
});

test('pasted images: argo types in paste order, at most 20', () => {
  const f = (type) => ({ type });
  const cases = [
    { in: [f('image/png'), f('image/gif'), f('image/webp'), f('image/jpeg')], images: ['image/png', 'image/gif', 'image/webp', 'image/jpeg'], dropped: 0 },
    { in: [f('image/bmp'), f('image/tiff')], images: [], dropped: 0 },
    { in: [f('image/heic'), f('image/png'), f('text/plain'), f('')], images: ['image/png'], dropped: 0 },
    { in: Array.from({ length: 22 }, () => f('image/png')), images: Array(20).fill('image/png'), dropped: 2 },
    { in: null, images: [], dropped: 0 },
  ];
  for (const c of cases) {
    const r = pastedImages(c.in);
    assert.deepEqual({ images: r.images.map((x) => x.type), dropped: r.dropped }, { images: c.images, dropped: c.dropped }, JSON.stringify(c.in?.map?.((x) => x.type)));
  }
  assert.equal(tooManyImagesText(2), '一次最多粘贴 20 张图片，其余 2 张没有粘贴');
});

test('the paste image list and limit are argo upload.go imageTypes and uploadMaxFiles', () => {
  const go = fs.readFileSync(new URL('../../../internal/server/upload.go', import.meta.url), 'utf8');
  const types = [...go.match(/imageTypes\s*=\s*map\[string\]string\{([^}]*)\}/)[1].matchAll(/"(image\/[a-z]+)"\s*:/g)].map((m) => m[1]);
  assert.deepEqual([...PASTE_IMAGE_TYPES].sort(), types.sort());
  assert.equal(PASTE_IMAGE_MAX, Number(go.match(/uploadMaxFiles\s*=\s*(\d+)/)[1]));
});

// Run makeTerm's actual source classification/onData callback and TerminalPane
// input methods with the shipped xterm parser. Transport and clipboard answers
// are controlled; no browser or native clipboard is opened.
const terminalSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const noop = () => {};
const turn = () => new Promise(setImmediate);
function clipboardInputFixture({ origin = true } = {}) {
  const sent = [], typed = [], errors = [], decisions = [];
  const term = new Xterm({ allowProposedApi: true });
  if (!origin) term._core.coreService.onUserInput = undefined;
  const sandbox = {
    InputHold, clipboardImageFile, isControlV, orderedInput, splitInput,
    INPUT_CHUNK, INPUT_MAX, INPUT_HTTP_TIMEOUT_MS, enc: new TextEncoder(), TextDecoder,
    AbortController, setTimeout, clearTimeout, bgNoteInput: noop, inputHold: null,
    isXtermMouseReport: () => false, console: { error: text => errors.push(text) },
    bus: { emit: (_name, event) => typed.push(event.data) },
    canAskClipboardImage: () => true,
    clipboardImage: () => new Promise(resolve => decisions.push(resolve)),
    apiFor: () => ({ terminalInput: () => assert.fail('open WS must carry input') }),
    cancelAnimationFrame: noop, fontGesture: null, floating: null,
    closeTerminalSearch: noop, closeTermHints: noop, leaveImage: noop, leavePath: noop,
    forgetTerm: noop, termBatch: { drop: noop }, pool: { delete: noop }, poolKey: String,
    panes: { bound: () => new Map() },
  };
  const paneStart = terminalSource.indexOf('class TerminalPane {');
  const paneEnd = terminalSource.indexOf("registerPaneType('terminal'", paneStart);
  const inputStart = terminalSource.indexOf("    // xterm's onData carries", paneStart);
  const inputEnd = terminalSource.indexOf('    // The parser runs this before', inputStart);
  assert.ok(paneStart >= 0 && paneEnd > paneStart && inputStart > paneStart && inputEnd > inputStart);
  const { TerminalPane, bindInput } = vm.runInNewContext(
    `${terminalSource.slice(paneStart, paneEnd)}\n({TerminalPane, bindInput: function() {${terminalSource.slice(inputStart, inputEnd)}}})`, sandbox);
  const p = Object.create(TerminalPane.prototype);
  Object.assign(p, {
    id: 'clipboard-test', hostID: 'host', key: 'terminal:clipboard-test', term,
    info: { unmanaged: { engine: 'claude' } }, wheelFrame: { pending: false }, newOut: { hidden: true },
    claimOnActivity: noop, geometryInputReady: () => true, fanOut: noop,
    endPointerDrag: noop, cancelCwdObservation: noop, dropWebgl: noop, el: { remove: noop },
    sock: { open: true, close: noop, sendInput(bytes, user) { sent.push({ text: new TextDecoder().decode(bytes), user }); return true; } },
  });
  p.inputHold = new InputHold({ run: ({ d, user, source }) => p.takeInput(d, user, source), settle: answer => p.settleControlV(answer) });
  bindInput.call(p);
  return {
    p, term, sent, typed, errors, decisions,
    ctrlV: () => p.onKey({ type: 'keydown', key: 'v', ctrlKey: true, preventDefault: noop }),
    user: text => term._core.coreService.triggerDataEvent(text, true),
    query: text => new Promise(resolve => term.write(text, resolve)),
    close: () => { p.inputHold.drop(); term.dispose(); },
  };
}

test('classified clipboard input: real DA/DSR pass a pending decision while human input keeps its order', async t => {
  const h = clipboardInputFixture(); t.after(h.close);
  assert.equal(h.ctrlV(), true); h.user('K');
  await h.query('\x1b[c\x1b[6n');
  const replies = [{ text: '\x1b[?1;2c', user: false }, { text: '\x1b[1;1R', user: false }];
  assert.deepEqual(h.sent, replies, 'automatic replies must pass before the clipboard answer');
  assert.equal(h.p.inputHold.holding, true);
  assert.ok(h.p.replyOrder, 'automatic replies reuse the existing reply FIFO');
  assert.equal(h.p.inputOrder, undefined);
  assert.deepEqual(h.typed, []);
  h.decisions[0]({ none: true }); await turn();
  assert.deepEqual(h.sent, [...replies, { text: '\x16', user: true }, { text: 'K', user: true }]);
  assert.deepEqual(h.typed, ['\x16', 'K']);
  assert.equal(h.p.inputHold.holding, false);
});

test('classified clipboard input: later clipboard answers cannot overtake earlier Ctrl-V or human keys', async t => {
  const h = clipboardInputFixture(); t.after(h.close);
  h.ctrlV(); h.user('A'); h.ctrlV(); h.user('B');
  await h.query('\x1b[c\x1b[6n');
  assert.deepEqual(h.sent.map(x => x.user), [false, false]);
  h.decisions[1]({ none: true }); await turn();
  assert.deepEqual(h.typed, []);
  h.decisions[0]({ none: true }); await turn();
  assert.deepEqual(h.sent.filter(x => x.user).map(x => x.text), ['\x16', 'A', '\x16', 'B']);
  assert.deepEqual(h.typed, ['\x16', 'A', '\x16', 'B']);
});

test('classified clipboard input: unavailable source events retain fail-closed classification and holding', async t => {
  const h = clipboardInputFixture({ origin: false }); t.after(h.close);
  assert.equal(h.p.inputOriginSupported, false);
  assert.equal(h.errors.length, 1);
  h.ctrlV(); await h.query('\x1b[c\x1b[6n');
  assert.deepEqual(h.sent, []);
  h.decisions[0]({ none: true }); await turn();
  assert.deepEqual(h.sent, [{ text: '\x16', user: true }, { text: '\x1b[?1;2c', user: true }, { text: '\x1b[1;1R', user: true }]);
});

test('UX-28: InputHold awaits async settle before flushing queued keys, honors settleTimeoutMs, and cancels cleanly on drop', async () => {
  const out = [];
  let finishUpload;
  const hold = new InputHold({
    run: (x) => out.push(x),
    settle: (a) => {
      out.push('start:' + a);
      return new Promise((r) => { finishUpload = () => { out.push('done:' + a); r(); }; });
    },
    settleTimeoutMs: 5000,
  });
  hold.decide(Promise.resolve('img'));
  hold.push('hello');
  hold.push('\r');
  await new Promise((r) => setTimeout(r, 10));
  assert.deepEqual(out, ['start:img'], 'typed text and Enter stay held while async settle runs');
  finishUpload();
  await new Promise((r) => setTimeout(r, 10));
  assert.deepEqual(out, ['start:img', 'done:img', 'hello', '\r']);
  assert.equal(hold.holding, false);

  // Timeout unblocks stalled async settle.
  const timed = [];
  const holdTimeout = new InputHold({
    run: (x) => timed.push(x),
    settle: () => new Promise(() => {}),
    settleTimeoutMs: 25,
  });
  holdTimeout.decide(Promise.resolve('stalled'));
  holdTimeout.push('\x03');
  await new Promise((r) => setTimeout(r, 50));
  assert.deepEqual(timed, ['\x03'], 'stalled async settle releases input after settleTimeoutMs');
  assert.equal(holdTimeout.holding, false);

  // drop() cancels in-flight async settle and never flushes queued keys.
  const dropped = [];
  let finishDropped;
  const holdDrop = new InputHold({
    run: (x) => dropped.push(x),
    settle: () => new Promise((r) => { finishDropped = r; }),
    settleTimeoutMs: 5000,
  });
  holdDrop.decide(Promise.resolve('img'));
  holdDrop.push('lost');
  await turn();
  holdDrop.drop();
  finishDropped();
  await new Promise((r) => setTimeout(r, 10));
  assert.deepEqual(dropped, []);
  assert.equal(holdDrop.holding, false);

  // Rejected async settle does not wedge subsequent keys.
  const recovered = [];
  const holdErr = new InputHold({
    run: (x) => recovered.push(x),
    settle: () => Promise.reject(new Error('upload failed')),
    settleTimeoutMs: 5000,
  });
  holdErr.decide(Promise.resolve('img'));
  holdErr.push('after');
  await new Promise((r) => setTimeout(r, 10));
  assert.deepEqual(recovered, ['after']);
});
