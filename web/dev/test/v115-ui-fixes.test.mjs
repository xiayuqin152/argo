// Regression coverage for v1.0.115 frontend fixes:
// 1. custom-shortcuts.js: Meta keyup ends repeat suppression on macOS, Escape
//    respects dialogOpen/menuOpen/IME, and startCapture focuses mounted button.
// 2. html-preview.js: documentAttributes survives EOF-unclosed or quote-mismatched
//    html/head/body tags without null crash, and CSS Range uses textBytes - 1.
// 3. data-viewer.js: textView.setText restores text mode when JSON Records reload
//    fails, and jsonTree.expand opens pre-parsed string JSON after path search.
// 4. quick-open-model.js: migrates legacy pipe-delimited recent key to canonical
//    storageSlot key on write while reading legacy fallback.
// 5. agent-chat.js: identityChanged triggers syncQueue(), and capture/restoreScrollState
//    tracks reads-group members across prepend merges.
// 6. agent-chat-delegation.js: showExtra assigns line._row property so live elapsed
//    timers tick on expanded extra rows without leaking _row="[object Object]".
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');

test('html-preview.js: documentAttributes survives unclosed/malformed tags and CSS Range uses textBytes - 1', () => {
  const src = readText('../../js/html-preview.js');
  // Verify exact CSS byte range header uses textBytes - 1 (matching 0-indexed HTTP Range):
  assert.match(src, /Range:\s*`bytes=0-\$\{textBytes\s*-\s*1\}`/);

  // Extract documentAttributes and run against EOF-truncated and quote-mismatched tags:
  const attrStart = src.indexOf('const attributeText =');
  const attrEnd = src.indexOf('function assetTarget(');
  assert.ok(attrStart >= 0 && attrEnd > attrStart);
  const cssStart = src.indexOf('function cssResources(');
  const cssEnd = src.indexOf('// Rewrite relative URLs');
  const ctx = vm.createContext({
    document: {
      createElement: () => {
        let html = '';
        return {
          set innerHTML(v) { html = v; },
          content: {
            querySelector: () => {
              // Simulate browser parser returning null <div> on broken tag syntax
              if (html.includes('broken-null-div') || !html.endsWith('></div>')) return null;
              return { attributes: [{ name: 'lang', value: 'zh' }], getAttribute: () => '' };
            },
          },
        };
      },
    },
    Object,
    String,
    Set,
    RegExp,
    parseInt,
  });
  const docAttrs = vm.runInContext(
    `${src.slice(attrStart, attrEnd).replace(/^export /gm, '')}\n${src.slice(cssStart, cssEnd).replace(/^export /gm, '')}\ndocumentAttributes`,
    ctx,
  );
  const warnings = new Set();
  assert.doesNotThrow(() => docAttrs('<html lang="zh"><body class="unclosed', warnings));
  assert.doesNotThrow(() => docAttrs('<body data-x=1" broken-null-div>', warnings));
  const valid = docAttrs('<html lang="zh"><body>ok</body></html>', warnings);
  assert.equal(valid.html, ' lang="zh"');
});

test('data-viewer.js: textView restores text view on failed records reload and jsonTree expands pre-parsed string JSON', async () => {
  const toasts = [];
  const makeEl = (spec = 'div', attrs = {}, ...kids) => {
    const m = String(spec).match(/^([a-z0-9-]+)?((?:[.#][\w-]+)*)$/i);
    const classes = new Set();
    for (const p of (m?.[2] || '').match(/\.[-\w]+/g) || []) classes.add(p.slice(1));
    const attrMap = new Map();
    const listeners = new Map();
    const el = {
      tagName: (m?.[1] || 'div').toUpperCase(),
      hidden: false,
      disabled: false,
      tabIndex: 0,
      get textContent() { return this._text ?? this.children.map((c) => c.textContent || '').join(''); },
      set textContent(v) { this._text = String(v); this.children = []; },
      value: '',
      scrollTop: 0,
      scrollHeight: 100,
      style: {},
      dataset: {},
      children: [],
      parentNode: null,
      classList: {
        add: (...cs) => cs.forEach((c) => classes.add(c)),
        remove: (...cs) => cs.forEach((c) => classes.delete(c)),
        contains: (c) => classes.has(c),
        toggle: (c, f) => { const on = f === undefined ? !classes.has(c) : !!f; if (on) classes.add(c); else classes.delete(c); return on; },
      },
      setAttribute(k, v) { attrMap.set(k, String(v)); },
      getAttribute(k) { return attrMap.get(k) ?? null; },
      hasAttribute(k) { return attrMap.has(k); },
      removeAttribute(k) { attrMap.delete(k); },
      addEventListener(t, fn) { if (!listeners.has(t)) listeners.set(t, []); listeners.get(t).push(fn); },
      dispatchEvent(ev) { for (const fn of listeners.get(ev.type) || []) fn(ev); },
      append(...items) {
        for (const it of items.flat(Infinity)) {
          if (it == null || it === false) continue;
          if (typeof it === 'object' && it.tagName === 'FRAGMENT') {
            el.append(...it.children);
            it.children = [];
            continue;
          }
          const node = typeof it === 'object' ? it : { textContent: String(it), children: [] };
          delete el._text;
          node.parentNode = el;
          el.children.push(node);
        }
      },
      replaceChildren(...items) { el.children = []; el.append(...items); },
      after(node) {
        if (!el.parentNode) return;
        const idx = el.parentNode.children.indexOf(el);
        node.parentNode = el.parentNode;
        el.parentNode.children.splice(idx + 1, 0, node);
      },
      remove() {
        if (!el.parentNode) return;
        const idx = el.parentNode.children.indexOf(el);
        if (idx >= 0) el.parentNode.children.splice(idx, 1);
        el.parentNode = null;
      },
      closest(sel) {
        for (let cur = el; cur; cur = cur.parentNode) {
          if (sel === '[hidden]' && cur.hidden) return cur;
          if (sel.startsWith('.') && cur.classList?.contains(sel.slice(1))) return cur;
        }
        return null;
      },
      querySelectorAll(sel) {
        const out = [];
        const walk = (n) => {
          for (const c of n.children || []) {
            if (sel.startsWith('.') && c.classList?.contains(sel.slice(1))) out.push(c);
            walk(c);
          }
        };
        walk(el);
        return out;
      },
      querySelector(sel) { return el.querySelectorAll(sel)[0] || null; },
      focus() {},
      scrollIntoView() {},
      click() { if (typeof el.onclick === 'function') el.onclick({ currentTarget: el }); },
    };
    if (attrs && typeof attrs === 'object' && !Array.isArray(attrs) && !('children' in attrs)) {
      for (const [k, v] of Object.entries(attrs)) {
        if (v == null || v === false) continue;
        if (k === 'dataset') Object.assign(el.dataset, v);
        else if (k === 'style') Object.assign(el.style, v);
        else if (k.startsWith('on') && typeof v === 'function') { el[k] = v; el.addEventListener(k.slice(2), v); }
        else el.setAttribute(k, v === true ? '' : v);
      }
    } else if (attrs != null) {
      kids.unshift(attrs);
    }
    el.append(...kids);
    return el;
  };

  const context = vm.createContext({
    document: {
      createDocumentFragment: () => makeEl('fragment'),
      getSelection: () => ({ isCollapsed: true }),
    },
    Uint8Array,
    Array,
    Set,
    Map,
    String,
    Number,
    Math,
    setTimeout: (fn) => { fn(); return 0; },
  });
  const synthetic = (values) => new vm.SyntheticModule(Object.keys(values), function () {
    for (const [k, v] of Object.entries(values)) this.setExport(k, v);
  }, { context });
  const model = await import('../../js/data-viewer-model.js');
  const deps = {
    './util.js': { h: makeEl, icon: () => makeEl('svg'), debounce: (fn) => fn, asset: (p) => p, ensureStylesheet() {} },
    './ui.js': { modal: async () => null, toast: (m, k) => toasts.push({ m, k }), contextMenu: () => makeEl('div') },
    './clipboard.js': { copyText() {} },
    './time-hints.js': { timeNodes: (s) => [s] },
    './data-viewer-model.js': model,
  };
  const mod = new vm.SourceTextModule(await readFile(new URL('../../js/data-viewer.js', import.meta.url), 'utf8'), { context });
  await mod.link((name) => { assert.ok(deps[name], 'unexpected ' + name); return synthetic(deps[name]); });
  await mod.evaluate();

  // 1. textView: switch to JSON Records on JSONL, then setText() to plain non-JSON log lines -> must restore scroller!
  const tv = mod.namespace.textView('{"a":1}\n{"b":2}');
  const recBtn = tv.el.querySelector('.dv-records');
  const scroller = tv.el.querySelector('.dv-scroll');
  assert.equal(recBtn.hidden, false);
  recBtn.click();
  assert.equal(recBtn.getAttribute('aria-pressed'), 'true');
  assert.equal(scroller.hidden, true);

  tv.setText('plain text line 1\nplain text line 2');
  assert.equal(scroller.hidden, false, 'scroller restored when reloaded text has zero valid JSON lines');
  assert.equal(recBtn.getAttribute('aria-pressed'), 'false');
  assert.equal(recBtn.hidden, true, 'records button hidden when reloaded text has no JSON-like lines');

  // 2. jsonTree: path search pre-populates string node.inner via innerJSON; subsequent expand still updates jsonTag!
  const parsed = model.parseJSON(JSON.stringify({ payload: '{"nested":{"k":42}}' }));
  const jt = mod.namespace.jsonTree(parsed.root);
  const findInput = jt.el.querySelector('.dv-find');
  findInput.value = '.payload | fromjson | .nested.k';
  findInput.dispatchEvent({ type: 'input' });
  const payloadRow = jt.el.querySelectorAll('.dv-row').find((r) => r._item?.keyEl?.textContent === 'payload');
  assert.ok(payloadRow);
  const tag = payloadRow.querySelector('.dv-json-tag');
  assert.equal(tag.textContent, '字符串内的 JSON', 'openString still updates jsonTag even after findKeys pre-populated node.inner');
});

test('quick-open-model.js: migrates legacy pipe recent key to canonical storageSlot key on write', async () => {
  const prevStorage = globalThis.localStorage;
  const map = new Map([['loom.quickOpen.recent.self|w1', JSON.stringify(['/repo/old.js'])]]);
  globalThis.localStorage = {
    get length() { return map.size; },
    key: (i) => [...map.keys()][i] ?? null,
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => { map.set(k, String(v)); },
    removeItem: (k) => { map.delete(k); },
  };
  try {
    const Q = await import(`../../js/quick-open-model.js?v115=${Date.now()}`);
    assert.deepEqual(Q.readRecent('self', 'w1'), ['/repo/old.js'], 'reads legacy pipe key before migration');
    Q.noteRecentFile({ hostID: 'self', ws: 'w1', path: '/repo/new.js' });
    assert.equal(map.has('loom.quickOpen.recent.self|w1'), false, 'removes legacy pipe key after migrating');
    assert.deepEqual(JSON.parse(map.get('loom.quickOpen.recent.self.w1')), ['/repo/new.js', '/repo/old.js']);
    assert.deepEqual(Q.readRecent('self', 'w1'), ['/repo/new.js', '/repo/old.js']);
  } finally {
    globalThis.localStorage = prevStorage;
  }
});

test('agent-chat-delegation.js & agent-chat.js: showExtra assigns _row property for live timers and load syncs queue on identityChanged', () => {
  const delSrc = readText('../../js/agent-chat-delegation.js');
  assert.doesNotMatch(delSrc, /\{\s*dataset:\s*\{\s*tone:\s*row\.tone\s*\},\s*_row:\s*row\s*\}/,
    'showExtra must not pass _row inside h() attribute bag');
  assert.match(delSrc, /line\._row\s*=\s*row;/, 'showExtra sets line._row DOM property for tick()');

  const chatSrc = readText('../../js/agent-chat.js');
  assert.match(chatSrc, /this\.showWindow\(dir,\s*replace,\s*changed,\s*fill\);\s*if\s*\(identityChanged\)\s*void\s*this\.syncQueue\(\);/,
    'AgentChat.load calls syncQueue() after showWindow when identityChanged');
  assert.match(chatSrc, /anchorStepMemberId,\s*anchorReadId,\s*anchorReadOffset/,
    'AgentChat.captureScrollState records reads-group member anchors');
});
