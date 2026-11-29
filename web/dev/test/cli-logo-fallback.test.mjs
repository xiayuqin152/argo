import test from 'node:test';
import assert from 'node:assert/strict';
import { getEventListeners } from 'node:events';
import { cliLogo } from '../../js/util.js';

// 真实 cliLogo() 直接运行于 EventTarget 节点：无需浏览器或扩展共享 DOM
// 测试装置，即可观察原生 once 监听语义。
class Element extends EventTarget {
  constructor(tag, text = null) {
    super();
    this.tagName = tag.toUpperCase();
    this.nodeType = tag === '#document' ? 9 : text === null ? 1 : 3;
    this.textContent = text;
    this.childNodes = [];
    this.parentNode = null;
    this.attrs = new Map();
    this.dataset = {};
    this.replaceCalls = 0;
    this.classList = { add: (...names) => { this.className = [...new Set([...this.className.split(/\s+/).filter(Boolean), ...names])].join(' '); } };
  }
  get className() { return this.getAttribute('class') || ''; }
  set className(value) { this.setAttribute('class', value); }
  get isConnected() { for (let node = this; node; node = node.parentNode) if (node.nodeType === 9) return true; return false; }
  setAttribute(name, value) { this.attrs.set(name, String(value)); }
  getAttribute(name) { return this.attrs.has(name) ? this.attrs.get(name) : null; }
  append(...nodes) {
    for (const value of nodes) {
      const node = value instanceof Element ? value : document.createTextNode(String(value));
      if (node.parentNode) node.remove();
      this.childNodes.push(node);
      node.parentNode = this;
    }
  }
  remove() {
    if (!this.parentNode) return;
    const at = this.parentNode.childNodes.indexOf(this);
    if (at >= 0) this.parentNode.childNodes.splice(at, 1);
    this.parentNode = null;
  }
  replaceWith(...nodes) {
    this.replaceCalls++;
    const parent = this.parentNode;
    if (!parent) return;
    const at = parent.childNodes.indexOf(this);
    this.remove();
    const tail = parent.childNodes.splice(at);
    parent.append(...nodes, ...tail);
  }
}

function fixture(t) {
  const previous = { document: globalThis.document, Node: globalThis.Node };
  const document = new Element('#document');
  document.createElement = tag => new Element(tag);
  document.createElementNS = (_namespace, tag) => new Element(tag);
  document.createTextNode = text => new Element('#text', String(text));
  document.querySelector = () => null;
  document.body = new Element('body');
  document.append(document.body);
  globalThis.document = document;
  globalThis.Node = Element;
  t.after(() => {
    if (previous.document === undefined) delete globalThis.document; else globalThis.document = previous.document;
    if (previous.Node === undefined) delete globalThis.Node; else globalThis.Node = previous.Node;
  });
  return document;
}

function imageCase(document, name) {
  const host = new Element('div');
  document.body.append(host);
  const image = cliLogo(name);
  host.append(image);
  assert.equal(image.tagName, 'IMG');
  assert.equal(image.getAttribute('class'), 'logo');
  assert.equal(image.getAttribute('aria-hidden'), 'true');
  assert.equal(image.isConnected, true);
  assert.equal(getEventListeners(image, 'error').length, 1);
  return { host, image };
}

test('Gemini/Kiro 图片 error 后仅替换一次为 terminal SVG', (t) => {
  const document = fixture(t);
  for (const name of ['Gemini CLI', 'Kiro CLI']) {
    const { host, image } = imageCase(document, name);
    image.complete = true;
    image.naturalWidth = 0;
    image.dispatchEvent(new Event('error'));
    const fallback = host.childNodes[0];
    assert.equal(host.childNodes.length, 1, name);
    assert.equal(fallback.tagName, 'SVG', name);
    assert.equal(fallback.getAttribute('viewBox'), '0 0 24 24', name);
    assert.equal(fallback.getAttribute('class'), 'i logo', name);
    assert.equal(fallback.getAttribute('aria-hidden'), 'true', name);
    assert.equal(fallback.isConnected, true, name);
    assert.match(fallback.innerHTML, /<rect/, name);
    assert.equal(image.replaceCalls, 1, name);
    assert.equal(getEventListeners(image, 'error').length, 0, name);
    assert.equal(getEventListeners(fallback, 'error').length, 0, name);

    image.dispatchEvent(new Event('error'));
    assert.equal(image.replaceCalls, 1, name);
    assert.strictEqual(host.childNodes[0], fallback, name);
    host.remove();
  }
});

test('正常 load 的图片保持原节点', (t) => {
  const document = fixture(t);
  const { host, image } = imageCase(document, 'Gemini CLI');
  image.complete = true;
  image.naturalWidth = 24;
  image.dispatchEvent(new Event('load'));
  assert.strictEqual(host.childNodes[0], image);
  assert.equal(host.childNodes.length, 1);
  assert.equal(image.replaceCalls, 0);
});

test('视图销毁后的迟到 error 不留下已连接图标或监听器', (t) => {
  const document = fixture(t);
  const { host, image } = imageCase(document, 'Kiro CLI');
  host.remove();
  assert.equal(image.isConnected, false);
  image.dispatchEvent(new Event('error'));
  assert.equal(document.body.childNodes.length, 0);
  assert.equal(host.childNodes[0].isConnected, false);
  assert.equal(image.replaceCalls, 1);
  assert.equal(getEventListeners(image, 'error').length, 0);
  image.dispatchEvent(new Event('error'));
  assert.equal(image.replaceCalls, 1);
  assert.equal(document.body.childNodes.length, 0);
});
