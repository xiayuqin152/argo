import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { MarkdownEditModel, applySourceInput } from '../../js/markdown-edit-model.js';

const source = fs.readFileSync(new URL('../../js/file-view.js', import.meta.url), 'utf8');

function extractMethod(name, endMarker) {
  const start = source.indexOf(name);
  const end = source.indexOf(endMarker, start);
  assert.ok(start >= 0 && end > start, `missing ${name}`);
  return source.slice(start, end);
}

test('BUG-06: superseded FilePane.load() after save() does not poison markdownEtag', async () => {
  let resolveFetch;
  const fetchPromise = new Promise((r) => { resolveFetch = r; });
  const loadSrc = extractMethod('  async load(', '\n  // probe identifies');
  const ctx = vm.createContext({
    AbortController,
    URL: { revokeObjectURL() {} },
    apiFor: () => ({ markdownContent: () => fetchPromise }),
    h: () => ({}),
  });
  // Patch dynamic import to return the real model cleanly inside vm.
  const patchedLoad = loadSrc.replace(
    "const { MarkdownEditModel, applySourceInput } = await import('./markdown-edit-model.js');",
    'const { MarkdownEditModel, applySourceInput } = __model;',
  );
  ctx.__model = { MarkdownEditModel, applySourceInput };
  const { load } = vm.runInContext(`(class { ${patchedLoad} }).prototype`, ctx);

  const pane = {
    file: { hostID: 'h1', ws: 'w1', path: '/repo/doc.md' },
    markdown: true,
    readonlyMarkdown: false,
    disposed: false,
    diskGeneration: 1,
    markdownEtag: 'etag-v1',
    statusEl: { textContent: '' },
    body: { scrollTop: 0, firstChild: null, replaceChildren() {} },
    edit: new MarkdownEditModel({ text: 'v1', revision: 'r1' }),
    clearHTMLPreview() {},
    render() { this.renders = (this.renders || 0) + 1; },
    updateEditUI() { this.uiUpdates = (this.uiUpdates || 0) + 1; },
    scrollToLine() {},
  };

  const loading = load.call(pane);
  // Simulate save() clearing markdownEtag and bumping diskGeneration while load() is in flight.
  pane.markdownEtag = '';
  pane.diskGeneration = 2;

  resolveFetch({ notModified: false, etag: 'etag-stale', data: { text: 'v1', revision: 'r1' } });
  const ok = await loading;
  assert.equal(ok, false);
  assert.equal(pane.markdownEtag, '', 'stale load() must not overwrite markdownEtag after diskGeneration bumped');
  assert.equal(pane.renders || 0, 0);
});

test('BUG-06: FilePane.load() preserves active dirty editor on same/conflict snapshots and re-renders only on reload', async () => {
  const loadSrc = extractMethod('  async load(', '\n  // probe identifies');
  const patchedLoad = loadSrc.replace(
    "const { MarkdownEditModel, applySourceInput } = await import('./markdown-edit-model.js');",
    'const { MarkdownEditModel, applySourceInput } = __model;',
  );
  let nextResponse = null;
  const ctx = vm.createContext({
    AbortController,
    URL: { revokeObjectURL() {} },
    apiFor: () => ({ markdownContent: async () => nextResponse }),
    h: () => ({}),
    __model: { MarkdownEditModel, applySourceInput },
  });
  const { load } = vm.runInContext(`(class { ${patchedLoad} }).prototype`, ctx);

  const editorNode = { tag: 'textarea' };
  const edit = new MarkdownEditModel({ text: 'hello', revision: 'r1' });
  edit.edit('hello dirty');

  const pane = {
    file: { hostID: 'h1', ws: 'w1', path: '/repo/doc.md' },
    markdown: true,
    readonlyMarkdown: false,
    disposed: false,
    diskGeneration: 0,
    markdownEtag: '',
    statusEl: { textContent: '' },
    body: { scrollTop: 0, firstChild: editorNode, replaceChildren() {} },
    sourceInput: editorNode,
    edit,
    renders: 0,
    uiUpdates: 0,
    clearHTMLPreview() {},
    render() { this.renders++; },
    updateEditUI() { this.uiUpdates++; },
    scrollToLine() {},
  };

  // Unchanged disk snapshot ('same') must NOT call render() or destroy editorNode.
  nextResponse = { notModified: false, etag: 'etag-1', data: { text: 'hello', revision: 'r1' } };
  assert.equal(await load.call(pane), true);
  assert.equal(pane.markdownEtag, 'etag-1');
  assert.equal(pane.renders, 0, 'unchanged snapshot preserves active dirty editor');
  assert.equal(pane.uiUpdates, 1);
  assert.equal(pane.sourceInput, editorNode);

  // Conflicting disk snapshot ('conflict') must preserve editorNode and update conflict UI.
  nextResponse = { notModified: false, etag: 'etag-2', data: { text: 'disk changed', revision: 'r2' } };
  assert.equal(await load.call(pane), true);
  assert.equal(pane.markdownEtag, 'etag-2');
  assert.equal(pane.renders, 0, 'conflict snapshot preserves active dirty editor and cursor');
  assert.equal(pane.uiUpdates, 2);
  assert.equal(pane.edit.remote.revision, 'r2');

  // Clean edit receiving a newer disk snapshot ('reloaded') DOES re-render.
  pane.edit.discard();
  nextResponse = { notModified: false, etag: 'etag-3', data: { text: 'disk v3', revision: 'r3' } };
  assert.equal(await load.call(pane), true);
  assert.equal(pane.renders, 1, 'clean reload re-renders updated disk text');
  assert.equal(pane.text, 'disk v3');
});

test('BUG-02 defense-in-depth: file-view.js ignores stale RichMarkdownEditor onChange callbacks', () => {
  const renderEditorSrc = extractMethod('  async renderEditor()', '\n  findInDraft()');
  assert.match(renderEditorSrc, /const editor = new RichMarkdownEditor\(/);
  assert.match(renderEditorSrc, /onChange:\s*\(text\)\s*=>\s*\{\s*if\s*\(!this\.disposed && this\.richEditor === editor\)\s*this\.setDraft\(text\);/);
});
