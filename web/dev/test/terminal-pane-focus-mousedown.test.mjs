// UX-23: TerminalPane mousedown handler does not steal focus from terminal search,
// pane overlays, or interactive controls, while clicks in xterm host or blank header still focus.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { createDOM } from './support/overlay-dom.mjs';

const read = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const termSource = read('terminals.js');
const srchSource = read('termsrch.js');

function makeH(document) {
  return function h(spec, ...args) {
    const [tag, ...classes] = spec.split('.');
    const el = document.createElement(tag);
    if (classes.length) el.className = classes.join(' ');
    for (const arg of args) {
      if (arg === null || arg === undefined || arg === false) continue;
      if (typeof arg === 'string') el.append(arg);
      else if (arg?.nodeType) el.append(arg);
      else if (typeof arg === 'object') {
        for (const [k, v] of Object.entries(arg)) {
          if (v === undefined || v === null) continue;
          if (k === 'hidden') el.hidden = !!v;
          else if (k === 'style') Object.assign(el.style, v);
          else if (k === 'dataset') Object.assign(el.dataset, v);
          else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
          else el.setAttribute(k, String(v));
        }
      }
    }
    return el;
  };
}

function mousedownFixture() {
  const dom = createDOM();
  Object.defineProperties(dom.Node.prototype, {
    firstChild: { get() { return this.childNodes[0] || null; } },
    lastChild: { get() { return this.childNodes[this.childNodes.length - 1] || null; } },
    parentElement: { get() { return this.parentNode?.nodeType === 1 ? this.parentNode : null; } },
  });
  const h = makeH(dom.document);
  // Extract static FOCUS_EXEMPT and the exact el mousedown listener from TerminalPane.
  const exemptMatch = termSource.match(/static FOCUS_EXEMPT = ([^;]+);/);
  assert.ok(exemptMatch, 'TerminalPane must define static FOCUS_EXEMPT');
  const listenerStart = termSource.indexOf("    this.el.addEventListener('mousedown', (e) => {");
  const listenerEnd = termSource.indexOf('    // The capture route is the single action route', listenerStart);
  assert.ok(listenerStart >= 0 && listenerEnd > listenerStart);
  const listenerCode = termSource.slice(listenerStart, listenerEnd);

  let focusScheduled = 0;
  let seenMarked = 0;
  const paneEl = h('div.pane.pane-term');
  const head = h('div.pane-head');
  const nameEl = h('span.nm', 'zsh');
  const dirEl = h('span.dir', '/repo');
  const roleBtn = h('span.pane-tag', { role: 'button', tabindex: '0' }, '未托管');
  head.append(nameEl, dirEl, roleBtn);
  const host = h('div.xterm-host', h('div.xterm-screen'));
  const chat = h('section.agent-chat', h('div.chat-msg', 'hello'));
  const search = h('div.term-search', { onmousedown: (e) => e.stopPropagation() }, h('input.ts-input'));
  const hints = h('div.term-hints', h('span.hint-item', 'a'));
  const composer = h('div.dq-composer', h('textarea'));
  const rail = h('div.agent-rail', h('div.rail-item', 'r'));
  const prev = h('div.pane-prev', h('div.prev-body', 'p'));
  const banner = h('div.pane-banner', h('span', 'exited'));
  const editable = h('div', { contenteditable: 'true' }, 'edit');
  const link = h('a', { href: '#x' }, 'link');
  const select = h('select');
  paneEl.append(head, host, chat, search, hints, composer, rail, prev, banner, editable, link, select);
  dom.document.body.append(paneEl);

  const TerminalPane = { FOCUS_EXEMPT: vm.runInNewContext(exemptMatch[1]) };
  const pane = {
    el: paneEl,
    focus() { focusScheduled++; },
    markSeen() { seenMarked++; },
  };
  const fn = vm.runInNewContext(`(function() { ${listenerCode} })`, {
    TerminalPane,
    focusNextFrame: (cb, opts) => { if (!opts?.valid || opts.valid()) cb(); },
  });
  fn.call(pane);

  return {
    dom, paneEl, head, nameEl, dirEl, roleBtn, host, chat, search, hints, composer, rail, prev, banner, editable, link, select,
    counts: () => ({ focusScheduled, seenMarked }),
    reset() { focusScheduled = 0; seenMarked = 0; },
  };
}

test('UX-23: mousedown on term-search, overlays, and interactive controls never steals focus', () => {
  const f = mousedownFixture();
  const exemptTargets = [
    ['.term-search input', f.search.querySelector('input')],
    ['.term-search container', f.search],
    ['.term-hints child', f.hints.firstChild],
    ['.dq-composer textarea', f.composer.querySelector('textarea')],
    ['.agent-rail child', f.rail.firstChild],
    ['.pane-prev child', f.prev.firstChild],
    ['.pane-banner child', f.banner.firstChild],
    ['[role="button"] span', f.roleBtn],
    ['[contenteditable]', f.editable],
    ['a[href]', f.link],
    ['select', f.select],
    ['text node inside role=button', f.roleBtn.firstChild],
    ['text node inside .pane-banner', f.banner.firstChild.firstChild],
  ];
  for (const [label, target] of exemptTargets) {
    f.reset();
    f.dom.dispatch(target, 'mousedown', { bubbles: true, button: 0 });
    assert.equal(f.counts().focusScheduled, 0, `${label} must not trigger terminal focus`);
  }
});

test('UX-23: mousedown on .agent-chat calls markSeen without focusing xterm', () => {
  const f = mousedownFixture();
  f.dom.dispatch(f.chat.firstChild, 'mousedown', { bubbles: true, button: 0 });
  assert.deepEqual(f.counts(), { focusScheduled: 0, seenMarked: 1 });
});

test('UX-23: mousedown on xterm host or blank pane header still focuses the terminal pane', () => {
  const f = mousedownFixture();
  for (const [label, target] of [
    ['xterm screen', f.host.firstChild],
    ['xterm host', f.host],
    ['blank pane-head', f.head],
    ['pane-head nameEl', f.nameEl],
    ['pane-head dirEl', f.dirEl],
  ]) {
    f.reset();
    f.dom.dispatch(target, 'mousedown', { bubbles: true, button: 0 });
    assert.equal(f.counts().focusScheduled, 1, `${label} must schedule terminal focus`);
  }
});

test('UX-23: termsrch.js div.term-search stops bubble-phase mousedown while preserving capture-phase listeners', () => {
  assert.match(srchSource, /h\('div\.term-search',\s*\{[^}]*onmousedown:\s*\(e\)\s*=>\s*e\.stopPropagation\(\)/);
  const f = mousedownFixture();
  let captureSeen = 0;
  let bubbleSeen = 0;
  f.paneEl.addEventListener('mousedown', () => { captureSeen++; }, true);
  f.paneEl.addEventListener('mousedown', () => { bubbleSeen++; }, false);
  f.dom.dispatch(f.search.querySelector('input'), 'mousedown', { bubbles: true, button: 0 });
  assert.equal(captureSeen, 1, 'capture-phase listeners still observe clicks inside .term-search');
  assert.equal(bubbleSeen, 0, 'bubble-phase propagation stops at div.term-search');
});
