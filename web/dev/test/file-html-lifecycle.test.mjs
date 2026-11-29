// Exercise real FilePane refresh/source/dispose entries with controlled HTML
// preparation. Frame identity matters: replacing it reloads its document.
import test from 'node:test';
import assert from 'node:assert/strict';
import { fixture, flush } from './support/file-browser-fixture.mjs';

const downloads = f => f.reads.filter(r => r.kind === 'download');
const previews = f => f.reads.filter(r => r.kind === 'html-preview');
const frame = p => p.body.querySelector('iframe.file-html');
const openHTML = f => f.view.openFileView({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/report.html' });
async function readHTML(f, text = '<h1>Report</h1>') {
  const bytes = new TextEncoder().encode(text);
  downloads(f).at(-1).resolve({ ok: true, headers: new Headers(), arrayBuffer: async () => bytes.buffer });
  await flush();
  return previews(f).at(-1);
}
async function prepare(preview, html = '<h1>Report</h1>') {
  preview.resolve({ html, warnings: [] });
  await flush();
}

test('HTML auto-refresh preserves the loaded iframe when its status note expires', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  await prepare(await readHTML(f));
  f.reads.find(r => r.kind === 'stat').resolve({ mtime: 1, size: 15 });
  await flush();
  const first = frame(p), firstURL = first.getAttribute('src');
  p.checkChanged();
  f.reads.filter(r => r.kind === 'stat').at(-1).resolve({ mtime: 2, size: 20 });
  await flush();
  const next = await readHTML(f, '<h1>New report</h1>');
  assert.match(p.statusEl.textContent, /文件已更新，已重新加载/);
  await prepare(next, '<h1>New report</h1>');
  const refreshed = frame(p);
  assert.ok(refreshed);
  assert.notEqual(refreshed, first, 'changed disk content gets a fresh document');
  assert.deepEqual(f.revoked, [firstURL]);

  f.tick(4000);
  assert.doesNotMatch(p.statusEl.textContent, /文件已更新，已重新加载/);
  assert.equal(frame(p), refreshed, 'expiring the status note must preserve the reading document');
  p.render();
  p.flash('状态提示');
  assert.equal(frame(p), refreshed, 'status-only renders keep the same browsing context');
  assert.equal(previews(f).length, 2);
  assert.equal(downloads(f).length, 2);
  assert.equal(f.urls.length, 2);
});

test('HTML source switches cancel stale preparation and release each completed preview', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  const stale = await readHTML(f);
  p.sourceButton.click();
  assert.equal(stale.signal.aborted, true);
  assert.ok(p.body.querySelector('.file-code'));
  await prepare(stale);
  assert.equal(frame(p), null);
  assert.equal(f.urls.length, 0);

  p.sourceButton.click();
  const current = previews(f).at(-1);
  assert.notEqual(current, stale);
  await prepare(current);
  const url = frame(p).getAttribute('src');
  p.sourceButton.click();
  assert.equal(current.signal.aborted, true);
  assert.deepEqual(f.revoked, [url]);
  p.sourceButton.click();
  await prepare(previews(f).at(-1));
  const lastURL = frame(p).getAttribute('src');
  p.dispose();
  assert.deepEqual(f.revoked, [url, lastURL]);
});

test('bounded source search reuses base DOM without retaining an HTML preview across mode changes', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  const text = `<p>${'x'.repeat(2001)}</p>`;
  await prepare(await readHTML(f, text), text);
  const first = frame(p), url = first.getAttribute('src');
  p.sourceButton.click();
  const root = p.body.querySelector('.file-code'), code = p.body.querySelector('code');
  p.find.value = 'x'; p.render();
  assert.equal(p.body.querySelector('.file-code'), root);
  assert.equal(p.body.querySelectorAll('mark').length, 2000);
  assert.equal(p.statusEl.textContent, '共2001处，仅高亮前2000处');
  assert.equal(code.textContent, text);
  p.find.value = 'absent'; p.render();
  assert.equal(p.body.querySelector('code'), code);
  assert.equal(code.textContent, text);
  assert.equal(p.body.querySelectorAll('mark').length, 0);
  p.sourceButton.click();
  assert.equal(p.plainView, null);
  await prepare(previews(f).at(-1), text);
  const second = frame(p), nextURL = second.getAttribute('src');
  assert.notEqual(second, first);
  p.render();
  assert.equal(frame(p), second);
  assert.deepEqual(f.revoked, [url]);
  p.sourceButton.click();
  assert.notEqual(p.body.querySelector('.file-code'), root);
  p.find.value = 'x'; p.render();
  assert.equal(p.body.querySelectorAll('mark').length, 2000);
  assert.equal(p.statusEl.textContent, '共2001处，仅高亮前2000处');
  assert.equal(p.body.querySelector('code').textContent, text);
  assert.deepEqual(f.revoked, [url, nextURL]);
});

test('HTML reload and disposal retire pending preparation without creating stale URLs', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  const stale = await readHTML(f);
  const loading = p.load();
  assert.equal(stale.signal.aborted, true);
  const current = await readHTML(f, '<h1>Latest</h1>');
  assert.equal(await loading, true);
  await prepare(stale);
  assert.equal(f.urls.length, 0);
  await prepare(current, '<h1>Latest</h1>');
  const url = frame(p).getAttribute('src');
  assert.equal(await f.urls[0].blob.text(), '<h1>Latest</h1>');

  const lastLoad = p.load();
  const disposed = await readHTML(f);
  assert.equal(await lastLoad, true);
  p.dispose();
  assert.equal(disposed.signal.aborted, true);
  await prepare(disposed);
  assert.equal(f.urls.length, 1);
  assert.deepEqual(f.revoked, [url]);
});
