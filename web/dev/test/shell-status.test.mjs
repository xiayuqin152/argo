// MAC-04 / N11: while the Mac shell reconnects, a loaded page stays readable,
// shows the shell's status in a title-bar strip, and refuses writes until the
// link is live. node --test web/dev/test/shell-status.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { shellStrip, INPUT_HINT } from '../../js/shell-status-model.js';
import { createDOM } from './support/overlay-dom.mjs';

const web = fileURLToPath(new URL('../../js/', import.meta.url));

const listeners = [];
globalThis.window = { addEventListener: (ev, fn) => { if (ev === 'loom:native') listeners.push(fn); }, loomNative: {} };
globalThis.document = { visibilityState: 'visible', addEventListener() {} };
const native = (detail) => { for (const fn of listeners) fn({ detail }); };
const fetches = [];
globalThis.fetch = async (path, init) => {
  fetches.push([init?.method, path]);
  return { ok: true, status: 200, text: async () => '{}', body: null };
};

const link = await import('../../js/link.js');
const { api, ApiError, LINK_WRITE_REFUSED } = await import('../../js/api.js');
link.initLink();

test('strip: the overlay sentence, first line, input hint while the link is down', () => {
  assert.equal(shellStrip(null), null);
  assert.equal(shellStrip({ text: '  ' }), null);
  const busy = shellStrip({ text: '与远程的连接断开（1/3），自动重连中…\n心跳超时', busy: true }, { unknown: true });
  assert.deepEqual(busy, {
    kind: 'busy', text: `与远程的连接断开（1/3），自动重连中… · ${INPUT_HINT}`,
    title: `与远程的连接断开（1/3），自动重连中…\n心跳超时\n${INPUT_HINT}`, retry: false, immediate: false,
  });
  const stopped = shellStrip({ text: '自动重连已停止（3/3）。', retry: true }, { unknown: true });
  assert.equal(stopped.kind, 'stopped');
  assert.equal(stopped.retry, true);
  assert.equal(stopped.immediate, true, 'a stopped link needs the user: no delay');
  assert.equal(shellStrip({ text: '正在打开 Argo…', busy: true }).text, '正在打开 Argo…', 'no hint once live');
});

test('link: shellStatus is stored, cleared by the shell, and cleared by a live link', () => {
  native({ type: 'connection', state: 'unknown', attempt: 1, max: 3 });
  native({ type: 'shellStatus', text: '正在连接 dev…', busy: true, retry: false });
  assert.deepEqual(link.linkShell(), { text: '正在连接 dev…', busy: true, retry: false });
  native({ type: 'shellStatus', text: null });
  assert.equal(link.linkShell(), null);
  native({ type: 'shellStatus', text: '自动重连已停止（3/3）', busy: false, retry: true });
  native({ type: 'connection', state: 'unknown', exhausted: true, attempt: 3, max: 3 });
  assert.equal(link.linkShell()?.retry, true, 'an unknown update keeps the strip');
  native({ type: 'connection', state: 'live' });
  assert.equal(link.linkShell(), null, 'live ends the reconnect status');
});

test('writes are refused at once while the native link is not live; reads still go out', async () => {
  native({ type: 'connection', state: 'unknown', attempt: 1, max: 3 });
  fetches.length = 0;
  await assert.rejects(api.terminalInput('t1', 'ls\r', true), (e) => e instanceof ApiError && e.status === 0 && e.message === LINK_WRITE_REFUSED);
  await assert.rejects(api.enqueue('run-1', { text: '继续' }), (e) => e.message === LINK_WRITE_REFUSED);
  assert.deepEqual(fetches, [], 'nothing was sent behind the dead link');
  await api.health();
  assert.deepEqual(fetches.map((f) => f[0]), ['GET'], 'reads keep the old screen fresh when they can');
  native({ type: 'connection', state: 'live' });
  fetches.length = 0;
  await api.terminalInput('t1', 'ls\r', true);
  assert.deepEqual(fetches.map((f) => f[0]), ['POST'], 'live link: writes go out again');
});

test('BUG-18: #link-strip responds to host switches and isolates LinkNoticeGate per host', async () => {
  const dom = createDOM();
  let now = 10_000;
  let timerSeq = 0;
  const timers = new Map();
  let active = 'host-a';
  const shells = new Map();
  const unknowns = new Map();
  const busHandlers = new Map();
  const bus = {
    on(ev, fn) {
      const list = busHandlers.get(ev) || [];
      list.push(fn);
      busHandlers.set(ev, list);
      return () => { busHandlers.set(ev, (busHandlers.get(ev) || []).filter((x) => x !== fn)); };
    },
    emit(ev, payload) { for (const fn of [...(busHandlers.get(ev) || [])]) fn(payload); },
  };
  const h = (selector, ...parts) => {
    const props = parts[0] && typeof parts[0] === 'object' && !(parts[0] instanceof dom.Node) && !Array.isArray(parts[0]) ? parts.shift() : {};
    const node = dom.document.createElement(selector.split(/[.#]/)[0] || 'div');
    for (const m of selector.matchAll(/([.#])([\w-]+)/g)) {
      if (m[1] === '#') node.id = m[2]; else node.classList.add(m[2]);
    }
    for (const [k, v] of Object.entries(props)) {
      if (v === undefined || v === null || v === false) continue;
      if (k.startsWith('on') && typeof v === 'function') node.addEventListener(k.slice(2).toLowerCase(), v);
      else if (k === 'hidden') node.hidden = !!v;
      else node.setAttribute(k, v === true ? '' : v);
    }
    for (const part of parts) if (part !== null && part !== undefined && part !== false) node.append(part);
    return node;
  };
  const FakeDate = Object.assign(function (...args) { return new Date(...args); }, { now: () => now });
  const context = vm.createContext({
    document: dom.document,
    Date: FakeDate,
    setTimeout: (fn, ms) => { const id = ++timerSeq; timers.set(id, { at: now + (ms || 0), fn }); return id; },
    clearTimeout: (id) => { timers.delete(id); },
  });
  const stubs = {
    './util.js': { bus, h },
    './host-client.js': { activeHostID: () => active },
    './link.js': {
      linkShell: (id = active) => shells.get(id) || null,
      linkUnknown: (id = active) => !!unknowns.get(id),
    },
    './reconnect.js': { manualReconnect: () => {} },
  };
  const modules = new Map();
  function moduleFor(specifier, owner) {
    if (Object.hasOwn(stubs, specifier)) {
      if (!modules.has(specifier)) {
        const vals = stubs[specifier];
        modules.set(specifier, new vm.SyntheticModule(Object.keys(vals), function () {
          for (const [k, v] of Object.entries(vals)) this.setExport(k, v);
        }, { context, identifier: specifier }));
      }
      return modules.get(specifier);
    }
    const file = path.resolve(path.dirname(owner.identifier), specifier);
    if (!modules.has(file)) {
      modules.set(file, new vm.SourceTextModule(fs.readFileSync(file, 'utf8'), { context, identifier: file }));
    }
    return modules.get(file);
  }
  const entry = new vm.SourceTextModule(fs.readFileSync(path.join(web, 'shell-status.js'), 'utf8'), {
    context, identifier: path.join(web, 'shell-status.js'),
  });
  await entry.link(moduleFor);
  await entry.evaluate();

  const stripEl = entry.namespace.initShellStatus(dom.document.body);
  assert.equal(stripEl.hidden, true);

  // Host A hits an immediate stopped reconnect notice -> strip becomes visible.
  shells.set('host-a', { text: '自动重连已停止（3/3）', busy: false, retry: true });
  unknowns.set('host-a', true);
  bus.emit('link', { hostID: 'host-a' });
  assert.equal(stripEl.hidden, false);
  assert.equal(stripEl.dataset.kind, 'stopped');

  // Switch to healthy Host B -> bus.on('host') immediately hides the stale strip.
  active = 'host-b';
  bus.emit('host', 'host-b');
  assert.equal(stripEl.hidden, true);

  // Host B enters a fresh transient reconnect -> MUST NOT inherit Host A's elapsed gate!
  now += 5000;
  shells.set('host-b', { text: '正在重连 B…', busy: true, retry: false });
  unknowns.set('host-b', true);
  bus.emit('link', { hostID: 'host-b' });
  assert.equal(stripEl.hidden, true, 'host B gets its own LinkNoticeGate delay instead of flashing immediately');
  assert.equal(timers.size, 1);

  // After Host B's 2s gate elapses, Host B's strip appears.
  now += 2000;
  for (const [id, t] of [...timers]) { if (t.at <= now) { timers.delete(id); t.fn(); } }
  assert.equal(stripEl.hidden, false);
  assert.equal(stripEl.dataset.kind, 'busy');
  assert.match(stripEl.textContent, /正在重连 B/);

  // Switching back to Host A shows Host A's stopped strip immediately without resetting Host A's gate.
  active = 'host-a';
  bus.emit('host', 'host-a');
  assert.equal(stripEl.hidden, false);
  assert.equal(stripEl.dataset.kind, 'stopped');
  assert.match(stripEl.textContent, /自动重连已停止/);

  // Background Host B clearing its link updates Host B's gate without disturbing Host A's visible strip.
  shells.delete('host-b');
  unknowns.set('host-b', false);
  bus.emit('link', { hostID: 'host-b' });
  assert.equal(stripEl.hidden, false);
  assert.equal(stripEl.dataset.kind, 'stopped');
});
