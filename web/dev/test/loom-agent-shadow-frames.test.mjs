// BUG-09 (WebKit window.frames semantics): shadow-DOM-hosted iframes appear in
// WebKit's window[index] while invisible to doc.querySelectorAll('iframe, frame')
// and ownerDocument.activeElement === frame. Verify real loom-agent.js handles
// iframeAt/frameBox, localFrames order, frameFocused, and focusedIn through
// nested open shadow roots and <slot>s.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';

const agentPath = fileURLToPath(new URL('../../../mac/Resources/browser/loom-agent.js', import.meta.url));
const agentSource = fs.readFileSync(agentPath, 'utf8');

class Node {
  constructor(tag, doc) {
    this.nodeType = 1;
    this.localName = tag;
    this.tagName = tag.toUpperCase();
    this.ownerDocument = doc;
    this.children = [];
    this.parentNode = null;
    this.shadowRoot = null;
    this.assignedSlot = null;
    this.isConnected = true;
    this._root = doc;
  }
  get firstElementChild() { return this.children[0] || null; }
  get nextElementSibling() {
    const siblings = this.parentNode?.children;
    if (!siblings) return null;
    const i = siblings.indexOf(this);
    return i >= 0 ? (siblings[i + 1] || null) : null;
  }
  append(...nodes) {
    for (const n of nodes) {
      n.parentNode = this;
      this.children.push(n);
      setRoot(n, this._root);
    }
    return this;
  }
  contains(other) {
    for (let cur = other; cur; cur = cur.parentNode) if (cur === this) return true;
    return false;
  }
  getRootNode() { return this._root; }
  getAttribute() { return null; }
  getBoundingClientRect() { return { left: 10, top: 20, width: 200, height: 100 }; }
  get offsetWidth() { return 200; }
  get offsetHeight() { return 100; }
  get clientLeft() { return 0; }
  get clientTop() { return 0; }
  get clientWidth() { return 200; }
  get clientHeight() { return 100; }
}

function setRoot(node, root) {
  node._root = root;
  for (const c of node.children) setRoot(c, root);
}

function makeShadow(host) {
  const sr = {
    nodeType: 11,
    host,
    children: [],
    activeElement: null,
    get firstElementChild() { return this.children[0] || null; },
    append(...nodes) {
      for (const n of nodes) {
        n.parentNode = sr;
        sr.children.push(n);
        setRoot(n, sr);
      }
      return sr;
    },
  };
  host.shadowRoot = sr;
  return sr;
}

test('BUG-09: real loom-agent.js resolves nested shadow-DOM iframes in frameBox, frameFocused and localFrames', async () => {
  const doc = {
    nodeType: 9,
    children: [],
    activeElement: null,
    location: { href: 'https://example.com/' },
    get firstElementChild() { return this.children[0] || null; },
    querySelectorAll() { return []; }, // shadow-hosted iframes are NOT returned by document.querySelectorAll
  };
  const win = {
    document: doc,
    innerWidth: 1000,
    innerHeight: 700,
    length: 0,
    getComputedStyle: () => ({ paddingLeft: '0', paddingTop: '0', paddingRight: '0', paddingBottom: '0' }),
  };
  win.parent = win;
  win.window = win;
  doc.defaultView = win;

  const html = new Node('html', doc);
  const body = new Node('body', doc);
  doc.documentElement = html;
  doc.body = body;
  doc.children.push(html);
  html.append(body);

  // Nested open shadow hosts: body -> outerHost.shadowRoot -> innerHost.shadowRoot -> remoteIframe + localIframe.
  const outerHost = new Node('x-outer', doc);
  body.append(outerHost);
  const outerShadow = makeShadow(outerHost);
  const innerHost = new Node('x-inner', doc);
  outerShadow.append(innerHost);
  const innerShadow = makeShadow(innerHost);

  const remoteWin = { parent: win, length: 0 };
  const remoteIframe = new Node('iframe', doc);
  remoteIframe.contentWindow = remoteWin;
  Object.defineProperty(remoteIframe, 'contentDocument', { get() { throw new Error('cross-origin'); } });

  const localDoc = {
    nodeType: 9,
    children: [],
    activeElement: null,
    documentElement: {},
    location: { href: 'https://example.com/local-shadow' },
    get firstElementChild() { return this.children[0] || null; },
  };
  const localWin = { parent: win, length: 0, document: localDoc, innerWidth: 200, innerHeight: 100 };
  localDoc.defaultView = localWin;
  const localIframe = new Node('iframe', doc);
  localIframe.contentWindow = localWin;
  localIframe.contentDocument = localDoc;
  localWin.frameElement = localIframe;

  innerShadow.append(remoteIframe, localIframe);

  // WebKit exposes shadow-hosted iframes in win[index].
  win[0] = remoteWin;
  win[1] = localWin;
  win.length = 2;

  class StubInjectedScript {
    focusNode() { return 'done'; }
    retarget(el) { return el; }
    utils = { getAriaRole: () => 'textbox', getElementAccessibleName: () => '' };
  }

  const sandbox = vm.createContext({
    window: win,
    document: doc,
    __loomPW: StubInjectedScript,
    WeakMap, WeakRef, Map, Set, Math, Object, Array, Number, String, Error, RegExp, Date, JSON, Promise,
    setTimeout, clearTimeout,
  });
  sandbox.globalThis = sandbox;
  vm.runInContext(agentSource, sandbox, { filename: 'loom-agent.js' });

  const agent = sandbox.__loomAgent;
  assert.ok(agent);

  // 1. frameBox finds the nested-shadow cross-origin iframe (never fails with frame_reloaded!).
  const box = agent.frameBox([], 0);
  assert.deepEqual({ ...box.content }, { x: 10, y: 20, width: 200, height: 100 });

  // 2. localFrames discovers the nested-shadow local iframe.
  const locals = agent.localFrames({ remote: ['0'] });
  assert.equal(locals.length, 1);
  assert.equal(locals[0].url, 'https://example.com/local-shadow');

  // 3. frameFocused verifies the full shadow host activeElement chain!
  assert.equal(agent.frameFocused([], 0), false);
  innerShadow.activeElement = remoteIframe;
  assert.equal(agent.frameFocused([], 0), false, 'outer shadow host not active yet');
  outerShadow.activeElement = innerHost;
  assert.equal(agent.frameFocused([], 0), false, 'document activeElement not outerHost yet');
  doc.activeElement = outerHost;
  assert.equal(agent.frameFocused([], 0), true, 'full shadow host activeElement chain focused');

  // Breaking any host link returns false.
  outerShadow.activeElement = null;
  assert.equal(agent.frameFocused([], 0), false);

  // 4. focusedIn walks nested shadow hosts enclosing a local iframe too!
  const localBody = new Node('body', localDoc);
  const localInput = new Node('input', localDoc);
  localDoc.body = localBody;
  localBody.append(localInput);
  // Issue a ref for localInput via find() using the local frame key.
  StubInjectedScript.prototype.parseSelector = (s) => s;
  StubInjectedScript.prototype.querySelectorAll = () => [localInput];
  StubInjectedScript.prototype.elementState = () => ({ matches: true });
  const found = await agent.find({ role: 'textbox' }, { key: locals[0].key, prefix: 'f2' });
  assert.equal(found.matches.length, 1);
  const ref = found.matches[0].ref;
  localDoc.activeElement = localInput;
  innerShadow.activeElement = localIframe;
  outerShadow.activeElement = innerHost;
  doc.activeElement = outerHost;
  assert.equal(agent.focus(ref), true, 'focusedIn returns true when local iframe shadow host chain is focused');
  doc.activeElement = body;
  assert.equal(agent.focus(ref), false, 'focusedIn returns false when document activeElement is not outer shadow host');
});
