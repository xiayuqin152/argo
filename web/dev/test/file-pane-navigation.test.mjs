import test from 'node:test';
import assert from 'node:assert/strict';
import { fixture, flush, entry, initialTree } from './support/file-browser-fixture.mjs';

const reads = (f, kind) => f.reads.filter(r => r.kind === kind);
const file = f => ({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/navigation.md' });
const denied = status => Object.assign(new Error('Markdown endpoint rejected this read'), { status });
const snapshot = (text, revision) => ({ text, revision });

async function setup(t) {
  const f = await fixture({ realPanes: true });
  t.after(async () => {
    for (const pane of f.panes) pane.dispose({ closed: true });
    for (const read of f.reads) read.reject(new DOMException('fixture cleanup', 'AbortError'));
    await flush();
  });
  return f;
}

test('a superseded Markdown denial cannot downgrade the replacement read or its next reload', async t => {
  const f = await setup(t), pane = f.view.openFileView(file(f));
  const first = reads(f, 'markdown')[0], replacement = pane.load();
  assert.equal(first.signal.aborted, true);
  first.reject(denied(403)); await flush();
  assert.equal(reads(f, 'download').length, 0, 'superseded Markdown denial must not start a fallback download');
  assert.notEqual(pane.readonlyMarkdown, true, 'superseded denial must not change the current reader mode');
  reads(f, 'markdown')[1].resolve(snapshot('replacement text', 'r2'));
  assert.equal(await replacement, true);
  const next = pane.load();
  assert.equal(reads(f, 'markdown').length, 3, 'the next reload must still use the editable Markdown endpoint');
  reads(f, 'markdown')[2].resolve(snapshot('latest text', 'r3'));
  assert.equal(await next, true);
  assert.equal(pane.sourceInput.value, 'latest text');
  assert.equal(pane.edit.base.revision, 'r3');
});

test('a closed Markdown pane drops a late fallback denial without starting another read', async t => {
  const f = await setup(t), pane = f.view.openFileView(file(f));
  const pending = reads(f, 'markdown')[0];
  pane.dispose({ closed: true });
  const status = pane.statusEl.textContent;
  pending.reject(denied(400)); await flush();
  assert.equal(pending.signal.aborted, true);
  assert.equal(reads(f, 'download').length, 0, 'closed Markdown pane must not start a fallback download');
  assert.notEqual(pane.readonlyMarkdown, true);
  assert.equal(pane.statusEl.textContent, status);
});

test('a host switch retires an old Markdown denial while the second file remains editable', async t => {
  const f = await setup(t), old = f.view.openFileView(file(f));
  const pending = reads(f, 'markdown')[0];
  f.navigate({ host: 'host-b' });
  const current = f.view.openFileView({ ...file(f), path: '/fixture/repo-a/second.md' });
  reads(f, 'markdown')[1].resolve(snapshot('second file', 'r2')); await flush();
  const status = current.statusEl.textContent;
  pending.reject(denied(403)); await flush();
  assert.equal(old.disposed, true);
  assert.equal(reads(f, 'download').length, 0, 'navigation must not allow a fallback read from the retired host');
  assert.equal(current.sourceInput.value, 'second file');
  assert.equal(current.statusEl.textContent, status);
  current.setDraft('edited second file');
  assert.equal(current.saveButton.disabled, false);
});

test('a current Markdown denial still loads a bounded read-only preview', async t => {
  const f = await setup(t), pane = f.view.openFileView(file(f));
  reads(f, 'markdown')[0].reject(denied(403)); await flush();
  assert.equal(reads(f, 'download').length, 1);
  const fallback = reads(f, 'download')[0], bytes = new TextEncoder().encode('read-only Markdown\n');
  assert.equal(fallback.init.signal, pane.ctl.signal);
  fallback.resolve({ ok: true, status: 200, headers: new Headers(), arrayBuffer: async () => bytes.buffer });
  await flush();
  assert.equal(pane.text, 'read-only Markdown');
  assert.equal(pane.readonlyMarkdown, true);
  assert.equal(pane.edit, undefined);
  assert.equal(pane.saveButton.getAttribute('hidden'), '');
  assert.doesNotMatch(pane.statusEl.textContent, /读取中|读取失败/);
});

test('keyboard expansion, directory completion and collapse retain the focused tree row', async t => {
  const f = await setup(t), directory = '/fixture/repo-a/subdir', child = directory + '/child.txt';
  const row = () => f.list.querySelector(`[data-path="${directory}"]`);
  await initialTree(f, [entry(directory, { dir: true }), entry('/fixture/repo-a/next.txt')]);
  row().focus();
  f.list.fire('keydown', { key: 'ArrowRight', target: row() });
  assert.ok(f.document.activeElement === row(), 'keyboard expansion must retain focus on the replacement folder row');
  assert.equal(row().getAttribute('aria-expanded'), 'true');
  reads(f, 'tree')[1].resolve({ items: [entry(child)] }); await flush();
  assert.ok(f.document.activeElement === row(), 'directory completion must retain the same logical row');
  f.list.fire('keydown', { key: 'ArrowDown', target: row() });
  assert.equal(f.document.activeElement.dataset.path, child);
  f.list.fire('keydown', { key: 'ArrowUp', target: f.document.activeElement });
  f.list.fire('keydown', { key: 'ArrowLeft', target: row() });
  assert.ok(f.document.activeElement === row(), 'keyboard collapse must retain focus on the folder');
  assert.equal(row().getAttribute('aria-expanded'), 'false');
  assert.equal(f.list.querySelector(`[data-path="${child}"]`), null);
});

test('directory completion preserves a newer search-input focus', async t => {
  const f = await setup(t), directory = '/fixture/repo-a/subdir';
  await initialTree(f, [entry(directory, { dir: true })]);
  const folder = f.list.querySelector(`[data-path="${directory}"]`);
  folder.focus(); f.list.fire('keydown', { key: 'ArrowRight', target: folder });
  f.search.focus();
  reads(f, 'tree')[1].resolve({ items: [entry(directory + '/child.txt')] }); await flush();
  assert.equal(f.document.activeElement, f.search);
});
