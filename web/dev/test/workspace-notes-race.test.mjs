// WN race/conflict regressions: drive the real workspace-notes.js with deferred
// answers. Every old read/write must lose to the state object of the new popover.
import test from 'node:test';
import assert from 'node:assert/strict';
import { register } from 'node:module';

register(new URL('./support/workspace-notes-loader.mjs', import.meta.url));

const documentEvents = new Map(), windowEvents = new Map(), busEvents = new Map();
const listen = (events, type, fn) => {
  if (!events.has(type)) events.set(type, new Set());
  events.get(type).add(fn);
};
const dispatch = (events, type, event) => {
  for (const fn of [...(events.get(type) || [])]) fn(event);
};

class FakeNode {
  constructor(nodeType) { this.nodeType = nodeType; this.parentNode = null; }
}
class FakeText extends FakeNode {
  constructor(text) { super(3); this.textContent = String(text); }
  contains(node) { return node === this; }
}
class FakeElement extends FakeNode {
  constructor(tag) {
    super(1);
    this.tagName = tag.toUpperCase(); this.childNodes = []; this.dataset = {}; this.style = {};
    this.attrs = {}; this._on = {}; this.className = ''; this.hidden = false; this.disabled = false;
    this.value = ''; this.isConnected = true;
  }
  _adopt(node) { node.parentNode = this; node.isConnected = this.isConnected; return node; }
  append(...nodes) { for (const node of nodes) this.childNodes.push(this._adopt(node)); }
  replaceChildren(...nodes) {
    if (this.childNodes.some(node => node.contains(document.activeElement))) document.activeElement = document.body;
    for (const old of this.childNodes) { old.parentNode = null; old.isConnected = false; }
    this.childNodes = []; this.append(...nodes);
  }
  insertBefore(node, before) {
    if (node.parentNode) node.parentNode.childNodes = node.parentNode.childNodes.filter((n) => n !== node);
    const i = this.childNodes.indexOf(before);
    if (i < 0) this.append(node);
    else { this._adopt(node); this.childNodes.splice(i, 0, node); }
    return node;
  }
  remove() {
    if (this.contains(document.activeElement)) document.activeElement = document.body;
    if (this.parentNode) this.parentNode.childNodes = this.parentNode.childNodes.filter((n) => n !== this);
    this.parentNode = null; this.isConnected = false;
  }
  contains(node) { return node === this || this.childNodes.some((n) => n.contains?.(node)); }
  // Model the focus loss from hidden/disabled controls; this is an offline
  // DOM seam, not a browser engine or native UI focus measurement.
  set hidden(value) {
    this._hidden = value;
    if (value && globalThis.document && this.contains(document.activeElement)) document.activeElement = document.body;
  }
  get hidden() { return this._hidden; }
  set disabled(value) {
    this._disabled = value;
    if (value && globalThis.document?.activeElement === this) document.activeElement = document.body;
  }
  get disabled() { return this._disabled; }
  focus() {
    if (this.disabled || !this.getClientRects().length || document.activeElement === this) return;
    document.activeElement = this;
    dispatch(documentEvents, 'focusin', { target: this });
  }
  click() { return this._on.click?.({ target: this, preventDefault() {} }); }
  submit() { return this._on.submit?.({ target: this, preventDefault() {} }); }
  input(value) { this.value = value; return this._on.input?.({ target: this }); }
  setAttribute(k, v) {
    this.attrs[k] = String(v);
    if (k === 'hidden' || k === 'disabled') this[k] = true;
    if (k === 'value') this.value = String(v);
  }
  removeAttribute(k) {
    delete this.attrs[k];
    if (k === 'hidden' || k === 'disabled') this[k] = false;
  }
  getAttribute(k) { return this.attrs[k] ?? null; }
  getBoundingClientRect() { return { left: 0, right: 300, top: 0, width: 300, height: 200 }; }
  getClientRects() {
    for (let node = this; node; node = node.parentNode) if (node.hidden || !node.isConnected) return [];
    return [{}];
  }
  querySelectorAll() { return []; }
  get classList() {
    const self = this;
    return {
      add(...names) { self.className = [...new Set([...self.className.split(/\s+/).filter(Boolean), ...names])].join(' '); },
      contains(name) { return self.className.split(/\s+/).includes(name); },
    };
  }
  get textContent() { return this.childNodes.map((n) => n.textContent).join(''); }
  set textContent(value) { this.replaceChildren(new FakeText(value)); }
}

const overlays = new FakeElement('div');
const body = new FakeElement('body');
const keydownListeners = new Set();
const keydownCapture = new Set();
const nestedOverlays = new Map();
body.append(overlays);
globalThis.Node = FakeNode;
globalThis.document = {
  body, activeElement: body, hidden: false,
  createElement: (tag) => new FakeElement(tag),
  createTextNode: (text) => new FakeText(text),
  getElementById: (id) => id === 'overlays' ? overlays : null,
  querySelector: (selector) => nestedOverlays.get(selector) || null,
  addEventListener(type, fn, capture) {
    listen(documentEvents, type, fn);
    if (type !== 'keydown') return;
    keydownListeners.add(fn);
    if (capture === true) keydownCapture.add(fn);
  },
  removeEventListener(type, fn, capture) {
    documentEvents.get(type)?.delete(fn);
    if (type !== 'keydown') return;
    keydownListeners.delete(fn);
    if (capture === true) keydownCapture.delete(fn);
  },
};
globalThis.window = globalThis;
globalThis.innerWidth = 1280; globalThis.innerHeight = 900;
globalThis.addEventListener = (type, fn) => listen(windowEvents, type, fn);
globalThis.removeEventListener = (type, fn) => windowEvents.get(type)?.delete(fn);
globalThis.CSS = { escape: String };
globalThis.__wnToasts = [];
globalThis.__wnApis = {};
globalThis.__wnApp = { workspaces: [], settings: {} };
globalThis.__wnBus = {
  on(type, fn) { listen(busEvents, type, fn); return () => busEvents.get(type)?.delete(fn); },
  emit(type, event) { dispatch(busEvents, type, event); },
};

const wn = await import('../../js/workspace-notes.js');
const flush = async () => { for (let i = 0; i < 4; i++) await new Promise((r) => setTimeout(r, 0)); };
const defer = () => { let resolve, reject; const promise = new Promise((r, j) => { resolve = r; reject = j; }); return { promise, resolve, reject }; };
const keydown = (target, options = {}) => {
  const e = {
    key: 'Enter', ctrlKey: false, metaKey: false, isComposing: false, keyCode: 13,
    target, ...options, defaultPrevented: false, propagationStopped: false,
    preventDefault() { this.defaultPrevented = true; },
    stopPropagation() { this.propagationStopped = true; },
  };
  for (const fn of [...keydownListeners]) fn(e);
  return e;
};
const escapeKey = (target, options = {}) => {
  const e = {
    type: 'keydown', key: 'Escape', code: 'Escape', keyCode: 27, isComposing: false,
    target, ...options, defaultPrevented: false, propagationStopped: false,
    preventDefault() { this.defaultPrevented = true; },
    stopPropagation() { this.propagationStopped = true; },
  };
  for (const fn of [...keydownCapture]) fn(e);
  return e;
};
const link = (id, title, url = 'https://example.com/doc') => ({ id, kind: 'doc', title, url });
const snapshot = (text, revision, links = []) => ({ ok: true, text, revision, links, details: { notes: !!text, links: links.length } });
const pop = () => overlays.childNodes.at(-1);
const all = (root, cls) => {
  const out = [];
  const walk = (node) => {
    if (node.classList?.contains(cls)) out.push(node);
    for (const child of node.childNodes || []) walk(child);
  };
  walk(root); return out;
};
const one = (cls) => all(pop(), cls)[0];
const titles = () => all(pop(), 'ws-link-title').map((n) => n.textContent);
const open = (id, name = id.toUpperCase(), hostID = id) => {
  const ws = { id, name, hostID };
  globalThis.__wnApp.workspaces.push(ws);
  wn.openWorkspaceDetails(ws, { x: 20, y: 20 });
};
const staticAPI = (initial) => {
  const state = { ...initial };
  return {
    state,
    workspaceNote: async () => ({ text: state.text, revision: state.revision }),
    workspaceLinks: async () => ({ links: state.links, revision: state.revision }),
    setWorkspaceNote: async (_id, text, revision) => {
      if (revision !== '*' && revision !== state.revision) throw conflict(state);
      Object.assign(state, snapshot(text, state.revision + '+', state.links)); return snapshot(state.text, state.revision, state.links);
    },
    addWorkspaceLink: async (_id, draft, revision) => {
      if (revision !== '*' && revision !== state.revision) throw conflict(state);
      const links = [...state.links, { id: 'new-' + state.links.length, ...draft }];
      Object.assign(state, snapshot(state.text, state.revision + '+', links)); return snapshot(state.text, state.revision, state.links);
    },
    removeWorkspaceLink: async (_id, id, revision) => {
      if (revision !== '*' && revision !== state.revision) throw conflict(state);
      const links = state.links.filter((l) => l.id !== id);
      Object.assign(state, snapshot(state.text, state.revision + '+', links)); return snapshot(state.text, state.revision, state.links);
    },
  };
};
const conflict = (state) => ({ status: 409, code: 'details_changed', message: '详情已变化', body: { current: snapshot(state.text, state.revision, state.links) } });

test.afterEach(() => {
  wn.closeWorkspaceDetails(); wn.initWorkspaceNotes({ mr: null });
  assert.equal(keydownListeners.size, 0, 'closing removes the document keyboard handler');
  assert.equal(keydownCapture.size, 0, 'closing removes the capture listener');
  nestedOverlays.clear(); globalThis.__wnApis = {}; globalThis.__wnApp.workspaces = []; globalThis.__wnToasts = [];
  globalThis.__wnMarkdownCalls = 0; globalThis.__wnRenderMarkdown = null;
});

for (const modifier of ['ctrlKey', 'metaKey']) {
  test(`${modifier}+Enter saves the textarea draft once while busy, with a visible hint`, async () => {
    const pending = defer(), calls = [];
    const api = staticAPI({ text: 'original', revision: 'r1', links: [] });
    api.setWorkspaceNote = (...args) => { calls.push(args); return pending.promise; };
    globalThis.__wnApis = { remote: api };
    open('workspace', 'Remote workspace', 'remote'); await flush();
    await one('ws-notes-edit-btn').click();
    const textarea = one('ws-notes-input');
    textarea.input('first line\nsecond line');
    assert.equal(document.activeElement, textarea);
    assert.equal(calls.length, 0, 'typing does not autosave');
    const hint = all(one('ws-notes-edit'), 'ws-details-hint')[0];
    assert.match(hint?.textContent || '', /Ctrl\/Cmd\+Enter.*保存.*Enter.*换行/);
    assert.equal(textarea.getAttribute('aria-describedby'), hint.id);
    const e = keydown(textarea, { [modifier]: true });
    assert.equal(e.defaultPrevented, true, 'save chord does not insert a newline');
    assert.equal(e.propagationStopped, true, 'the popover owns the save chord');
    assert.deepEqual(calls, [['workspace', 'first line\nsecond line', 'r1']]);
    assert.equal(one('primary').disabled, true);
    assert.equal(document.activeElement, textarea, 'starting the save keeps focus');
    keydown(textarea, { [modifier]: true, repeat: true });
    await one('primary').click();
    assert.equal(calls.length, 1, 'keyboard repeat and the button share the busy guard');
    pending.resolve(snapshot('first line\nsecond line', 'r2'));
    await flush();
    assert.equal(one('ws-notes-view').textContent, 'first line\nsecond line');
    assert.equal(one('ws-notes-edit').hidden, true);
    assert.equal(keydown(textarea, { [modifier]: true }).defaultPrevented, false);
    assert.equal(calls.length, 1, 'a hidden editor cannot save again');
  });
}

test('ordinary Enter and IME confirmation pass through without saving', async () => {
  const api = staticAPI({ text: 'original', revision: 'r1', links: [] });
  let writes = 0;
  api.setWorkspaceNote = async () => { writes++; return snapshot('unexpected', 'r2'); };
  globalThis.__wnApis = { a: api };
  open('a'); await flush(); await one('ws-notes-edit-btn').click();
  const textarea = one('ws-notes-input');
  textarea.input('draft');
  for (const options of [
    {}, { shiftKey: true }, { altKey: true }, { key: 's', ctrlKey: true },
    { ctrlKey: true, isComposing: true }, { metaKey: true, isComposing: true },
    { ctrlKey: true, keyCode: 229 }, { metaKey: true, keyCode: 229 },
  ]) {
    const e = keydown(textarea, options);
    assert.equal(e.defaultPrevented, false, JSON.stringify(options));
    assert.equal(e.propagationStopped, false, JSON.stringify(options));
    assert.equal(one('ws-notes-edit').hidden, false);
    assert.equal(document.activeElement, textarea);
  }
  await flush();
  assert.equal(writes, 0);
  assert.equal(textarea.value, 'draft');
});

test('the save chord belongs only to the current editing textarea; Escape still cancels and returns focus', async () => {
  const api = staticAPI({ text: 'original', revision: 'r1', links: [] });
  let writes = 0;
  api.setWorkspaceNote = async () => { writes++; return snapshot('unexpected', 'r2'); };
  globalThis.__wnApis = { a: api };
  open('a'); await flush();
  assert.equal(keydown(one('ws-notes-input'), { ctrlKey: true }).defaultPrevented, false);
  await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('draft');
  await one('ws-link-add-toggle').click();
  const linkTitle = all(pop(), 'text').find((n) => n.tagName === 'INPUT');
  for (const target of [linkTitle, one('ws-details-close'), new FakeElement('textarea')]) {
    target.focus();
    const e = keydown(target, { metaKey: true });
    assert.equal(e.defaultPrevented, false);
    assert.equal(e.propagationStopped, false);
    assert.equal(document.activeElement, target);
  }
  one('ws-notes-input').focus();
  keydown(one('ws-notes-input'), { key: 'Escape' });
  assert.equal(one('ws-notes-edit').hidden, true);
  assert.equal(document.activeElement, one('ws-notes-edit-btn'));
  assert.equal(keydown(one('ws-notes-input'), { ctrlKey: true }).defaultPrevented, false);
  await flush();
  assert.equal(writes, 0);
});

for (const resolution of ['latest', 'overwrite']) {
  test(`keyboard save preserves a 409 draft until explicit ${resolution}`, async () => {
    const api = staticAPI({ text: 'original', revision: 'r1', links: [] });
    const calls = [];
    api.setWorkspaceNote = async (...args) => {
      calls.push(args);
      if (args[2] !== '*') throw conflict({ text: 'Agent note', revision: 'r2', links: [] });
      return snapshot(args[1], 'r3');
    };
    globalThis.__wnApis = { a: api };
    open('a'); await flush(); await one('ws-notes-edit-btn').click();
    const textarea = one('ws-notes-input');
    textarea.input('my draft');
    for (const modifier of ['ctrlKey', 'metaKey']) {
      keydown(textarea, { [modifier]: true }); await flush();
      assert.equal(textarea.value, 'my draft');
      assert.equal(one('ws-notes-edit').hidden, false);
      assert.equal(one('ws-details-conflict').hidden, false);
      assert.equal(document.activeElement, textarea);
    }
    assert.deepEqual(calls, [['a', 'my draft', 'r1'], ['a', 'my draft', 'r1']]);
    await one(`ws-conflict-${resolution}`).click(); await flush();
    assert.deepEqual(calls.map((args) => args[2]), resolution === 'overwrite' ? ['r1', 'r1', '*'] : ['r1', 'r1']);
    assert.equal(one('ws-notes-view').textContent, resolution === 'overwrite' ? 'my draft' : 'Agent note');
    assert.equal(one('ws-notes-edit').hidden, true);
  });
}

test('a failed keyboard save keeps the draft and retries only on a new explicit save', async () => {
  const api = staticAPI({ text: 'original', revision: 'r1', links: [] });
  const calls = [];
  api.setWorkspaceNote = async (...args) => {
    calls.push(args);
    if (calls.length === 1) throw new Error('offline');
    return snapshot(args[1], 'r2');
  };
  globalThis.__wnApis = { a: api };
  open('a'); await flush(); await one('ws-notes-edit-btn').click();
  const textarea = one('ws-notes-input');
  textarea.input('my draft');
  keydown(textarea, { ctrlKey: true }); await flush();
  assert.match(one('error-text').textContent, /offline/);
  assert.equal(textarea.value, 'my draft');
  assert.equal(document.activeElement, textarea);
  assert.equal(one('primary').disabled, false);
  assert.deepEqual(calls, [['a', 'my draft', 'r1']]);
  keydown(textarea, { metaKey: true }); await flush();
  assert.deepEqual(calls, [['a', 'my draft', 'r1'], ['a', 'my draft', 'r1']]);
  assert.equal(one('ws-notes-view').textContent, 'my draft');
});

for (const outcome of ['success', 'conflict', 'error']) {
  test(`a late keyboard save ${outcome} belongs to its original host/popover`, async () => {
    const pending = defer(), bCalls = [];
    const a = staticAPI({ text: 'A', revision: 'ra', links: [] });
    a.setWorkspaceNote = () => pending.promise;
    const b = staticAPI({ text: 'B', revision: 'rb', links: [] });
    b.setWorkspaceNote = async (...args) => { bCalls.push(args); return snapshot(args[1], 'rb2'); };
    globalThis.__wnApis = { a, b };
    open('same-id', 'A host', 'a'); await flush(); await one('ws-notes-edit-btn').click();
    const oldTextarea = one('ws-notes-input');
    oldTextarea.input('A draft'); keydown(oldTextarea, { ctrlKey: true });
    open('same-id', 'B host', 'b'); await flush(); await one('ws-notes-edit-btn').click();
    const textarea = one('ws-notes-input');
    textarea.input('B draft');
    assert.equal(keydownListeners.size, 1);
    assert.equal(keydown(oldTextarea, { metaKey: true }).defaultPrevented, false);
    if (outcome === 'success') pending.resolve(snapshot('A late', 'ra2'));
    else pending.reject(outcome === 'conflict' ? conflict({ text: 'A agent', revision: 'ra2', links: [] }) : new Error('A offline'));
    await flush();
    assert.equal(textarea.value, 'B draft');
    assert.equal(document.activeElement, textarea);
    assert.equal(one('ws-notes-view').textContent, 'B');
    assert.equal(one('ws-details-conflict').hidden, true);
    assert.equal(one('primary').disabled, false);
    assert.deepEqual(globalThis.__wnToasts, []);
    assert.deepEqual(bCalls, []);
    keydown(textarea, { metaKey: true }); await flush();
    assert.deepEqual(bCalls, [['same-id', 'B draft', 'rb']]);
    assert.equal(one('ws-notes-view').textContent, 'B draft');
  });
}

test('a host switch closes the editor, removes the shortcut and restores its entry focus during a save', async () => {
  const pending = defer();
  const api = staticAPI({ text: 'A', revision: 'ra', links: [] });
  let writes = 0;
  api.setWorkspaceNote = () => { writes++; return pending.promise; };
  globalThis.__wnApis = { a: api };
  const entry = new FakeElement('button'); entry.focus();
  open('a'); await flush(); await one('ws-notes-edit-btn').click();
  const textarea = one('ws-notes-input');
  textarea.input('draft'); keydown(textarea, { ctrlKey: true });
  assert.equal(writes, 1);
  globalThis.__wnBus.emit('host', 'b');
  assert.equal(wn.workspaceDetailsOpen(), false);
  assert.equal(keydownListeners.size, 0);
  assert.equal(document.activeElement, entry);
  assert.equal(keydown(textarea, { metaKey: true }).defaultPrevented, false);
  pending.resolve(snapshot('draft', 'ra2')); await flush();
  assert.equal(wn.workspaceDetailsOpen(), false);
  assert.equal(document.activeElement, entry);
  assert.equal(writes, 1);
});

// These are offline KeyboardEvent inputs to the production singleton's actual
// capture listener, not observations of a native input method's event sequence.
const composingEscapes = [
  ['isComposing', { isComposing: true }],
  ['keyCode 229', { isComposing: false, keyCode: 229 }],
];
for (const [name, options] of composingEscapes) {
  test(`IME Escape preserves the in-progress note draft (${name})`, async (t) => {
    const api = staticAPI({ text: '已保存备注', revision: 'r1', links: [] });
    let writes = 0;
    api.setWorkspaceNote = async () => { writes++; return snapshot('unexpected', 'r2'); };
    globalThis.__wnApis = { a: api };
    const entry = new FakeElement('button'); entry.focus();
    open('a'); await flush(); await one('ws-notes-edit-btn').click();
    const textarea = one('ws-notes-input'); textarea.input('尚未保存的中文草稿');
    assert.equal(keydownCapture.size, 1);
    const e = escapeKey(textarea, options);
    const observed = {
      editing: !one('ws-notes-edit').hidden,
      focusInEditor: document.activeElement === textarea,
      defaultPrevented: e.defaultPrevented, propagationStopped: e.propagationStopped,
      popoverOpen: wn.workspaceDetailsOpen(), writes,
    };
    // If Escape cancelled editing, reopening exposes whether the draft survived.
    if (!observed.editing) await one('ws-notes-edit-btn').click();
    observed.draft = one('ws-notes-input').value;
    t.diagnostic(JSON.stringify(observed));
    assert.deepEqual(observed, {
      editing: true, focusInEditor: true, defaultPrevented: false,
      propagationStopped: false, popoverOpen: true, writes: 0,
      draft: '尚未保存的中文草稿',
    });

    const cancel = escapeKey(textarea);
    assert.equal(cancel.defaultPrevented, true);
    assert.equal(cancel.propagationStopped, true);
    assert.equal(one('ws-notes-edit').hidden, true, 'normal Escape still cancels editing');
    assert.equal(document.activeElement, one('ws-notes-edit-btn'));
    await one('ws-notes-edit-btn').click();
    assert.equal(textarea.value, '已保存备注', 'an explicit cancel still discards the draft');
    escapeKey(textarea);
    const close = escapeKey(one('ws-notes-edit-btn'));
    assert.equal(close.defaultPrevented, true);
    assert.equal(close.propagationStopped, true);
    assert.equal(wn.workspaceDetailsOpen(), false, 'normal Escape outside editing still closes');
    assert.equal(document.activeElement, entry);
    assert.equal(keydownCapture.size, 0);
    assert.equal(writes, 0);
  });
}

test('IME Escape in the link input keeps the popover open without entering note editing', async () => {
  globalThis.__wnApis = { a: staticAPI({ text: 'note', revision: 'r1', links: [] }) };
  open('a'); await flush(); await one('ws-link-add-toggle').click();
  const title = all(pop(), 'text').find((n) => n.tagName === 'INPUT');
  title.input('中文链接标题');
  for (const [, options] of composingEscapes) {
    const e = escapeKey(title, options);
    assert.equal(e.defaultPrevented, false);
    assert.equal(e.propagationStopped, false);
    assert.equal(wn.workspaceDetailsOpen(), true);
    assert.equal(one('ws-notes-edit').hidden, true);
    assert.equal(document.activeElement, title);
    assert.equal(title.value, '中文链接标题');
  }
  escapeKey(title);
  assert.equal(wn.workspaceDetailsOpen(), false);
});

for (const selector of ['.menu', '.dialog']) {
  test(`a nested ${selector} retains Escape ownership with and without composition`, async () => {
    globalThis.__wnApis = { a: staticAPI({ text: 'note', revision: 'r1', links: [] }) };
    open('a'); await flush();
    for (const editing of [false, true]) {
      if (editing) { await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('draft'); }
      const nestedInput = new FakeElement('input'); nestedInput.focus();
      nestedOverlays.set(selector, nestedInput);
      for (const options of [{}, ...composingEscapes.map(([, event]) => event)]) {
        const e = escapeKey(nestedInput, options);
        assert.equal(e.defaultPrevented, false);
        assert.equal(e.propagationStopped, false);
        assert.equal(wn.workspaceDetailsOpen(), true);
        assert.equal(one('ws-notes-edit').hidden, !editing);
        assert.equal(document.activeElement, nestedInput);
        if (editing) assert.equal(one('ws-notes-input').value, 'draft');
      }
      nestedOverlays.delete(selector);
    }
  });
}

test('a late note/links read from A cannot replace B or be saved into B', async () => {
  const slowNote = defer(), slowLinks = defer();
  const local = staticAPI({ text: 'LOCAL note', revision: 'r-local', links: [] });
  let saved;
  local.setWorkspaceNote = async (id, text, revision) => { saved = { id, text, revision }; return snapshot(text, 'r-local-saved', []); };
  globalThis.__wnApis = {
    remote: { workspaceNote: () => slowNote.promise, workspaceLinks: () => slowLinks.promise },
    local,
  };
  open('remote'); open('local'); await flush();
  assert.equal(one('ws-notes-view').textContent, 'LOCAL note');
  slowNote.resolve({ text: 'REMOTE secret', revision: 'r-remote' });
  slowLinks.resolve({ links: [link('remote-link', 'REMOTE doc')], revision: 'r-remote' });
  await flush();
  assert.equal(one('ws-notes-view').textContent, 'LOCAL note');
  assert.deepEqual(titles(), []);
  await one('ws-notes-edit-btn').click();
  assert.equal(one('ws-notes-input').value, 'LOCAL note');
  await one('primary').click();
  assert.deepEqual(saved, { id: 'local', text: 'LOCAL note', revision: 'r-local' });
});

test('a late MR facts read from A cannot put A badge state on B link', async () => {
  const aFacts = defer(), bFacts = defer();
  const a = staticAPI({ text: 'A', revision: 'ra', links: [{ ...link('same', 'A MR', 'https://example.com/a'), kind: 'mr' }] });
  const b = staticAPI({ text: 'B', revision: 'rb', links: [{ ...link('same', 'B MR', 'https://example.com/b'), kind: 'mr' }] });
  globalThis.__wnApis = { a, b };
  wn.initWorkspaceNotes({ mr: { facts: (url) => url.endsWith('/a') ? aFacts.promise : bFacts.promise } });
  open('a'); await flush(); open('b'); await flush();
  aFacts.resolve({ label: 'A 失败', state: '失败', tone: 'failed' });
  await flush();
  assert.equal(one('ws-link-state'), undefined);
  bFacts.resolve({ label: 'B 通过', state: '通过', tone: 'success' });
  await flush();
  assert.equal(one('ws-link-state').textContent, '通过');
});

for (const operation of ['save', 'add', 'remove']) {
  test(`a late ${operation} response from A cannot rewrite B`, async () => {
    const pending = defer();
    const aLinks = operation === 'remove' ? [link('same', 'A link')] : [];
    const bLinks = operation === 'remove' ? [link('same', 'B link')] : [link('b', 'B doc')];
    const a = staticAPI({ text: 'A note', revision: 'ra', links: aLinks });
    const b = staticAPI({ text: 'B note', revision: 'rb', links: bLinks });
    globalThis.__wnApis = { a, b };
    open('a'); await flush();
    let request;
    if (operation === 'save') {
      a.setWorkspaceNote = () => pending.promise;
      await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('A draft');
      request = one('primary').click();
    } else if (operation === 'add') {
      a.addWorkspaceLink = () => pending.promise;
      await one('ws-link-add-toggle').click();
      one('addKind');
      all(pop(), 'text').find((n) => n.tagName === 'SELECT').value = 'doc';
      const inputs = all(pop(), 'text').filter((n) => n.tagName === 'INPUT');
      inputs[0].input('A new link'); inputs[1].input('https://example.com/new');
      request = one('ws-link-form').submit();
    } else {
      a.removeWorkspaceLink = () => pending.promise;
      request = one('ws-link-remove').click();
    }
    await flush(); open('b'); await flush();
    pending.resolve(snapshot('A late write', 'ra-late', operation === 'remove' ? [] : [link('late', 'A late link')]));
    await request; await flush();
    assert.equal(one('ws-notes-view').textContent, 'B note');
    assert.deepEqual(titles(), bLinks.map((l) => l.title));
  });
}

test('note conflict keeps the draft and 载入最新 applies the current snapshot', async () => {
  const api = staticAPI({ text: '旧备注', revision: 'r1', links: [] });
  const current = { text: 'Agent 新备注', revision: 'r2', links: [] };
  api.setWorkspaceNote = async () => { throw conflict(current); };
  globalThis.__wnApis = { a: api };
  open('a'); await flush();
  await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('我的草稿');
  await one('primary').click();
  assert.match(one('ws-details-conflict').textContent, /载入最新/);
  assert.equal(one('ws-notes-input').value, '我的草稿');
  await one('ws-conflict-latest').click();
  assert.equal(one('ws-notes-view').textContent, 'Agent 新备注');
  assert.equal(one('ws-notes-edit').hidden, true);
});

test('note conflict 覆盖 is the only path that sends If-Match star', async () => {
  const api = staticAPI({ text: '旧备注', revision: 'r1', links: [] });
  const revisions = [];
  api.setWorkspaceNote = async (_id, text, revision) => {
    revisions.push(revision);
    if (revision !== '*') throw conflict({ text: 'Agent 新备注', revision: 'r2', links: [] });
    return snapshot(text, 'r3', []);
  };
  globalThis.__wnApis = { a: api };
  open('a'); await flush();
  await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('我的草稿');
  await one('primary').click(); await one('ws-conflict-overwrite').click();
  assert.deepEqual(revisions, ['r1', '*']);
  assert.equal(one('ws-notes-view').textContent, '我的草稿');
});

test('link removal conflict uses the shared revision and explicit overwrite', async () => {
  const api = staticAPI({ text: '', revision: 'r1', links: [link('remove', '要移除'), link('keep', 'Agent 新链接')] });
  const revisions = [];
  api.removeWorkspaceLink = async (_id, id, revision) => {
    revisions.push(revision);
    if (revision !== '*') throw conflict(api.state);
    return snapshot('', 'r3', api.state.links.filter((l) => l.id !== id));
  };
  globalThis.__wnApis = { a: api };
  open('a'); await flush();
  await one('ws-link-remove').click(); await one('ws-conflict-overwrite').click();
  assert.deepEqual(revisions, ['r1', '*']);
  assert.deepEqual(titles(), ['Agent 新链接']);
});

for (const newer of ['draft A with later B', '']) test(`inflight draft: successful save preserves ${newer ? 'new text' : 'a later clear'}`, { timeout: 5000 }, async t => {
  const pending = defer(), calls = [], api = staticAPI({ text: 'original', revision: 'r1', links: [] });
  api.setWorkspaceNote = (id, text, revision) => {
    calls.push({ id, text, revision });
    return calls.length === 1 ? pending.promise : Promise.resolve(snapshot(text, 'r3'));
  };
  globalThis.__wnApis = { a: api }; open('a'); await flush();
  await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('draft A');
  const saving = one('primary').click();
  t.after(async () => { pending.resolve(snapshot('draft A', 'r2')); await saving; });
  const input = one('ws-notes-input');
  assert.equal(input.disabled, false); assert.equal(one('primary').disabled, true);
  input.input(newer); input.focus(); input.selectionStart = input.selectionEnd = newer.length;
  await one('primary').click();
  assert.equal(calls.length, 1, 'busy clicks must not dispatch another save');
  pending.resolve(snapshot('draft A', 'r2')); await saving;
  const hidden = one('ws-notes-edit').hidden;
  if (hidden) await one('ws-notes-edit-btn').click();
  assert.equal(one('ws-notes-input').value, newer, `new draft lost after success and reopening; editor hidden=${hidden}`);
  assert.equal(hidden, false, 'later input must remain visibly editable');
  assert.equal(document.activeElement, input); assert.equal(input.selectionStart, newer.length);
  assert.match(one('ws-details-status').textContent, /后续修改尚未保存/);
  assert.equal(one('primary').disabled, false);
  assert.deepEqual(calls, [{ id: 'a', text: 'draft A', revision: 'r1' }]);
  await one('primary').click();
  assert.deepEqual(calls[1], { id: 'a', text: newer, revision: 'r2' });
  assert.equal(one('ws-notes-edit').hidden, true);
  if (newer) assert.equal(one('ws-notes-view').textContent, newer);
  else assert.match(one('ws-notes-view').textContent, /还没有备注/);
});

test('inflight draft: unchanged content still exits edit mode after success', { timeout: 5000 }, async t => {
  const pending = defer(), api = staticAPI({ text: 'original', revision: 'r1', links: [] });
  api.setWorkspaceNote = () => pending.promise;
  globalThis.__wnApis = { a: api }; open('a'); await flush();
  await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('same draft');
  const saving = one('primary').click();
  t.after(async () => { pending.resolve(snapshot('same draft', 'r2')); await saving; });
  pending.resolve(snapshot('same draft', 'r2')); await saving;
  assert.equal(one('ws-notes-edit').hidden, true); assert.equal(one('ws-notes-view').textContent, 'same draft');
  assert.equal(one('primary').disabled, false);
});

test('inflight draft: failure keeps later edits and retries only on an explicit save', { timeout: 5000 }, async t => {
  const pending = defer(), calls = [], api = staticAPI({ text: 'original', revision: 'r1', links: [] });
  api.setWorkspaceNote = (id, text, revision) => {
    calls.push({ id, text, revision });
    return calls.length === 1 ? pending.promise.then(() => { throw Error('controlled offline'); }) : Promise.resolve(snapshot(text, 'r2'));
  };
  globalThis.__wnApis = { a: api }; open('a'); await flush();
  await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('draft A');
  const saving = one('primary').click();
  t.after(async () => { pending.resolve(); await saving; });
  one('ws-notes-input').input('later B'); pending.resolve(); await saving;
  assert.equal(one('ws-notes-edit').hidden, false); assert.equal(one('ws-notes-input').value, 'later B');
  assert.match(one('ws-notes-edit').textContent, /保存失败：controlled offline/);
  assert.equal(one('primary').disabled, false); assert.equal(calls.length, 1);
  await one('primary').click();
  assert.deepEqual(calls[1], { id: 'a', text: 'later B', revision: 'r1' });
});

test('inflight draft: explicit conflict overwrite preserves edits made during that overwrite', { timeout: 5000 }, async t => {
  const first = defer(), forced = defer(), calls = [], api = staticAPI({ text: 'original', revision: 'r1', links: [] });
  api.setWorkspaceNote = (id, text, revision) => {
    calls.push({ id, text, revision });
    if (calls.length === 1) return first.promise.then(() => { throw conflict({ text: 'remote', revision: 'r2', links: [] }); });
    return calls.length === 2 ? forced.promise : Promise.resolve(snapshot(text, 'r4'));
  };
  globalThis.__wnApis = { a: api }; open('a'); await flush();
  await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('draft A');
  const saving = one('primary').click();
  t.after(async () => { first.resolve(); forced.resolve(snapshot('later B', 'r3')); await saving; await flush(); });
  one('ws-notes-input').input('later B'); first.resolve(); await saving;
  assert.equal(one('ws-notes-input').value, 'later B'); assert.equal(one('ws-notes-edit').hidden, false);
  assert.match(one('ws-details-conflict').textContent, /明确覆盖/); assert.equal(calls.length, 1);
  await one('ws-conflict-overwrite').click();
  assert.deepEqual(calls[1], { id: 'a', text: 'later B', revision: '*' });
  one('ws-notes-input').input('newer C');
  forced.resolve(snapshot('later B', 'r3')); await flush();
  assert.equal(one('ws-notes-edit').hidden, false); assert.equal(one('ws-notes-input').value, 'newer C');
  assert.equal(one('primary').disabled, false); assert.equal(calls.length, 2);
  await one('primary').click();
  assert.deepEqual(calls[2], { id: 'a', text: 'newer C', revision: 'r3' });
});

test('inflight draft: loading latest after a conflict explicitly discards the later input', { timeout: 5000 }, async t => {
  const pending = defer(), api = staticAPI({ text: 'original', revision: 'r1', links: [] });
  api.setWorkspaceNote = () => pending.promise.then(() => { throw conflict({ text: 'remote latest', revision: 'r2', links: [] }); });
  globalThis.__wnApis = { a: api }; open('a'); await flush();
  await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('draft A');
  const saving = one('primary').click();
  t.after(async () => { pending.resolve(); await saving; });
  one('ws-notes-input').input('later B'); pending.resolve(); await saving;
  assert.equal(one('ws-notes-input').value, 'later B'); assert.equal(one('ws-notes-edit').hidden, false);
  await one('ws-conflict-latest').click();
  assert.equal(one('ws-notes-edit').hidden, true); assert.equal(one('ws-notes-view').textContent, 'remote latest');
  await one('ws-notes-edit-btn').click(); assert.equal(one('ws-notes-input').value, 'remote latest');
});

for (const outcome of ['success', 'failure', '409']) test(`inflight draft: retired host/popover ${outcome} cannot release a new save`, { timeout: 5000 }, async t => {
  const first = defer(), second = defer(), calls = [];
  const a = staticAPI({ text: 'A original', revision: 'ra', links: [] });
  const b = staticAPI({ text: 'B original', revision: 'rb', links: [] });
  a.setWorkspaceNote = (id, text, revision) => {
    calls.push({ host: 'a', id, text, revision });
    return first.promise.then(() => {
      if (outcome === 'failure') throw Error('old offline');
      if (outcome === '409') throw conflict({ text: 'old remote', revision: 'ra2', links: [] });
      return snapshot(text, 'ra2');
    });
  };
  b.setWorkspaceNote = (id, text, revision) => { calls.push({ host: 'b', id, text, revision }); return second.promise; };
  globalThis.__wnApis = { a, b };
  wn.openWorkspaceDetails({ id: 'same-id', name: 'A', hostID: 'a' }); await flush();
  await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('A submitted');
  const oldSave = one('primary').click(); one('ws-notes-input').input('A later');
  wn.openWorkspaceDetails({ id: 'same-id', name: 'B', hostID: 'b' }); await flush();
  await one('ws-notes-edit-btn').click(); one('ws-notes-input').input('B submitted');
  const currentSave = one('primary').click();
  t.after(async () => { first.resolve(); second.resolve(snapshot('B submitted', 'rb2')); await Promise.all([oldSave, currentSave]); });
  const input = one('ws-notes-input'), toastCount = globalThis.__wnToasts.length;
  input.input('B later'); input.focus(); first.resolve(); await oldSave;
  assert.equal(one('primary').disabled, true); assert.equal(one('ws-details-status').textContent, '正在保存…');
  assert.equal(input.value, 'B later'); assert.equal(document.activeElement, input);
  assert.equal(one('ws-details-conflict').hidden, true); assert.equal(globalThis.__wnToasts.length, toastCount);
  assert.deepEqual(calls, [{ host: 'a', id: 'same-id', text: 'A submitted', revision: 'ra' }, { host: 'b', id: 'same-id', text: 'B submitted', revision: 'rb' }]);
  second.resolve(snapshot('B submitted', 'rb2')); await currentSave;
  assert.equal(one('ws-notes-edit').hidden, false); assert.equal(input.value, 'B later');
  assert.equal(one('primary').disabled, false); assert.equal(calls.length, 2);
});
// The save button and keyboard shortcut both enter saveNotes(). This base
// does not contain the separate shortcut patch: leaving the textarea focused
// while invoking the real button callback tests that common production seam.
async function pendingSave(t, owner = 'textarea') {
  const pending = defer();
  const api = staticAPI({ text: 'saved note', revision: 'r1', links: [link('doc', 'Document')] });
  const calls = [];
  api.setWorkspaceNote = (...args) => { calls.push(args); return pending.promise; };
  globalThis.__wnApis = { a: api };
  open('a'); await flush();
  one('ws-notes-edit-btn').click();
  const textarea = one('ws-notes-input'), editor = one('ws-notes-edit');
  const edit = one('ws-notes-edit-btn'), save = one('primary');
  textarea.input('my draft');
  if (owner === 'button') save.focus();
  const request = save.click();
  t.after(async () => { pending.resolve(snapshot('my draft', 'r2', api.state.links)); await request; });
  const finish = async error => {
    if (error) pending.reject(error);
    else pending.resolve(snapshot('my draft', 'r2', api.state.links));
    await request;
  };
  return { textarea, editor, edit, save, finish, calls };
}

for (const owner of ['textarea', 'button']) {
  test(`save focus: success returns ${owner} ownership to visible edit`, { timeout: 5000 }, async t => {
    const f = await pendingSave(t, owner);
    assert.equal(f.save.disabled, true);
    assert.equal(document.activeElement, owner === 'textarea' ? f.textarea : document.body);
    await f.finish();
    assert.equal(f.editor.hidden, true);
    assert.equal(f.edit.hidden, false);
    assert.ok(document.activeElement === f.edit, 'SAVE_FOCUS_NOT_RETURNED_TO_VISIBLE_EDIT');
    assert.deepEqual(f.calls, [['a', 'my draft', 'r1']]);
    assert.equal(documentEvents.get('focusin')?.size || 0, 0);
    assert.equal(windowEvents.get('blur')?.size || 0, 0);
  });
}

for (const destination of ['link', 'external', 'external-then-body', 'window-blur']) {
  test(`save focus: ${destination} retires the pending handoff`, { timeout: 5000 }, async t => {
    const f = await pendingSave(t);
    const outside = new FakeElement('input'); body.append(outside);
    t.after(() => outside.remove());
    const linkBtn = destination === 'link' ? one('ws-link-open') : null;
    if (destination === 'link') linkBtn.focus();
    else if (destination.startsWith('external')) {
      outside.focus();
      if (destination === 'external-then-body') outside.remove();
    }
    else dispatch(windowEvents, 'blur');
    assert.equal(documentEvents.get('focusin')?.size || 0, 0, 'new owner immediately retires the old handoff');
    await f.finish();
    assert.equal(f.editor.hidden, true);
    const expected = destination === 'link' ? linkBtn : destination === 'external' ? outside : document.body;
    assert.equal(document.activeElement, expected, 'a newer focus owner must win, including after its node disappears');
  });
}

for (const ending of ['close', 'host', 'replacement']) {
  test(`save focus: ${ending} releases ownership before a late result`, { timeout: 5000 }, async t => {
    const f = await pendingSave(t);
    if (ending === 'host') globalThis.__wnBus.emit('host');
    else if (ending === 'replacement') {
      globalThis.__wnApis.b = staticAPI({ text: 'B note', revision: 'rb', links: [] });
      open('b'); await flush(); one('ws-notes-edit-btn').click();
    } else wn.closeWorkspaceDetails();
    const active = document.activeElement;
    assert.equal(documentEvents.get('focusin')?.size || 0, 0, 'closed editor releases focus listener immediately');
    assert.equal(windowEvents.get('blur')?.size || 0, 0, 'closed editor releases blur listener immediately');
    await f.finish();
    assert.equal(document.activeElement, active);
    assert.equal(wn.workspaceDetailsOpen(), ending === 'replacement');
    if (ending === 'replacement') assert.equal(one('ws-notes-input').value, 'B note');
  });
}

for (const error of [new Error('offline'), conflict({ text: 'other note', revision: 'r2', links: [] })]) {
  test(`save focus: ${error.status || 'failure'} keeps the editable draft`, { timeout: 5000 }, async t => {
    const f = await pendingSave(t, error.status ? 'textarea' : 'button');
    await f.finish(error);
    assert.equal(f.editor.hidden, false);
    assert.equal(f.textarea.value, 'my draft');
    assert.equal(document.activeElement, f.textarea);
    assert.equal(f.save.disabled, false);
    assert.equal(documentEvents.get('focusin')?.size || 0, 0);
    assert.equal(windowEvents.get('blur')?.size || 0, 0);
  });
}

test('memoization: single initial place() on open before fetch completes and skipped on title-only workspace-updated', async () => {
  const noteReq = defer(), linksReq = defer();
  globalThis.__wnApis = { local: { workspaceNote: () => noteReq.promise, workspaceLinks: () => linksReq.promise } };
  let rectCalls = 0;
  const origRect = FakeElement.prototype.getBoundingClientRect;
  FakeElement.prototype.getBoundingClientRect = function () {
    if (this.classList?.contains('ws-details-pop')) rectCalls++;
    return origRect.call(this);
  };
  try {
    open('w1', 'First name', 'local');
    assert.equal(rectCalls, 1, 'initial open paints and places exactly once before fetch resolves');
    noteReq.resolve({ text: 'hello', revision: 'r1' });
    linksReq.resolve({ links: [], revision: 'r1' });
    await flush();
    const afterLoad = rectCalls;
    assert.equal(afterLoad, 2, 'resolving content updates geometry once');
    globalThis.__wnBus.emit('workspace-updated', { ws: { id: 'w1', name: 'Renamed', hostID: 'local' } });
    assert.equal(one('ws-details-title').textContent, '工作区详情 · Renamed');
    assert.equal(rectCalls, afterLoad, 'title-only workspace-updated skips place()');
  } finally {
    FakeElement.prototype.getBoundingClientRect = origRect;
  }
});

test('memoization: renderFileMarkdown skips unchanged repaints and invalidates on real note changes', async () => {
  const api = staticAPI({ text: '# Notes', revision: 'r1', links: [link('l1', 'Doc 1')] });
  globalThis.__wnApis = { local: api };
  open('w1', 'Workspace 1', 'local'); await flush();
  assert.equal(globalThis.__wnMarkdownCalls, 1);
  const mdNode = one('ws-notes-md');
  assert.ok(mdNode);

  // Non-note mutations keep markdown calls at 1 and preserve .ws-notes-md identity.
  globalThis.__wnBus.emit('workspace-updated', { ws: { id: 'w1', name: 'Workspace 1 Renamed', hostID: 'local' } });
  await one('ws-link-add-toggle').click();
  const inputs = all(pop(), 'text').filter((n) => n.tagName === 'INPUT');
  inputs[0].input('Doc 2'); inputs[1].input('https://example.com/2');
  await one('ws-link-form').submit(); await flush();
  await all(pop(), 'ws-link-remove')[0].click(); await flush();
  await one('ws-notes-edit-btn').click();
  one('ws-notes-edit').childNodes.find((n) => n.classList?.contains('ws-details-actions')).childNodes[0].click(); // cancelEdit
  await one('ws-notes-edit-btn').click();
  await one('primary').click(); await flush(); // unchanged saveNotes
  assert.equal(globalThis.__wnMarkdownCalls, 1, 'zero extra renderFileMarkdown calls across unchanged interactions');
  assert.equal(one('ws-notes-md'), mdNode, '.ws-notes-md DOM node identity preserved');

  // In-flight save that updates st.text while later typing keeps st.editing === true
  // must re-render the saved text on a subsequent cancelEdit().
  const pending = defer();
  api.setWorkspaceNote = () => pending.promise;
  await one('ws-notes-edit-btn').click();
  one('ws-notes-input').input('saved while editing');
  const req = one('primary').click();
  one('ws-notes-input').input('unsaved later edit');
  pending.resolve(snapshot('saved while editing', 'r9', api.state.links));
  await req;
  assert.equal(one('ws-notes-edit').hidden, false);
  assert.equal(globalThis.__wnMarkdownCalls, 1, 'still editing: markdown not rendered yet');
  one('ws-notes-edit').childNodes.find((n) => n.classList?.contains('ws-details-actions')).childNodes[0].click(); // cancelEdit
  assert.equal(globalThis.__wnMarkdownCalls, 2, 'cancelEdit renders the newly saved text');
  assert.equal(one('ws-notes-view').textContent, 'saved while editing');

  // loadLatestConflict re-renders markdown.
  api.setWorkspaceNote = async () => { throw conflict({ text: 'remote conflict text', revision: 'r10', links: api.state.links }); };
  await one('ws-notes-edit-btn').click();
  one('ws-notes-input').input('local edit');
  await one('primary').click();
  await one('ws-conflict-latest').click();
  assert.equal(globalThis.__wnMarkdownCalls, 3);
  assert.equal(one('ws-notes-view').textContent, 'remote conflict text');

  // Error followed by retry re-renders markdown.
  let failOnce = true;
  globalThis.__wnApis.errhost = {
    workspaceNote: async () => {
      if (failOnce) { failOnce = false; throw new Error('boom'); }
      return { text: 'recovered note', revision: 'r1' };
    },
    workspaceLinks: async () => ({ links: [], revision: 'r1' }),
  };
  open('w2', 'Err WS', 'errhost'); await flush();
  assert.match(one('ws-notes-view').textContent, /读取失败：boom/);
  const callsBeforeRetry = globalThis.__wnMarkdownCalls;
  await all(one('ws-notes-view'), 'btn')[0].click(); await flush();
  assert.equal(globalThis.__wnMarkdownCalls, callsBeforeRetry + 1);
  assert.equal(one('ws-notes-view').textContent, 'recovered note');
});

test('memoization: link DOM nodes survive non-link updates, patch MR badges and remove state in place, and keep siblings', async () => {
  const mrFacts = defer();
  const api = staticAPI({
    text: 'note',
    revision: 'r1',
    links: [
      { id: 'mr1', kind: 'mr', title: 'MR One', url: 'https://example.com/mr/1' },
      { id: 'doc1', kind: 'doc', title: 'Doc One', url: 'https://example.com/doc/1' },
    ],
  });
  let factsReturnsNull = true;
  wn.initWorkspaceNotes({ mr: { facts: (url) => url.endsWith('/mr/1') ? (factsReturnsNull ? Promise.resolve(null) : mrFacts.promise) : Promise.resolve(null) } });
  globalThis.__wnApis = { local: api };
  open('w1', 'WS', 'local'); await flush();

  const liMr = all(pop(), 'ws-link')[0];
  const liDoc = all(pop(), 'ws-link')[1];
  const openMrBtn = all(liMr, 'ws-link-open')[0];
  const removeMrBtn = all(liMr, 'ws-link-remove')[0];

  // toggleAdd, submitLink busy/finally on error, unchanged saveNotes, workspace-updated preserve exact link DOM nodes.
  await one('ws-link-add-toggle').click();
  assert.equal(all(pop(), 'ws-link')[0], liMr);
  assert.equal(all(pop(), 'ws-link')[1], liDoc);
  const addPending = defer();
  const origAdd = api.addWorkspaceLink;
  api.addWorkspaceLink = () => addPending.promise;
  const inputs = all(pop(), 'text').filter((n) => n.tagName === 'INPUT');
  inputs[0].input('Bad Link'); inputs[1].input('https://example.com/bad');
  const addReq = one('ws-link-form').submit();
  assert.equal(all(pop(), 'ws-link')[0], liMr, 'submitLink busy preserves link DOM');
  addPending.reject(new Error('add failed'));
  await addReq;
  assert.equal(all(pop(), 'ws-link')[0], liMr, 'submitLink finally preserves link DOM');
  api.addWorkspaceLink = origAdd;
  await one('ws-link-add-toggle').click(); // close form

  await one('ws-notes-edit-btn').click();
  one('ws-notes-input').input('note v2');
  await one('primary').click(); await flush();
  assert.equal(all(pop(), 'ws-link')[0], liMr, 'saveNotes with unchanged links preserves link DOM');
  assert.equal(all(pop(), 'ws-link')[1], liDoc);

  globalThis.__wnBus.emit('workspace-updated', { ws: { id: 'w1', name: 'WS2', hostID: 'local' } });
  assert.equal(all(pop(), 'ws-link')[0], liMr, 'workspace-updated preserves link DOM');

  // Reopen with real deferred MR facts to verify in-place badge patching preserves <li> and .ws-link-open.
  factsReturnsNull = false;
  const api2 = staticAPI({
    text: 'note',
    revision: 'r1',
    links: [
      { id: 'mr2', kind: 'mr', title: 'MR Two', url: 'https://example.com/mr/2' },
      { id: 'doc2', kind: 'doc', title: 'Doc Two', url: 'https://example.com/doc/2' },
    ],
  });
  wn.initWorkspaceNotes({ mr: { facts: () => mrFacts.promise } });
  globalThis.__wnApis = { local: api2 };
  open('w2', 'WS2', 'local'); await flush();
  const liMr2 = all(pop(), 'ws-link')[0];
  const liDoc2 = all(pop(), 'ws-link')[1];
  const openMr2Btn = all(liMr2, 'ws-link-open')[0];
  mrFacts.resolve({ label: '已通过', state: '通过', tone: 'success' });
  await flush();
  assert.equal(all(pop(), 'ws-link')[0], liMr2, 'loadFacts patches MR badge in place on same <li>');
  assert.equal(all(liMr2, 'ws-link-open')[0], openMr2Btn, 'loadFacts preserves .ws-link-open identity');
  assert.equal(one('ws-link-state').textContent, '通过');

  // removeLink failure disables and re-enables remove button in place without replacing <li>.
  const rmFail = defer();
  const origRemove = api2.removeWorkspaceLink;
  api2.removeWorkspaceLink = () => rmFail.promise;
  const rmBtn2 = all(liMr2, 'ws-link-remove')[0];
  const rmReq = rmBtn2.click();
  assert.equal(all(pop(), 'ws-link')[0], liMr2);
  assert.equal(rmBtn2.disabled, true);
  rmFail.reject(new Error('network error'));
  await rmReq;
  assert.equal(all(pop(), 'ws-link')[0], liMr2, 'failed removeLink keeps <li> identity');
  assert.equal(rmBtn2.disabled, false, 'failed removeLink re-enables remove button in place');

  // removeLink success removes target and preserves sibling <li> identity.
  api2.removeWorkspaceLink = origRemove;
  await rmBtn2.click(); await flush();
  assert.deepEqual(all(pop(), 'ws-link'), [liDoc2], 'removing one link preserves sibling <li> node');
  assert.notEqual(openMrBtn, openMr2Btn);
  assert.notEqual(removeMrBtn, rmBtn2);
});
