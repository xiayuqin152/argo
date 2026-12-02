// Real TerminalPane callbacks and orderedInput, with upload/transport boundaries
// controlled in Node. No browser, clipboard, network or live terminal is used.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { switchTimings } from '../../js/terminal-switch-timing.js';
import * as M from '../../js/delivery-model.js';
import { InputHold, pastedImages, tooManyImagesText, clipboardImageFile, unsupportedImagesText } from '../../js/clip-model.js';
import { orderedInput, splitInput, INPUT_CHUNK, INPUT_MAX, INPUT_HTTP_TIMEOUT_MS, frameBatcher, joinBytes } from '../../js/inputbatch.js';
import { stripPasteMarkers, pasteDecision, pasteGuard, pasteLarge, pasteMatchesSelection, referenceFor } from '../../js/linkage.js';
import { newAttemptID } from '../../js/link.js';

const source = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const delivery = fs.readFileSync(new URL('../../js/delivery.js', import.meta.url), 'utf8');
function part(text, start, end) {
  const a = text.indexOf(start), b = text.indexOf(end, a + start.length);
  assert.ok(a >= 0 && b > a, `production code: ${start}`);
  return text.slice(a, b);
}
const methods = [
  part(source, '  onPaste(e) {', '\n  // Pasted text'),
  part(source, "  async pasteImages(files, text = '') {", '\n  // Resolve the raw http'),
  part(source, '  sendInput(b, user = true) {', '\n  // OR-8:'),
  part(source, '  inputGeometry() {', '\n  // The grid stays left-aligned'),
  part(source, '  userInput(d, user = true, source = this.inputSource', '\n  // A dismissible note'),
  part(source, '  takeInput(d, user, source) {', '\n  // MAC-02:'),
  part(source, '  settleControlV(answer) {', '\n  // MAC-01:'),
  part(source, '  scrollToBottom() {', '\n  setTopNote('),
  part(source, '  markInputSource(source) {', '\n  // xterm attaches'),
  source.split('\n').find(line => line.startsWith('  batchInput() {')),
  part(source, '  pasteText(text,', '\n  async pasteImages('),
  part(source, '  cancelCwdObservation() {', '\n  // A submitted command'),
  part(source, '  dispose({ closed = false } = {}) {', '\n}'),
].join('\n');
const writes = part(source, 'export async function writeTo(', '\n// Put a non-terminal pane').replace(/^export /gm, '');
const deliver = part(delivery, 'export async function deliver(', '\n// Where a target Agent').replace('export ', '');
const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
const turn = () => new Promise(setImmediate);
const image = (name, size = 1) => ({ name, size, type: 'image/png' });
const enc = new TextEncoder();
const noop = () => {};

function page({ agent = true, realDelivery = false, realText = false } = {}) {
  const state = { host: 'A', app: { wsId: 'workspace', terms: new Map(), agents: new Map(), ui: { ctx: 'ctx' }, settings: {} } };
  const wire = [], warnings = [], receipts = [], uploads = [], batches = [], hosts = new Map(), waits = new Map(), clearedTimers = [];
  const bound = host => {
    if (!hosts.has(host)) hosts.set(host, new Map());
    return hosts.get(host);
  };
  const h = {
    state, wire, warnings, receipts, uploads, batches, clearedTimers, choices: [], dialogs: [],
    upload(name, host = 'A') {
      const key = `${host}/${name}`;
      if (!waits.has(key)) waits.set(key, deferred());
      return waits.get(key);
    },
    lines: () => wire.map(item => item.text),
  };
  const apiFor = host => ({
    async terminalChat(id) { return { identity: { engine: 'claude', session: 'one', pid: 123, start: '456', started: '2026-11-14T00:00:00Z' } }; },
    pasteImage(file) {
      uploads.push({ host, name: file.name });
      return h.upload(file.name, host).promise;
    },
    async terminalInput(id, text, user, { signal }) {
      if (h.keyWait) await h.keyWait.promise;
      if (signal.aborted) throw Error('input aborted');
      wire.push({ host, id, text, user, kind: 'http-key' });
    },
    async terminalWrite(id, text) {
      if (h.writeHook) await h.writeHook({ host, id, text });
      wire.push({ host, id, text, kind: 'write' });
    },
    async terminalQuick(id, text) {
      if (h.quickHook) await h.quickHook({ host, id, text });
      wire.push({ host, id, text, kind: 'quick' });
    },
  });
  const sandbox = {
    switchTimings, app: state.app, activeHostID: () => state.host,
    panes: { get: key => bound(state.host).get(key), bound },
    paneOf: (id, host = state.host) => bound(host).get(`terminal:${id}`),
    apiFor, enc, TextDecoder, TextEncoder, AbortController, setTimeout, newAttemptID,
    clearTimeout: timer => { clearedTimers.push(timer); clearTimeout(timer); },
    orderedInput, splitInput, INPUT_CHUNK, INPUT_MAX, INPUT_HTTP_TIMEOUT_MS,
    REQUEST_TIMEOUT_MS: 1000, bgNoteInput: noop, lostInputToastAt: 0, fmtBytes: String,
    pastedImages, tooManyImagesText, clipboardImageFile, unsupportedImagesText, pasteImageHint: M.pasteImageHint,
    toast: message => warnings.push(message),
    toastError: (message, error) => warnings.push(message + error.message),
    M, confirmHanded: () => h.confirmHanded ? h.confirmHanded() : true,
    agentName: () => 'agent', targetTerminal: noop, focusTerminal: noop, setQueued: noop, errorLine: String,
    agentDeliver: async options => {
      if (options.valid && !options.valid()) return { ok: false };
      if (h.deliveryHook) await h.deliveryHook(options);
      wire.push({ host: state.host, id: options.terminal, text: options.text, kind: 'agent' });
      return { ok: true };
    },
    cancelAnimationFrame: noop, fontGesture: null, resizeGate: { dragEnded: noop, take: noop }, floating: null,
    leaveImage: noop, leavePath: noop, closeTerminalSearch: noop, closeTermHints: noop,
    pool: { delete: noop }, poolKey: String, forgetTerm: noop, termBatch: { drop: noop },
    stripPasteMarkers, pasteDecision, pasteGuard, pasteLarge, pasteMatchesSelection, referenceFor,
    pasteWatchers: [], lastSelection: () => null, agentPaste: null,
    isFloating: pane => pane.floating, tabOf: () => null, broadcasts: new Map(),
    pasteModes: pane => ({ pane, bracketedMode: pane.bracketedMode, alternate: false }),
    h: () => ({}), modal: options => { h.dialogs.push(options); return h.choices.shift().promise; },
    noteBroadcastConfirmed: noop,
    bus: { emit: noop }, inputHold: null, isXtermMouseReport: () => false, queueMicrotask,
  };
  const production = vm.runInNewContext(`
    ${writes}
    ${deliver}
    const prototype = (class {${methods}}).prototype;
    const callbacks = Object.fromEntries(Object.getOwnPropertyNames(prototype)
      .filter(name => name !== 'constructor').map(name => [name, prototype[name]]));
    ({ callbacks, deliver });
  `, sandbox);
  if (realDelivery) sandbox.agentDeliver = async options => {
    const result = await production.deliver(options);
    receipts.push({ text: options.text, result });
    return result;
  };
  h.newPane = (id = 'term', hostID = 'A', isAgentPane = agent) => {
    const cwdSoon = Object.assign(() => {}, { cancel: noop });
    const pane = {
      ...production.callbacks, id, key: `terminal:${id}`, hostID, ws: 'workspace',
      info: { id, ws: 'workspace', alive: true, ...(isAgentPane ? { unmanaged: { engine: 'claude' } } : {}) },
      isAgentPane, floating: false, released: false,
      fanOut: noop, bracketedMode: false, claimOnActivity: noop, cwdSoon, observeStartup: noop, probes: [],
      setNewOutput: noop,
      broadcastTargets: () => ({ targets: [] }), label: () => id,
      host: { contains: () => true }, el: { remove: noop }, endPointerDrag: noop, dropWebgl: noop,
    };
    pane.inputHold = new InputHold({
      run: ({ d, user, source }) => pane.takeInput(d, user, source),
      settle: answer => pane.settleControlV(answer),
    });
    if (!realText) pane.pasteText = () => false;
    pane.wheelFrame = frameBatcher(bytes => pane.sendNow(bytes), setImmediate, joinBytes);
    pane.term = { paste: text => pane.takeInput(text, true, pane.inputSource || 'keyboard'), scrollToBottom: noop, dispose: noop };
    pane.sock = {
      open: true,
      sendInput(bytes, user) {
        if (!this.open) return false;
        wire.push({ host: hostID, id, text: new TextDecoder().decode(bytes), user, kind: 'ws-key' });
        return true;
      },
      close() { this.open = false; },
    };
    pane.pasteImages = function (...args) {
      const done = production.callbacks.pasteImages.apply(this, args);
      batches.push(done);
      return done;
    };
    bound(hostID).set(pane.key, pane);
    state.app.terms.set(id, pane.info);
    return pane;
  };
  h.paste = (pane, files, text = '') => {
    let prevented = false, stopped = false;
    pane.onPaste({
      target: {}, clipboardData: { files, getData: () => text },
      preventDefault() { prevented = true; }, stopImmediatePropagation() { stopped = true; },
    });
    assert.equal(prevented && stopped, true, 'the real onPaste owns this image event');
    return batches.at(-1);
  };
  h.pane = h.newPane();
  return h;
}

test('clipboard feedback: no image is quiet; missing, denied, failed and undecodable answers warn without losing input', async t => {
  for (const answer of [{ none: true }, null, { failed: true }, { failed: true, reason: 'timeout' }, { denied: true }, { png: '@@@' }]) {
    await t.test(JSON.stringify(answer), async () => {
      const h = page(), p = h.pane;
      p.inputHold.decide(Promise.resolve(answer));
      p.inputHold.push({ d: 'K', user: true, source: 'keyboard' });
      for (let i = 0; i < 5; i++) await turn();
      assert.deepEqual(h.lines(), ['\x16', 'K']);
      assert.equal(h.uploads.length, 0);
      assert.equal(h.warnings.length, answer?.none ? 0 : 1);
      assert.equal(p.inputHold.holding, false);
    });
  }
});

test('clipboard feedback: supported mixed files keep FIFO and text while skipped images are reported', async () => {
  const h = page();
  const done = h.paste(h.pane, [image('first.png'), { name: 'lost.tiff', type: 'image/tiff' }, image('last.png')], 'keep text');
  h.upload('first.png').resolve({ path: '/first.png' });
  await turn();
  h.upload('last.png').resolve({ path: '/last.png' });
  await done;
  assert.deepEqual(h.uploads.map(it => it.name), ['first.png', 'last.png']);
  assert.deepEqual(h.lines(), ['/first.png ', '/last.png ', 'keep text']);
  assert.equal(h.warnings.length, 1);
  assert.match(h.warnings[0], /1.*不支持|不支持.*1/);
});

test('dispose cancels all pending cwd observation state', () => {
  const h = page(), p = h.pane;
  let aborts = 0, cancels = 0;
  p.refreshing = { abort: () => { aborts++; } };
  p.cwdSoon.cancel = () => { cancels++; };
  const timer = setTimeout(noop, 1000);
  p.probes = [timer];
  p.dispose();
  assert.equal(aborts, 1, 'the in-flight cwd request is aborted');
  assert.equal(cancels, 1, 'the debounced cwd read is cancelled');
  assert.equal(h.clearedTimers.includes(timer), true, 'the startup probe timer is cleared');
  assert.equal(p.refreshing, null);
  assert.equal(p.probes.length, 0);
});

test('TerminalPane dispose drops pending InputHold before late clipboard answer', async () => {
  const h = page({ agent: true }), p = h.pane, answer = deferred();
  p.inputHold.decide(answer.promise);
  const payload = 'x'.repeat(2 * INPUT_CHUNK + 17);
  assert.equal(p.inputHold.push({ d: payload, user: true, source: 'keyboard' }), true);
  p.dispose();
  const heldAfterDispose = p.inputHold.holding;
  answer.resolve(null);
  for (let i = 0; i < 20; i++) await turn();
  assert.deepEqual(
    { heldAfterDispose, sentBytes: h.lines().join('').length, sends: h.wire.length },
    { heldAfterDispose: false, sentBytes: 0, sends: 0 },
  );
});

test('image paste batches enter delivery in operation order', async t => {
  for (const agent of [true, false]) for (const mixed of [false, true]) {
    await t.test(`${agent ? 'Agent' : 'shell'}, ${mixed ? 'images and text' : 'images only'}`, async () => {
      const h = page({ agent }), p = h.pane;
      const first = h.paste(p, [image('first.png'), image('extra.png')], mixed ? 'first text' : '');
      const second = h.paste(p, [image('second.png')], mixed ? 'second text' : '');
      assert.deepEqual(h.uploads.map(x => x.name), ['first.png', 'second.png'], 'uploads start independently');
      h.upload('second.png').resolve({ path: '/second.png' });
      await turn();
      const early = h.lines();
      h.upload('first.png').resolve({ path: '/first.png' });
      h.upload('extra.png').resolve({ path: '/extra.png' });
      await Promise.all([first, second]);
      assert.deepEqual(early, [], 'the faster second batch waits for the first batch');
      assert.deepEqual(h.lines(), mixed
        ? ['/first.png ', '/extra.png ', 'first text', '/second.png ', 'second text']
        : ['/first.png ', '/extra.png ', '/second.png ']);
      assert.deepEqual(h.warnings, []);
    });
  }
});

test('a direct single-image paste participates in the same batch order', async () => {
  const h = page();
  const first = h.paste(h.pane, [image('first.png')], 'first text');
  const second = h.pane.pasteImage(image('second.png'));
  h.upload('second.png').resolve({ path: '/second.png' });
  await turn();
  h.upload('first.png').resolve({ path: '/first.png' });
  await Promise.all([first, second]);
  assert.deepEqual(h.lines(), ['/first.png ', 'first text', '/second.png ']);
});

test('upload failures retain single-file skip semantics and release following batches', async t => {
  await t.test('failed first batch retains its text before the next successful batch', async () => {
    const h = page();
    const first = h.paste(h.pane, [image('first.png')], 'first text');
    const second = h.paste(h.pane, [image('second.png')], 'second text');
    h.upload('second.png').resolve({ path: '/second.png' });
    await turn();
    h.upload('first.png').reject(Error('upload refused'));
    await Promise.all([first, second]);
    assert.deepEqual(h.lines(), ['first text', '/second.png ', 'second text']);
    assert.deepEqual(h.warnings, ['粘贴图片失败：upload refused']);
  });
  await t.test('a failed middle image leaves later images and mixed text intact', async () => {
    const h = page();
    const done = h.paste(h.pane, [image('one.png'), image('bad.png'), image('three.png')], 'text');
    h.upload('one.png').resolve({ path: '/one.png' });
    await turn();
    h.upload('bad.png').resolve({ path: '' });
    await turn();
    h.upload('three.png').resolve({ path: '/three.png' });
    await done;
    assert.deepEqual(h.lines(), ['/one.png ', '/three.png ', 'text']);
    assert.deepEqual(h.warnings, ['粘贴图片失败：Argo 没有返回路径']);
  });
  await t.test('oversized and absent single images do not upload or block later batches', async () => {
    const h = page();
    await h.pane.pasteImage(null);
    await h.pane.pasteImage(image('large.png', (10 << 20) + 1));
    const next = h.pane.pasteImage(image('next.png'));
    h.upload('next.png').resolve({ path: '/next.png' });
    await next;
    assert.deepEqual(h.uploads.map(x => x.name), ['next.png']);
    assert.deepEqual(h.lines(), ['/next.png ']);
    assert.deepEqual(h.warnings, ['图片超过 10 MiB，没有粘贴']);
  });
});

test('delivery exceptions are reported and do not poison the next batch', async () => {
  const h = page();
  h.deliveryHook = ({ text }) => { if (text === '/first.png ') throw Error('delivery broke'); };
  const first = h.paste(h.pane, [image('first.png')]);
  const second = h.paste(h.pane, [image('second.png')]);
  const settled = Promise.allSettled([first, second]);
  h.upload('first.png').resolve({ path: '/first.png' });
  h.upload('second.png').resolve({ path: '/second.png' });
  assert.deepEqual((await settled).map(x => x.status), ['fulfilled', 'fulfilled']);
  assert.deepEqual(h.lines(), ['/second.png ']);
  assert.equal(h.warnings.some(x => x.includes('delivery broke')), true);
});

test('scope changes cancel the whole captured batch, including its text', async t => {
  const changes = {
    host: h => { h.state.host = 'B'; h.newPane('term', 'B'); },
    workspace: h => { h.state.app.wsId = 'other'; },
    replacement: h => { h.newPane(); },
    closed: h => { h.pane.info.alive = false; },
    disposed: h => { h.pane.dispose(); h.newPane(); },
    revived: h => { h.pane.term = { ...h.pane.term }; },
    'floating pane disposed': h => { h.pane.floating = true; h.pane.dispose(); },
  };
  for (const agent of [true, false]) for (const [name, change] of Object.entries(changes)) {
    await t.test(`${agent ? 'Agent' : 'shell'}: ${name}`, async () => {
      const h = page({ agent });
      const first = h.paste(h.pane, [image('first.png')], 'first text');
      const second = h.paste(h.pane, [image('second.png')], 'second text');
      change(h);
      h.upload('second.png').resolve({ path: '/second.png' });
      h.upload('first.png').resolve({ path: '/first.png' });
      await Promise.all([first, second]);
      assert.deepEqual(h.lines(), []);
      assert.equal(h.warnings.some(x => /切换|关闭/.test(x)), true, 'cancellation is visible');
    });
  }
});

test('mixed text is checked again after its image delivery awaits', async () => {
  const h = page(), delivered = deferred();
  h.deliveryHook = () => delivered.promise;
  const done = h.paste(h.pane, [image('first.png')], 'text');
  h.upload('first.png').resolve({ path: '/first.png' });
  await turn();
  h.state.app.wsId = 'other';
  delivered.resolve();
  await done;
  assert.deepEqual(h.lines(), ['/first.png ']);
  assert.equal(h.warnings.some(x => /切换/.test(x)), true);
});

test('an image waiting in orderedInput rechecks its target without losing accepted keys', async t => {
  for (const change of ['host', 'workspace', 'disposed']) await t.test(change, async () => {
    const h = page({ agent: false }), p = h.pane;
    h.keyWait = deferred(); p.sock.open = false;
    const before = p.sendNow(enc.encode('x'));
    p.sock.open = true;
    const pasted = h.paste(p, [image('first.png')], 'text');
    h.upload('first.png').resolve({ path: '/first.png' });
    await turn();
    const after = p.sendNow(enc.encode('y'));
    if (change === 'host') { h.state.host = 'B'; h.newPane('term', 'B', false); }
    if (change === 'workspace') h.state.app.wsId = 'other';
    if (change === 'disposed') { p.dispose(); h.newPane('term', 'A', false); }
    h.keyWait.resolve();
    assert.deepEqual(await Promise.all([before, after]), [true, true]);
    await pasted;
    assert.deepEqual(h.lines(), ['x', 'y']);
    assert.equal(h.wire.every(x => x.host === 'A' && x.id === 'term'), true);
    assert.equal(h.warnings.some(x => /切换|关闭/.test(x)), true);
  });
});

test('keys accepted during upload keep their existing input order', async () => {
  const h = page({ agent: false }), p = h.pane;
  const first = h.paste(p, [image('first.png')], 'first text');
  assert.equal(await p.sendNow(enc.encode('k')), true);
  const second = h.paste(p, [image('second.png')]);
  h.upload('second.png').resolve({ path: '/second.png' });
  await turn();
  assert.equal(await p.sendNow(enc.encode('z')), true);
  h.upload('first.png').resolve({ path: '/first.png' });
  await Promise.all([first, second]);
  assert.deepEqual(h.lines(), ['k', 'z', '/first.png ', 'first text', '/second.png ']);
});

test('manual Agent delivery uses the real HTTP input queue without reentry', async () => {
  const h = page({ realDelivery: true });
  const first = h.paste(h.pane, [image('first.png')], 'first text');
  const second = h.paste(h.pane, [image('second.png')], 'second text');
  h.upload('second.png').resolve({ path: '/second.png' });
  await turn();
  h.upload('first.png').resolve({ path: '/first.png' });
  await Promise.all([first, second]);
  assert.deepEqual(h.lines(), ['/first.png ', 'first text', '/second.png ', 'second text'].map(text => `\x1b[200~${text}\x1b[201~`));
  assert.equal(h.pane.inputQueue().pending, false);
  assert.deepEqual(h.warnings, []);
});

test('a pending paste in one pane does not block another pane', async () => {
  const h = page(), other = h.newPane('other');
  const first = h.paste(h.pane, [image('first.png')], 'first text');
  const second = h.paste(other, [image('second.png')], 'second text');
  h.upload('second.png').resolve({ path: '/second.png' });
  await second;
  assert.deepEqual(h.lines(), ['/second.png ', 'second text']);
  assert.equal(h.wire.every(x => x.id === 'other'), true);
  h.upload('first.png').resolve({ path: '/first.png' });
  await first;
  assert.deepEqual(h.lines(), ['/second.png ', 'second text', '/first.png ', 'first text']);
});

test('a mixed shell paste keeps its place while text confirmation is pending', async t => {
  for (const text of ['first\ntext', 'x'.repeat((1 << 20) + 1)]) {
    for (const answer of ['accept', 'cancel', 'workspace', 'disposed']) await t.test(`${text.length > 100 ? 'large' : 'multiline'}: ${answer}`, async () => {
      const h = page({ agent: false, realText: true }), choice = deferred();
      h.choices.push(choice);
      const first = h.paste(h.pane, [image('first.png')], text);
      const second = h.paste(h.pane, [image('second.png')], 'second text');
      h.upload('first.png').resolve({ path: '/first.png' });
      h.upload('second.png').resolve({ path: '/second.png' });
      await turn();
      const early = h.lines();
      assert.equal(h.dialogs.length, 1);
      if (answer === 'workspace') h.state.app.wsId = 'other';
      if (answer === 'disposed') h.pane.dispose();
      choice.resolve(answer === 'cancel' ? null : text.length > 100 ? true : 'run');
      await Promise.allSettled([first, second]);
      await turn();
      assert.deepEqual(early, ['/first.png '], 'the second image waits for the entire first paste');
      const expected = answer === 'accept'
        ? ['/first.png ', text, '/second.png ', 'second text']
        : answer === 'cancel' ? ['/first.png ', '/second.png ', 'second text'] : ['/first.png '];
      // Large text uses the real sendNow chunking; compare the PTY byte stream.
      assert.equal(h.lines().join(''), expected.join(''));
      if (answer === 'workspace' || answer === 'disposed') assert.equal(h.warnings.some(x => /切换|关闭/.test(x)), true);
      else assert.deepEqual(h.warnings, []);
    });
  }
});

test('normal pasteText callers still receive a synchronous handled boolean', async t => {
  for (const text of ['first\ntext', 'x'.repeat((1 << 20) + 1)]) await t.test(text.length > 100 ? 'large' : 'multiline', async () => {
    const h = page({ agent: false, realText: true }), choice = deferred();
    h.choices.push(choice);
    assert.equal(h.pane.pasteText('short text'), false);
    assert.equal(h.pane.pasteText(text), true);
    choice.resolve(text.length > 100 ? true : 'one');
    await turn();
    assert.equal(h.lines().join(''), text.length > 100 ? text : 'first text');
  });
});

test('a cancelled waiting batch cannot release a later paste ahead of an earlier one', async () => {
  const h = page();
  const first = h.paste(h.pane, [image('first.png')], 'first text');
  h.state.host = 'B';
  const cancelled = h.pane.pasteImage(image('cancelled.png'));
  h.upload('cancelled.png').resolve({ path: '/cancelled.png' });
  h.state.host = 'A';
  const third = h.paste(h.pane, [image('third.png')], 'third text');
  h.upload('third.png').resolve({ path: '/third.png' });
  await turn();
  const early = h.lines();
  h.upload('first.png').resolve({ path: '/first.png' });
  await Promise.all([first, cancelled, third]);
  assert.deepEqual(early, []);
  assert.deepEqual(h.lines(), ['/first.png ', 'first text', '/third.png ', 'third text']);
  assert.equal(h.warnings.length, 1);
});

test('large multiline text waits through both existing confirmations', async () => {
  const h = page({ agent: false, realText: true }), sizeChoice = deferred(), lineChoice = deferred();
  const text = 'line\n'.repeat(220000);
  h.choices.push(sizeChoice, lineChoice);
  const first = h.paste(h.pane, [image('first.png')], text);
  const second = h.paste(h.pane, [image('second.png')]);
  h.upload('first.png').resolve({ path: '/first.png' });
  h.upload('second.png').resolve({ path: '/second.png' });
  await turn();
  sizeChoice.resolve(true);
  await turn();
  const early = h.lines();
  assert.equal(h.dialogs.length, 2);
  lineChoice.resolve('run');
  await Promise.all([first, second]);
  assert.deepEqual(early, ['/first.png ']);
  assert.equal(h.lines().join(''), '/first.png ' + text + '/second.png ');
});

test('confirmation errors are visible and release the next image batch', async () => {
  const h = page({ agent: false, realText: true }), choice = deferred();
  h.choices.push(choice);
  const first = h.paste(h.pane, [image('first.png')], 'first\ntext');
  const second = h.paste(h.pane, [image('second.png')]);
  h.upload('first.png').resolve({ path: '/first.png' });
  h.upload('second.png').resolve({ path: '/second.png' });
  await turn();
  choice.reject(Error('confirmation broke'));
  await Promise.all([first, second]);
  assert.deepEqual(h.lines(), ['/first.png ', '/second.png ']);
  assert.equal(h.warnings.some(x => x.includes('confirmation broke')), true);
});

test('mixed text waits for an existing large-text prompt and then resumes', async () => {
  const h = page({ agent: false, realText: true }), choice = deferred();
  h.choices.push(choice);
  assert.equal(h.pane.pasteText('x'.repeat((1 << 20) + 1)), true);
  const first = h.paste(h.pane, [image('first.png')], 'first text');
  const second = h.paste(h.pane, [image('second.png')]);
  h.upload('first.png').resolve({ path: '/first.png' });
  h.upload('second.png').resolve({ path: '/second.png' });
  await turn();
  const early = h.lines();
  choice.resolve(false);
  await Promise.all([first, second]);
  assert.deepEqual(early, ['/first.png ']);
  assert.deepEqual(h.lines(), ['/first.png ', 'first text', '/second.png ']);
  assert.deepEqual(h.warnings, []);
});

test('real HTTP write failures preserve unknown and notSent receipts while later paste batches stay ordered', async t => {
  const unknownMessage = '接收结果未知 · 请查看原会话';
  for (const { name, agent, notSent } of [
    { name: 'manual Agent: dispatched write error stays unknown', agent: true, notSent: false },
    { name: 'shell: write error releases following batches', agent: false, notSent: false },
    { name: 'manual Agent: proven notSent refusal stays failed', agent: true, notSent: true },
  ]) await t.test(name, async () => {
    const h = page({ agent, realDelivery: agent });
    const errorMessage = notSent ? 'write refused before dispatch' : 'write refused';
    const failure = notSent ? Object.assign(Error(errorMessage), { notSent: true }) : Error(errorMessage);
    const attempts = [];
    const refuse = ({ host, id, text }) => {
      attempts.push({ host, id, text });
      if (text.includes('/first.png')) throw failure;
    };
    if (agent) h.quickHook = refuse; else h.writeHook = refuse;
    const first = h.paste(h.pane, [image('first.png')], 'first text');
    const second = h.paste(h.pane, [image('second.png')]);
    h.upload('first.png').resolve({ path: '/first.png' });
    h.upload('second.png').resolve({ path: '/second.png' });
    await Promise.all([first, second]);
    const expected = ['first text', '/second.png '];
    const payload = text => agent ? `\x1b[200~${text}\x1b[201~` : text;
    assert.deepEqual(h.lines(), expected.map(payload));
    const httpText = agent ? ['/first.png ', ...expected] : ['/first.png ', '/second.png '];
    assert.deepEqual(attempts, httpText.map(text => ({ host: 'A', id: 'term', text: payload(text) })),
      'failed image, mixed text and following image keep one FIFO without automatic retries');
    assert.deepEqual(h.wire, agent ? expected.map(text => ({ host: 'A', id: 'term', text: payload(text), kind: 'quick' })) : [
      { host: 'A', id: 'term', text: 'first text', user: true, kind: 'ws-key' },
      { host: 'A', id: 'term', text: '/second.png ', kind: 'write' },
    ]);
    if (agent) {
      assert.deepEqual(h.receipts.map(({ text }) => text), ['/first.png ', ...expected]);
      const firstReceipt = h.receipts[0].result;
      assert.deepEqual({ ok: firstReceipt.ok, delivered: firstReceipt.delivered, queued: firstReceipt.queued,
        unknown: firstReceipt.unknown, notSent: firstReceipt.notSent, error: firstReceipt.error, note: firstReceipt.note },
      { ok: !notSent, delivered: false, queued: false, unknown: !notSent, notSent, error: notSent ? errorMessage : '', note: errorMessage });
      for (const { result } of h.receipts) {
        assert.equal(result.hostID, 'A');
        assert.equal(result.terminal, 'term');
        assert.equal(result.run, null);
        assert.equal(result.target.engine, 'claude');
        assert.equal(result.target.session, 'one');
        assert.equal(result.target.pid, 123);
        assert.equal(result.target.start, '456');
      }
      for (const { result } of h.receipts.slice(1)) {
        assert.equal(result.ok, true);
        assert.equal(result.delivered, true);
        assert.equal(result.unknown, false);
        assert.equal(result.notSent, false);
        assert.equal(result.error, '');
        assert.equal(result.note, '');
      }
      if (!notSent) assert.deepEqual(h.warnings, [unknownMessage]);
      else {
        assert.equal(h.warnings.includes(unknownMessage), false);
        assert.equal(h.warnings.some(x => x.includes(errorMessage)), true);
      }
    } else {
      assert.deepEqual(h.receipts, []);
      assert.equal(h.warnings.some(x => x.includes('write refused')), true);
    }
    assert.equal(h.pane.inputQueue().pending, false);
    await h.pane.imagePasteTail;
  });
});

test('mixed shell text enters orderedInput before the next image batch with an open wheel frame', { timeout: 2500 }, async t => {
  const cases = [
    { name: 'raw text', text: 'caption A', caption: 'caption A', key: '' },
    { name: 'trimmed text and accepted key', text: 'caption A\n', caption: 'caption A', key: 'k' },
    { name: 'confirmed text and accepted key', text: 'caption A\nsecond line', caption: 'caption A second line', key: 'k', confirm: true },
  ];
  for (const c of cases) await t.test(c.name, async () => {
    const h = page({ agent: false, realText: true }), p = h.pane;
    const frames = [], otherFrames = [], firstWrite = deferred(), choice = deferred();
    p.wheelFrame = frameBatcher(bytes => p.sendNow(bytes), fn => frames.push(fn), joinBytes);
    const other = h.newPane('other', 'A', false);
    other.wheelFrame = frameBatcher(bytes => other.sendNow(bytes), fn => otherFrames.push(fn), joinBytes);
    other.batchInput();
    other.takeInput('other key', true, 'keyboard');
    if (c.confirm) h.choices.push(choice);
    h.writeHook = ({ text }) => text === '/a.png ' ? firstWrite.promise : undefined;
    const a = h.paste(p, [image('a.png')], c.text);
    const b = h.paste(p, [image('b.png')]);
    h.upload('b.png').resolve({ path: '/b.png' });
    h.upload('a.png').resolve({ path: '/a.png' });
    await turn();
    // The alternate-screen wheel listener opens this frame before rAF.
    p.batchInput();
    if (c.key) p.takeInput(c.key, true, 'keyboard');
    firstWrite.resolve();
    if (c.confirm) {
      await turn();
      assert.equal(h.dialogs.length, 1);
      choice.resolve('one');
    }
    await Promise.all([a, b]);
    const atTail = h.lines(), pendingAtTail = p.wheelFrame.pending;
    assert.equal(frames.length, 1);
    frames.shift()();
    await turn();
    const expected = ['/a.png ', c.key + c.caption, '/b.png '];
    assert.deepEqual(atTail, expected, 'mixed text is in the input queue before the tail releases');
    assert.equal(pendingAtTail, false);
    assert.deepEqual(h.lines(), expected, 'the later rAF does not duplicate flushed input');
    assert.equal(other.wheelFrame.pending, true, 'another pane keeps its own frame');
    assert.equal(other.wheelFrame.queued, enc.encode('other key').length);
    otherFrames.shift()();
    await turn();
    assert.deepEqual(h.lines(), [...expected, 'other key']);
    assert.equal(h.wire.at(-1).id, 'other');
    assert.deepEqual(h.warnings, []);
  });
});

test('UX-28: Ctrl+V clipboard image holds typed text and Enter until image upload and delivery settle', async () => {
  const h = page({ agent: true }), p = h.pane;
  const pngB64 = Buffer.from('89504e470d0a1a0a', 'hex').toString('base64');
  let decideImage;
  p.inputHold = new InputHold({
    run: ({ d, user, source }) => p.takeInput(d, user, source),
    settle: (answer) => p.settleControlV(answer),
    settleTimeoutMs: 5000,
  });
  p.inputHold.decide(new Promise((r) => { decideImage = r; }));
  p.inputHold.push({ d: 'describe this', user: true, source: 'keyboard' });
  p.inputHold.push({ d: '\r', user: true, source: 'keyboard' });
  decideImage({ png: pngB64 });
  await turn();
  // Upload hasn't resolved yet: typed text + Enter must still be held behind the image!
  assert.deepEqual(h.lines(), []);
  h.upload('clipboard.png').resolve({ path: '/uploads/clipboard.png' });
  await new Promise((r) => setTimeout(r, 15));
  assert.deepEqual(h.lines(), ['/uploads/clipboard.png ', 'describe this', '\r']);
  assert.equal(p.inputHold.holding, false);
});

test('UX-27: unmanaged CLI pasteText routes VS Code selection through agentPaste using unmanaged cwd, and avoids unguarded raw code-fence without agentPaste', () => {
  const h = page({ agent: true, realText: true }), p = h.pane;
  p.info.cwd = '/repo';
  p.info.cwdNow = '/repo';
  p.info.unmanaged = { engine: 'claude', cwd: '/repo/pkg' };
  p.ws = 'workspace';
  p.bracketedMode = false;
  const sel = { path: '/repo/pkg/app.js', startLine: 10, endLine: 12, text: 'const x = 1;\nconst y = 2;' };
  const calls = [];
  // Inject lastSelection and agentPaste into the sandbox via pasteText behavior check.
  // Use a dedicated VM run with lastSelection and agentPaste wired.
  const methods2 = [
    part(source, '  pasteText(text,', '\n  async pasteImages('),
  ].join('\n');
  const sent = [];
  const makePane = (agentPaste) => {
    const ctx = vm.createContext({
      app: { wsId: 'workspace', settings: {} },
      activeHostID: () => 'A',
      lastSelection: () => sel,
      agentPaste,
      pasteWatchers: [],
      pasteMatchesSelection, referenceFor, stripPasteMarkers, pasteDecision, pasteGuard, pasteLarge,
      broadcasts: new Map(), isFloating: () => false, tabOf: () => null,
      pasteModes: pane => ({ pane, bracketedMode: pane.bracketedMode, alternate: false }),
      enc, toastError: (_m, e) => { throw e; },
    });
    const proto = vm.runInNewContext(`(class {\n${methods2}\n}).prototype`, ctx);
    const pane = Object.create(proto);
    Object.assign(pane, {
      id: 't1', hostID: 'A', ws: 'workspace', ctx: 'root:/repo', agent: null, isAgentPane: true,
      info: { cwd: '/repo', cwdNow: '/repo', unmanaged: { engine: 'claude', cwd: '/repo/pkg' } },
      bracketedMode: false,
      sendInput: (b) => sent.push(new TextDecoder().decode(b)),
      fanOut: noop,
    });
    return pane;
  };
  const paneWithHook = makePane((id, ref, s) => calls.push({ id, ref, s }));
  assert.equal(paneWithHook.pasteText(sel.text), true);
  assert.equal(calls.length, 1);
  assert.equal(calls[0].id, 't1');
  assert.match(calls[0].ref, /app\.js/, 'uses unmanaged cwd for relative reference');

  // Without agentPaste, unmanaged pane passes sel=null to pasteDecision -> bracketed raw paste, not code-fence conversion.
  const paneNoHook = makePane(null);
  assert.equal(paneNoHook.pasteText(sel.text), true);
  assert.equal(sent.length, 1);
  assert.equal(sent[0], '\x1b[200~const x = 1;\rconst y = 2;\x1b[201~');
});
