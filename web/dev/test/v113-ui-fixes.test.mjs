// Regression coverage for v1.0.113 frontend fixes:
// 1. rich-markdown.js & file-group.js: toolbar table menu dismisses on editor
//    click or transaction, closeMenu cancels pending slashTimer, and FileGroup
//    show()/deactivate() closes richEditor menus across tab/document switches.
// 2. file-markdown.js: renderFileMarkdown wires retryImageWithMediaKey on images.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import { readFile } from 'node:fs/promises';
import vm from 'node:vm';

const readText = (rel) => fs.readFileSync(new URL(rel, import.meta.url), 'utf8');

test('file-markdown.js: renderFileMarkdown attaches retryImageWithMediaKey on rendered images', async () => {
  const retried = [];
  const makeEl = (spec, attrs = {}, ...kids) => ({
    spec,
    attrs,
    children: kids.flat().filter(Boolean),
    appendChild(n) { this.children.push(n); },
    append(...n) { this.children.push(...n); },
  });
  const context = vm.createContext({
    document: {
      createElement: (t) => makeEl(t),
      createTextNode: (t) => ({ text: t }),
    },
    Map,
    Math,
    String,
  });
  const synthetic = (values) => new vm.SyntheticModule(Object.keys(values), function () {
    for (const [k, v] of Object.entries(values)) this.setExport(k, v);
  }, { context });
  const deps = {
    './util.js': { h: makeEl, icon: () => makeEl('svg') },
    './clipboard.js': { copyText() {} },
    './markdown-model.js': await import('../../js/markdown-model.js'),
    './highlight-model.js': await import('../../js/highlight-model.js'),
    './table-model.js': await import('../../js/table-model.js'),
    './chat-code-model.js': await import('../../js/chat-code-model.js'),
    './chat-mermaid.js': {
      renderChatMermaidBlock: (t) => makeEl('div', {}, t),
      openCodeZoomModal: () => {},
    },
    './chat-math.js': {
      renderMathBlockNode: (t) => makeEl('div', {}, t),
      renderMathInlineNode: (t) => makeEl('span', {}, t),
      tryRenderFencedMathBlock: () => null,
    },
    './page-key.js': {
      mediaURL: (u) => `${u}&mk=initial`,
      retryImageWithMediaKey: (img, rawSrc) => retried.push({ img, rawSrc }),
    },
  };
  const mod = new vm.SourceTextModule(await readFile(new URL('../../js/file-markdown.js', import.meta.url), 'utf8'), { context });
  await mod.link((name) => { assert.ok(deps[name], 'unexpected ' + name); return synthetic(deps[name]); });
  await mod.evaluate();

  const nodes = mod.namespace.renderFileMarkdown('![diagram](arch.png)\n', {
    imageURL: (src) => `/api/image?ws=w1&path=${encodeURIComponent('/docs/' + src)}`,
  });
  assert.equal(nodes.length, 1);
  assert.equal(retried.length, 1);
  assert.equal(retried[0].rawSrc, '/api/image?ws=w1&path=%2Fdocs%2Farch.png');
  assert.equal(retried[0].img.attrs.src, '/api/image?ws=w1&path=%2Fdocs%2Farch.png&mk=initial');
});

test('rich-markdown.js & file-group.js: non-slash table menu closes on editor click/transaction and FileGroup deactivate/show', async () => {
  const richSrc = readText('../../js/rich-markdown.js');
  // Verify the 3 exact lifecycle invariants in rich-markdown.js:
  assert.match(richSrc, /if\s*\(this\.menu\s*&&\s*!this\.menu\.contains\(e\.target\)\s*&&\s*\(!this\.slash\s*\|\|\s*!this\.view\.dom\.contains\(e\.target\)\)\)\s*this\.closeMenu\(\)/,
    'outside click listener dismisses non-slash toolbar menu when clicking inside editor');
  assert.match(richSrc, /else if\s*\(this\.menu\s*&&\s*!this\.slash\s*&&\s*!this\.isDead\(\)\)\s*this\.closeMenu\(\)/,
    'dispatchTransaction dismisses open non-slash toolbar menu');
  assert.match(richSrc, /closeMenu\(\)\s*\{\s*clearTimeout\(this\.slashTimer\);\s*this\.slashTimer\s*=\s*0;/,
    'closeMenu cancels pending slashTimer');

  // Verify FileGroup.show() and FileGroup.deactivate() close richEditor menu alongside code.deactivate().
  const context = vm.createContext({ Map, Set, Array, clearInterval });
  const synthetic = (values) => new vm.SyntheticModule(Object.keys(values), function () {
    for (const [k, v] of Object.entries(values)) this.setExport(k, v);
  }, { context });
  const makeEl = (_spec, _attrs, ...kids) => {
    const children = kids.filter((k) => k && typeof k === 'object' && !('onclick' in k && !('children' in k)));
    return {
      hidden: false,
      textContent: '',
      title: '',
      children,
      get firstElementChild() { return this.children[0]; },
      classList: { toggle() {} },
      setAttribute() {},
      scrollIntoView() {},
      querySelector: () => null,
      append(...k) { this.children.push(...k); },
      replaceChildren(...k) { this.children = k; },
    };
  };
  const deps = {
    './util.js': { h: makeEl, basename: (p) => p, icon: () => makeEl(), bus: { emit() {} } },
    './terminals.js': { closePane() {}, savePaneLeaf() {} },
    './ui.js': { toast() {}, modal: async () => null },
  };
  const mod = new vm.SourceTextModule(await readFile(new URL('../../js/file-group.js', import.meta.url), 'utf8'), { context });
  await mod.link((name) => { assert.ok(deps[name], 'unexpected ' + name); return synthetic(deps[name]); });
  await mod.evaluate();

  let closedMenus = 0;
  let deactivatedCode = 0;
  const group = new mod.namespace.FileGroup(
    { id: 'g1', files: [{ path: '/a.md' }, { path: '/b.md' }], current: '/a.md' },
    'root:/r',
    (file) => ({
      file,
      el: makeEl(),
      edit: { dirty: false },
      code: { deactivate() { deactivatedCode++; }, refreshNavigation() {} },
      richEditor: { closeMenu() { closedMenus++; } },
      refit() {},
      checkChanged() {},
      focus() {},
      dispose() {},
    }),
  );
  group.ensureOpen();
  group.show('/b.md');
  assert.equal(closedMenus, 1, 'switching file tabs inside FileGroup closes previous richEditor menu');
  assert.equal(deactivatedCode, 1);

  group.deactivate();
  assert.equal(closedMenus, 2, 'FileGroup.deactivate() closes active richEditor menu when terminal/file tab hides');
  assert.equal(deactivatedCode, 2);
});
