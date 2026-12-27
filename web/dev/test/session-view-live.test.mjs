import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import * as viewModel from '../../js/session-view-model.js';

const settle = async () => { for (let i = 0; i < 12; i++) await Promise.resolve(); };
const page = (texts, start, end, newer = false) => ({
  id: 's1', engine: 'claude', title: 'fixture', context: 'ctx', cwd: '/repo',
  start, end, older: start > 0, newer,
  items: texts.map((text, i) => ({ type: 'message', role: 'user', text, at: `2026-11-16T00:00:0${i}Z` })),
});

// Run the shipped SessionPane with only DOM, clock and HTTP replaced. No
// browser, Agent feed, transcript or terminal is opened by this test.
function fixture({ deferFrames = false } = {}) {
  const timers = new Map(), listeners = new Map(), reads = [], eventMap = new Map(), frames = [];
  let timerID = 0, onScreen = true, host = 'host-a', observer = null;
  class Element {
    constructor(selector) {
      this.selector = selector; this.children = []; this.dataset = {}; this.value = '';
      this.scrollTop = 0; this.scrollHeight = 0; this.clientHeight = 100; this.offsetTop = 0; this.offsetHeight = 20;
      this.classList = { add() {}, toggle() {} };
    }
    append(...nodes) { this.children.push(...nodes.filter(x => x != null && x !== false)); }
    prepend(...nodes) {
      const added = nodes.filter(x => x != null && x !== false);
      this.children.unshift(...added);
      (this.scrollParent || this).scrollHeight += added.length * 100;
    }
    replaceChildren(...nodes) { this.children = nodes.flat(Infinity).filter(x => x != null && x !== false); }
    addEventListener() {}
    focus() {}
    get childElementCount() { return this.children.length; }
    get textContent() { return this.children.map(x => x instanceof Element ? x.textContent : String(x ?? '')).join(''); }
    set textContent(value) { this.children = value === '' ? [] : [String(value)]; }
  }
  const h = (selector, attrs, ...children) => {
    if (!attrs || attrs instanceof Element || Array.isArray(attrs) || typeof attrs !== 'object') { children.unshift(attrs); attrs = {}; }
    const node = Object.assign(new Element(selector), attrs);
    node.replaceChildren(...children.filter(x => x != null && x !== false));
    return node;
  };
  const bus = {
    on(name, fn) {
      if (!eventMap.has(name)) eventMap.set(name, new Set());
      eventMap.get(name).add(fn);
      return () => eventMap.get(name)?.delete(fn);
    },
    emit(name, value) { for (const fn of [...(eventMap.get(name) || [])]) fn(value); },
  };
  const document = {
    hidden: false,
    addEventListener(name, fn) { listeners.set(name, fn); },
    removeEventListener(name, fn) { if (listeners.get(name) === fn) listeners.delete(name); },
  };
  class IntersectionObserver {
    constructor(fn) { this.fn = fn; this.disconnected = false; observer = this; }
    observe() {}
    disconnect() { this.disconnected = true; }
  }
  const app = { wsId: 'w1' };
  const api = {
    sessionTranscript(id, query) {
      let resolve, reject;
      const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
      reads.push({ id, query, resolve, reject });
      return promise;
    },
  };
  const context = {
    ...viewModel, h, bus, app, api, document, IntersectionObserver, pendingJumps: new Map(), NEAR: 240,
    cliLogo: () => null, cliLabel: x => x, timeTag: () => null,
    toast() {}, toastError() {}, confirmDialog: async () => true,
    closePane() {}, visiblePane: () => onScreen && !document.hidden,
    renderMarkdown: text => [text], renderPersonaRelay: text => h('aside.chat-relay', text), createPaneCloseButton: () => null,
    openExternal() {}, openAnswer() {}, checkAnswerSource() {}, copyLater: async () => {},
    activeHostID: () => host, launchNativeSession: async () => 'done',
    sessionCliChoice: () => ({ placeholder: '', options: [{ value: 'fake', label: 'Fake' }] }),
    cachedProfiles: () => [], refreshProfiles: async () => [],
    requestAnimationFrame: fn => { if (deferFrames) frames.push(fn); else fn(); },
    setTimeout(fn) { const id = ++timerID; timers.set(id, fn); return id; },
    clearTimeout(id) { timers.delete(id); },
  };
  const util = fs.readFileSync(new URL('../../js/util.js', import.meta.url), 'utf8');
  const soon = util.match(/^export const soon = .*;$/m)[0].replace('export ', '');
  const source = fs.readFileSync(new URL('../../js/session-view.js', import.meta.url), 'utf8');
  const body = source.slice(source.indexOf('class SessionPane'), source.indexOf("registerPaneType('session'"));
  vm.runInNewContext(soon + '\n' + body + '\nthis.SessionPane = SessionPane;', context);
  const flushTimers = () => {
    for (let n = 0; timers.size && n < 20; n++) {
      const batch = [...timers.values()]; timers.clear();
      for (const fn of batch) fn();
    }
    assert.equal(timers.size, 0, 'event coalescing must not become a polling loop');
  };
  return {
    reads, frames,
    async frame() { const pending = frames.splice(0); for (const fn of pending) fn(); await settle(); },
    create() {
      const pane = new context.SessionPane({ id: 'claude:s1', engine: 'claude', sid: 's1', ws: 'w1', title: 'fixture' }, 'ctx');
      pane.listEl.scrollParent = pane.body;
      return pane;
    },
    visible(value) { observer.fn([{ isIntersecting: value }]); },
    host(value) { host = value; },
    emit(value) { bus.emit('agent-event', value); },
    async answer(index, value) { reads[index].resolve(value); await settle(); },
    async fail(index, error) { reads[index].reject(error); await settle(); },
    async flush() { flushTimers(); await settle(); },
    get observer() { return observer; },
    listeners,
  };
}

const messages = pane => pane.listEl.children.map(node => node.textContent);

test('Persona relay delivery is unique across pages and independent of identical owner text', async () => {
  const f = fixture(), pane = f.create();
  const part = (id, start) => {
    const p = page(['hello'], start, start + 10);
    p.items.push({ type: 'event', name: 'persona_relay', id, role: 'system', text: 'hello' });
    return p;
  };
  await f.answer(0, part('a', 10));
  pane.more('before');
  await f.answer(1, part('a', 0));
  pane.more('after');
  await f.answer(2, part('b', 20));
  const nodes = () => pane.listEl.children;
  assert.equal(nodes().filter(it => it.dataset.role === 'user').length, 3);
  assert.equal(nodes().filter(it => it.selector === 'aside.chat-relay').length, 2);
  pane.load();
  await f.answer(3, part('a', 0));
  assert.equal(nodes().length, 2, 'a new reading window includes the relay again');
  pane.dispose();
});

test('a native revision appends once at EOF without moving the reader or duplicating a revision', async () => {
  const f = fixture(), pane = f.create();
  f.visible(true);
  await f.answer(0, page(['old'], 10, 20));
  pane.body.scrollTop = 400; pane.body.scrollHeight = 900;
  const event = { run: 'run-a', ws: 'w1', revision: 'native-1' };
  f.emit(event); f.emit(event);
  await f.flush();
  assert.equal(f.reads.length, 2);
  assert.equal(f.reads[1].query.after, 20);
  await f.answer(1, page(['new phone message'], 20, 30));
  assert.equal(messages(pane).filter(text => text.includes('new phone message')).length, 1, JSON.stringify(messages(pane)));
  assert.equal(messages(pane).filter(text => text.includes('old')).length, 1, JSON.stringify(messages(pane)));
  assert.equal(pane.start, 10); assert.equal(pane.end, 30); assert.equal(pane.newer, false);
  assert.equal(pane.body.scrollTop, 400, 'after=end appends must not jump to the bottom');
  f.emit(event); await f.flush();
  assert.equal(f.reads.length, 2, 'the same native revision is consumed once');
  pane.dispose();
});

test('events during initial and live reads coalesce into after=end catch-ups without concurrent pages', async () => {
  const f = fixture(), pane = f.create();
  f.visible(true);
  f.emit({ run: 'run-a', ws: 'w1', revision: 'native-1' });
  await f.flush();
  assert.equal(f.reads.length, 1, 'an event during first load must not issue after=0');
  assert.equal(f.reads[0].query.after, undefined);
  await f.answer(0, page(['first'], 0, 20));
  await f.flush();
  assert.equal(f.reads.length, 2); assert.equal(f.reads[1].query.after, 20);
  f.emit({ run: 'run-a', ws: 'w1', revision: 'native-2' });
  await f.flush();
  assert.equal(f.reads.length, 2, 'an event during an append waits for that append');
  await pane.more('after');
  assert.equal(f.reads.length, 2, 'manual and live pagination share the existing loading guard');
  await f.answer(1, page(['second'], 20, 30));
  await f.flush();
  assert.equal(f.reads.length, 3); assert.equal(f.reads[2].query.after, 30);
  await f.answer(2, page(['third'], 30, 40));
  assert.equal(messages(pane).length, 3);
  assert.equal(f.reads.length, 3, 'one in-flight event earns one catch-up');
  pane.dispose();
});

test('wrong workspace, hidden panes and another host never read; disposal ignores a late page', async () => {
  const f = fixture(), pane = f.create();
  f.visible(true);
  await f.answer(0, page(['owned'], 0, 20));
  f.emit({ run: 'run-a', ws: 'other-workspace', revision: 'native-x' });
  await f.flush();
  assert.equal(f.reads.length, 1);
  f.visible(false);
  f.emit({ run: 'run-a', ws: 'w1', revision: 'native-1' });
  await f.flush();
  assert.equal(f.reads.length, 1, 'a hidden pane only records the invalidation');
  f.host('host-b'); f.visible(true);
  await f.flush();
  assert.equal(f.reads.length, 1, 'another host cannot supply this pane transcript');
  f.host('host-a'); pane.update();
  await f.flush();
  assert.equal(f.reads.length, 2); assert.equal(f.reads[1].query.after, 20);
  pane.dispose();
  await f.answer(1, page(['late foreign content'], 20, 40));
  assert.equal(messages(pane).length, 1);
  assert.equal(messages(pane)[0].includes('late foreign content'), false);
  assert.equal(f.observer.disconnected, true);
  assert.equal(f.listeners.has('visibilitychange'), false);
  f.emit({ run: 'run-a', ws: 'w1', revision: 'native-2' });
  await f.flush();
  assert.equal(f.reads.length, 2, 'dispose removes the native event subscription');
});

test('a live append preserves the cursor and relative scroll position of an earlier-page read', async () => {
  const f = fixture(), pane = f.create();
  f.visible(true);
  await f.answer(0, page(['current'], 10, 20));
  f.emit({ run: 'run-a', ws: 'w1', revision: 'native-1' });
  await f.flush();
  pane.body.scrollTop = 400; pane.body.scrollHeight = 900;
  await f.answer(1, page(['phone'], 20, 30));
  pane.body.scrollTop = 137;
  const reading = pane.more('before');
  await f.answer(2, page(['earlier'], 0, 10));
  await reading;
  assert.equal(pane.start, 0); assert.equal(pane.end, 30); assert.equal(pane.older, false);
  assert.equal(pane.body.scrollTop, 237, 'before=start keeps the same content in view after the live append');
  assert.equal(messages(pane).length, 3);
  pane.dispose();
});

test('a failed first load earns one event-driven recovery, never a polling loop', async () => {
  const f = fixture(), pane = f.create();
  f.visible(true);
  f.emit({ run: 'run-a', ws: 'w1', revision: 'native-1' });
  await f.flush();
  assert.equal(f.reads.length, 1);
  await f.fail(0, new Error('offline'));
  await f.flush();
  assert.equal(f.reads.length, 2, 'the invalidated first load retries once');
  assert.equal(f.reads[1].query.after, undefined, 'a missing first page has no end cursor');
  await f.answer(1, page(['recovered'], 0, 20));
  await f.flush();
  assert.equal(f.reads.length, 2, 'a settled error does not schedule itself again');
  assert.equal(messages(pane).length, 1);
  assert.equal(messages(pane)[0].includes('recovered'), true);
  pane.dispose();
});

test('one event-driven read error stops automatic pagination until a new revision', async () => {
  const f = fixture({ deferFrames: true }), pane = f.create();
  f.visible(true);
  await f.answer(0, page(['last loaded window'], 10, 20));
  await f.frame();
  pane.body.scrollTop = 0; pane.body.scrollHeight = 900;
  const event = { run: 'run-a', ws: 'w1', revision: 'native-1' };
  f.emit(event);
  await f.flush();
  assert.equal(f.reads[1].query.after, 20);
  const trace = [];
  for (let i = 1; i <= 4 && f.reads[i]; i++) {
    trace.push(f.reads[i].query);
    await f.fail(i, new Error('offline'));
    await f.frame();
  }
  assert.equal(f.reads.length, 2, `one revision created repeated requests: ${JSON.stringify(trace)}`);
  const manual = pane.more('after');
  assert.equal(f.reads.length, 3, 'the explicit button retries after automatic paging stops');
  assert.equal(f.reads[2].query.after, 20);
  await f.fail(2, new Error('offline again'));
  await manual;
  await f.frame();
  assert.equal(f.reads.length, 3, 'a failed manual retry also stops its automatic continuation');
  f.emit({ ...event, revision: 'native-2' });
  await f.flush();
  assert.equal(f.reads.length, 4, 'a new revision explicitly retries the failed read');
  assert.equal(f.reads[3].query.after, 20);
  pane.dispose();
});

test('a late live page does not continue paging after the pane is hidden', async () => {
  const f = fixture({ deferFrames: true }), pane = f.create();
  f.visible(true);
  await f.answer(0, page(['last loaded window'], 10, 20));
  await f.frame();
  pane.body.scrollTop = 0; pane.body.scrollHeight = 900;
  f.emit({ run: 'run-a', ws: 'w1', revision: 'native-1' });
  await f.flush();
  f.visible(false);
  await f.answer(1, page(['phone message'], 20, 30));
  await f.frame();
  assert.equal(f.reads.length, 2, JSON.stringify(f.reads.map(read => read.query)));
  pane.dispose();
});

test('a successful empty page without cursor progress does not schedule another page', async () => {
  const f = fixture({ deferFrames: true }), pane = f.create();
  f.visible(true);
  await f.answer(0, page(['last loaded window'], 10, 20));
  await f.frame();
  pane.body.scrollTop = 0; pane.body.scrollHeight = 900;
  f.emit({ run: 'run-a', ws: 'w1', revision: 'native-1' });
  await f.flush();
  await f.answer(1, page([], 20, 20, true));
  await f.frame();
  assert.equal(f.reads.length, 2, JSON.stringify(f.reads.map(read => read.query)));
  pane.dispose();
});

test('cursor progress still permits normal pagination and preserves every block of one record', async () => {
  const f = fixture({ deferFrames: true }), pane = f.create();
  f.visible(true);
  await f.answer(0, page(['old'], 0, 20));
  await f.frame();
  pane.body.scrollTop = 700; pane.body.scrollHeight = 900;
  f.emit({ run: 'run-a', ws: 'w1', revision: 'native-1' });
  await f.flush();
  const blocks = page(['phone block A', 'phone block B'], 20, 140, true);
  blocks.items.forEach(item => { item.recordOffset = 20; });
  await f.answer(1, blocks);
  await f.frame();
  assert.equal(f.reads.length, 3);
  assert.equal(f.reads[2].query.after, 140);
  await f.answer(2, page([], 140, 140));
  await f.frame();
  assert.equal(messages(pane).length, 3);
  for (const text of ['phone block A', 'phone block B']) assert.equal(messages(pane).filter(x => x.includes(text)).length, 1);
  assert.equal(f.reads.length, 3);
  pane.dispose();
});
