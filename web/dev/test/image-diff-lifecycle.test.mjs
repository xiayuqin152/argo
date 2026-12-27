import test from 'node:test';
import assert from 'node:assert/strict';
import { createImageDiff } from '../../js/image-diff-view.js';

const deferred = () => {
  let resolve, reject;
  const promise = new Promise((yes, no) => { resolve = yes; reject = no; });
  return { promise, resolve, reject };
};
const turn = () => new Promise(setImmediate);
async function until(predicate, label) {
  for (let i = 0; i < 50; i++) {
    if (predicate()) return;
    await turn();
  }
  assert.fail(`timed out: ${label}`);
}

class El {
  constructor(tag) {
    this.tagName = tag;
    this.nodeType = 1;
    this.children = [];
    this.dataset = {};
    this.style = {};
    this.attrs = {};
    this.textContent = '';
    this.clientWidth = 640;
    this.clientHeight = 360;
  }
  setAttribute(key, value) { this.attrs[key] = String(value); }
  addEventListener() {}
  append(...nodes) { this.children.push(...nodes.flat(Infinity).filter((x) => x != null)); }
  replaceChildren(...nodes) { this.children = nodes.flat(Infinity).filter((x) => x != null); }
  querySelector() { return null; }
}

function install(t) {
  const previous = { Image: globalThis.Image, document: globalThis.document, ResizeObserver: globalThis.ResizeObserver,
    create: URL.createObjectURL, revoke: URL.revokeObjectURL };
  const active = new Set(), events = [], loads = [];
  let serial = 0;
  URL.createObjectURL = (blob) => {
    assert.ok(blob instanceof Blob);
    const url = `blob:controlled-${++serial}`;
    active.add(url); events.push(['create', url]);
    return url;
  };
  URL.revokeObjectURL = (url) => { active.delete(url); events.push(['revoke', url]); };
  globalThis.Image = class {
    constructor() { this.style = {}; }
    set src(value) {
      this._src = value;
      loads.push(value);
      queueMicrotask(() => {
        this.naturalWidth = 100;
        this.naturalHeight = 100;
        this.onload?.();
      });
    }
    get src() { return this._src; }
  };
  const pixels = () => new Uint8ClampedArray(100 * 100 * 4);
  const makeCtx = () => {
    // Match WHATWG HTML Canvas origin-clean: once tainted by a non-blob image,
    // getImageData() throws permanently on this canvas until a fresh canvas is created.
    let tainted = false;
    return {
      clearRect() {},
      drawImage(source) { if (!String(source.src).startsWith('blob:')) tainted = true; },
      getImageData() {
        if (tainted) throw new Error('controlled protected-canvas read');
        return { data: pixels() };
      },
      createImageData() { return { data: pixels() }; },
      putImageData() {},
    };
  };
  globalThis.document = {
    createElement(tag) {
      if (tag === 'canvas') {
        const ctx = makeCtx();
        return { width: 0, height: 0, style: {}, getContext: () => ctx };
      }
      return new El(tag);
    },
    createTextNode(text) { return { nodeType: 3, textContent: text }; },
  };
  globalThis.ResizeObserver = undefined;
  t.after(() => {
    globalThis.Image = previous.Image;
    globalThis.document = previous.document;
    globalThis.ResizeObserver = previous.ResizeObserver;
    URL.createObjectURL = previous.create;
    URL.revokeObjectURL = previous.revoke;
  });
  return { active, events, loads };
}

function start(fetchBlob) {
  return createImageDiff({
    before: { url: 'controlled:before', label: 'before' },
    after: { url: 'controlled:after', label: 'after' },
    mode: 'diff', fetchBlob,
  });
}

test('fallback builds a preview and normal destroy revokes every pixel Blob URL', async (t) => {
  const probe = install(t), requests = [];
  const view = start((url) => {
    const d = deferred(); requests.push({ url, ...d }); return d.promise;
  });
  await until(() => requests.length === 1, 'first fallback fetch');
  requests[0].resolve(new Blob(['before']));
  await until(() => requests.length === 2, 'second fallback fetch');
  requests[1].resolve(new Blob(['after']));
  await until(() => view.state.diff, 'successful fallback preview');
  assert.ok(view.state.diff.canvas);
  assert.equal(probe.active.size, 2);
  assert.deepEqual(probe.loads.filter((url) => url.startsWith('blob:')),
    ['blob:controlled-1', 'blob:controlled-2']);
  view.destroy();
  assert.equal(probe.active.size, 0);
  assert.deepEqual(probe.events.filter(([kind]) => kind === 'revoke').map(([, url]) => url).sort(),
    ['blob:controlled-1', 'blob:controlled-2']);
});

test('destroy during delayed fallback fetch leaves no live Blob URL', async (t) => {
  const probe = install(t), requests = [];
  const view = start((url) => {
    const d = deferred(); requests.push({ url, ...d }); return d.promise;
  });
  await until(() => requests.length === 1, 'first fallback fetch');
  view.destroy();
  assert.equal(probe.active.size, 0, 'no fallback URL exists at the destroy boundary');
  requests[0].resolve(new Blob(['before']));
  await turn();
  assert.deepEqual(
    { live: [...probe.active], createsAfterDestroy: probe.events.filter(([kind]) => kind === 'create'), requests: requests.length },
    { live: [], createsAfterDestroy: [], requests: 1 },
    'a destroyed viewer must not fetch further or allocate unrevoked object URLs',
  );
});

test('partial fallback failure then retry reuses existing pixelImg without leaking Blob URLs and allocates untainted canvas', async (t) => {
  const probe = install(t);
  let afterAttempts = 0;
  const view = start(async (url) => {
    if (url === 'controlled:after') {
      afterAttempts++;
      if (afterAttempts === 1) throw new Error('transient network error');
    }
    return new Blob([url]);
  });
  await until(() => afterAttempts === 1, 'first attempt failed on after');
  await turn();
  assert.equal(view.state.diff, null);
  assert.equal(probe.active.size, 1, 'only before pixelURL stays cached after partial failure');

  view.setMode('side');
  view.setMode('diff');
  await until(() => view.state.diff, 'retry succeeded on untainted canvas');
  assert.ok(view.state.diff.canvas);
  assert.equal(probe.active.size, 2, 'no duplicate/leaked blob URL on retry');
  view.destroy();
  assert.equal(probe.active.size, 0);
});
