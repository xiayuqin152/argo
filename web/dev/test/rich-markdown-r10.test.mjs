import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { richSchema, safeDestination } from '../../js/rich-markdown-model.js';

const source = fs.readFileSync(new URL('../../js/rich-markdown.js', import.meta.url), 'utf8');

test('BUG-02: destroyed RichMarkdownEditor ignores late promptDialog confirmations, timers, and dispatches without throwing', async () => {
  const pendingPrompts = [];
  const dispatched = [];
  const changes = [];
  let focusCalls = 0;

  const classStart = source.indexOf('export class RichMarkdownEditor {');
  assert.ok(classStart >= 0);
  const classSrc = source.slice(classStart).replace('export class ', 'class ');

  const ctx = vm.createContext({
    schema: richSchema,
    safeDestination,
    promptDialog: () => new Promise((resolve) => pendingPrompts.push(resolve)),
    toast() {},
    setTimeout,
    clearTimeout,
    document: { removeEventListener() {}, getElementById: () => null },
    TextSelection: { near: (x) => x },
    h: () => ({ append() {}, remove() {}, querySelectorAll: () => [], style: {} }),
  });
  const RichMarkdownEditor = vm.runInContext(`(${classSrc})`, ctx);

  // Create a lightweight instance with a ProseMirror-like view that throws after destroy()
  // (matching vendored EditorView.updateStateInner reading this.docView.matchesNode on null docView).
  const editor = Object.create(RichMarkdownEditor.prototype);
  editor.destroyed = false;
  editor.slashTimer = 0;
  editor.menu = null;
  editor.slash = null;
  editor.onChange = (t) => changes.push(t);
  editor.outside = () => {};
  editor.themeObserver = { disconnect() {} };
  editor.view = {
    isDestroyed: false,
    docView: { matchesNode: () => true },
    state: {
      selection: { from: 1, to: 1, $from: { depth: 1, pos: 1, start: () => 1, end: () => 2, parent: { type: richSchema.nodes.paragraph, textContent: '/code', content: { size: 5 } }, before: () => 0, after: () => 7 } },
      tr: {
        replaceSelectionWith() { return this; },
        addMark() { return this; },
        scrollIntoView() { return this; },
      },
    },
    dispatch(tr) {
      dispatched.push(tr);
      if (!this.docView) throw new TypeError("Cannot read properties of null (reading 'matchesNode')");
    },
    updateState() {
      if (!this.docView) throw new TypeError("Cannot read properties of null (reading 'matchesNode')");
    },
    focus() { focusCalls++; },
    destroy() { this.isDestroyed = true; this.docView = null; },
  };

  // Start all 4 async promptDialog toolbar commands while the editor is alive.
  const pCode = editor.codeBlock();
  const pMath = editor.inlineMath();
  const pImg = editor.image();
  const pLink = editor.link();
  assert.equal(pendingPrompts.length, 4);

  // Schedule a slashTimer before destroy as well.
  let slashRan = false;
  editor.slashTimer = setTimeout(() => { slashRan = true; }, 10);

  // Destroy the editor (e.g., disk reload or mode switch) while all 4 prompts are open.
  editor.destroy();
  assert.equal(editor.destroyed, true);
  assert.equal(editor.view.isDestroyed, true);

  // Confirm all 4 prompts after destroy: must NOT throw TypeError or dispatch onto dead view.
  pendingPrompts[0]('js');
  pendingPrompts[1]('x^2');
  pendingPrompts[2]('images/a.png');
  pendingPrompts[3]('https://example.com');
  await Promise.all([pCode, pMath, pImg, pLink]);

  assert.equal(dispatched.length, 0, 'no dispatch after destroy');
  assert.equal(changes.length, 0, 'no onChange after destroy');
  assert.equal(focusCalls, 0, 'no focus after destroy');

  // Direct slashMenu(), highlight(), focus() after destroy are safe no-ops.
  editor.slashMenu();
  editor.highlight('foo');
  editor.focus();
  assert.equal(focusCalls, 0);

  await new Promise((r) => setTimeout(r, 25));
  assert.equal(slashRan, false, 'destroy() cancels pending slashTimer');
});

test('F06: shared loadMermaidLibrary awaits ensureMediaKey before creating script, cleans failed script, and retries after error', async () => {
  assert.match(source, /import \{ mediaURL, retryImageWithMediaKey \} from '\.\/page-key\.js'/);
  assert.match(source, /import \{ renderMermaidSVG, mountNamespacedMermaidSVG \} from '\.\/chat-mermaid\.js'/);
  const mermaidSrc = fs.readFileSync(new URL('../../js/chat-mermaid.js', import.meta.url), 'utf8');
  const fnStart = mermaidSrc.indexOf('let mermaidLoadPromise = null;');
  const fnEnd = mermaidSrc.indexOf('let zoomModalSeq =', fnStart);
  assert.ok(fnStart >= 0 && fnEnd > fnStart);
  const snippet = mermaidSrc.slice(fnStart, fnEnd).replace('export function loadMermaidLibrary()', 'function loadMermaidLibrary()');

  let currentMedia = '';
  let ensureCalls = 0;
  const scripts = [];
  const head = {
    children: [],
    append(el) { this.children.push(el); scripts.push(el); },
  };
  const ctx = vm.createContext({
    document: { head },
    clientFor: () => ({ path: (p) => p }),
    pageHostID: () => 'self',
    ensureMediaKey: async () => {
      ensureCalls++;
      if (ensureCalls === 1) return false;
      currentMedia = 'aa'.repeat(32);
      return true;
    },
    mediaURL: (u) => currentMedia ? `${u}?mk=${currentMedia}` : u,
    h: (tag, attrs = {}) => ({
      tag,
      ...attrs,
      removed: false,
      remove() {
        this.removed = true;
        const i = head.children.indexOf(this);
        if (i >= 0) head.children.splice(i, 1);
      },
    }),
  });
  const mermaidLibrary = vm.runInContext(`${snippet}\nloadMermaidLibrary;`, ctx);

  // First attempt: ensureMediaKey resolves false -> script loads without ?mk= -> onerror removes script and clears mermaidLoadPromise.
  const first = mermaidLibrary();
  await new Promise((r) => setImmediate(r));
  assert.equal(ensureCalls, 1);
  assert.equal(scripts.length, 1);
  assert.equal(scripts[0].src, '/api/files/mermaid.js');
  scripts[0].onerror();
  await assert.rejects(first, /Mermaid 组件加载失败/);
  assert.equal(scripts[0].removed, true, 'failed script element removed from head');

  // Second attempt: mermaidLoadPromise was cleared on rejection -> retries ensureMediaKey(), gets ?mk=, and resolves globalThis.mermaid.
  const second = mermaidLibrary();
  await new Promise((r) => setImmediate(r));
  assert.equal(ensureCalls, 2);
  assert.equal(scripts.length, 2);
  assert.equal(scripts[1].src, `/api/files/mermaid.js?mk=${'aa'.repeat(32)}`);
  const fakeMermaid = { initialize() {}, render: async () => ({ svg: '<svg/>' }) };
  ctx.mermaid = fakeMermaid;
  scripts[1].onload();
  assert.equal(await second, fakeMermaid);

  // Subsequent call reuses resolved promise without creating another script.
  assert.equal(await mermaidLibrary(), fakeMermaid);
  assert.equal(scripts.length, 2);
});

test('v120: RichMarkdownEditor avoids synchronous view.focus() on async prompt commands and ignores IME keys in menuKey', () => {
  const classStart = source.indexOf('export class RichMarkdownEditor {');
  const classSrc = source.slice(classStart).replace('export class ', 'class ');
  const ctx = vm.createContext({
    schema: richSchema,
    safeDestination,
    promptDialog: () => new Promise(() => {}),
    toast() {},
    setTimeout,
    clearTimeout,
    document: { removeEventListener() {}, getElementById: () => null, body: { append() {} } },
    TextSelection: { near: (x) => x },
    h: () => ({ append() {}, remove() {}, querySelectorAll: () => [], style: {} }),
  });
  const RichMarkdownEditor = vm.runInContext(`(${classSrc})`, ctx);
  const editor = Object.create(RichMarkdownEditor.prototype);
  editor.destroyed = false;
  let focusCalls = 0;
  editor.view = {
    isDestroyed: false,
    focus() { focusCalls++; },
    dispatch() {},
    state: { tr: { delete() { return this; } }, selection: { from: 0, to: 0 } },
  };

  // 1. pickMenu on async command (returns Promise) must NOT steal focus synchronously:
  editor.menu = { remove() {} };
  editor.slash = null;
  editor.menuIndex = 0;
  editor.menuCommands = [{ label: '链接', run: () => editor.link() }];
  editor.pickMenu();
  assert.equal(focusCalls, 0, 'async prompt command does not steal focus onto ProseMirror while promptDialog is open');

  // Synchronous command DOES focus ProseMirror:
  editor.menu = { remove() {} };
  editor.menuCommands = [{ label: '加粗', run: () => true }];
  editor.pickMenu();
  assert.equal(focusCalls, 1, 'synchronous command focuses ProseMirror');

  // 2. menuKey ignores IME composition events:
  editor.menu = { remove() {} };
  editor.menuIndex = 0;
  editor.menuCommands = [{ label: '正文', run: () => { throw new Error('must not run during IME'); } }];
  assert.equal(editor.menuKey({ key: 'Enter', isComposing: true, preventDefault() { throw new Error('no preventDefault'); } }), false);
  assert.equal(editor.menuKey({ key: 'Escape', keyCode: 229, preventDefault() { throw new Error('no preventDefault'); } }), false);
});

