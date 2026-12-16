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
  const first = frame(p);
  p.checkChanged();
  f.reads.filter(r => r.kind === 'stat').at(-1).resolve({ mtime: 2, size: 20 });
  await flush();
  const next = await readHTML(f, '<h1>New report</h1>');
  assert.match(p.statusEl.textContent, /文件已更新，已重新加载/);
  await prepare(next, '<h1>New report</h1>');
  const refreshed = frame(p);
  assert.ok(refreshed);
  assert.notEqual(refreshed, first, 'changed disk content gets a fresh document');
  assert.equal(refreshed.getAttribute('srcdoc'), '<h1>New report</h1>');

  f.tick(4000);
  assert.doesNotMatch(p.statusEl.textContent, /文件已更新，已重新加载/);
  assert.equal(frame(p), refreshed, 'expiring the status note must preserve the reading document');
  p.render();
  p.flash('状态提示');
  assert.equal(frame(p), refreshed, 'status-only renders keep the same browsing context');
  assert.equal(previews(f).length, 2);
  assert.equal(downloads(f).length, 2);
  assert.equal(f.urls.length, 0);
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
  assert.ok(current !== stale, 'returning to preview must prepare a new frame');
  assert.equal(downloads(f).length, 1, 'a read-only source uses the document already in memory');
  await prepare(current);
  assert.equal(frame(p).getAttribute('sandbox'), '');
  p.sourceButton.click();
  assert.equal(current.signal.aborted, true);
  assert.equal(frame(p), null);
  p.sourceButton.click();
  await prepare(previews(f).at(-1));
  const latest = previews(f).at(-1);
  p.dispose();
  assert.equal(latest.signal.aborted, true);
});

test('bounded source search reuses base DOM without retaining an HTML preview across mode changes', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  const text = `<p>${'x'.repeat(2001)}</p>`;
  await prepare(await readHTML(f, text), text);
  const first = frame(p);
  p.sourceButton.click();
  const root = p.body.querySelector('.file-code'), code = p.body.querySelector('code');
  p.find.value = 'x'; p.render();
  assert.ok(p.body.querySelector('.file-code') === root, 'reuse the read-only source');
  assert.equal(p.body.querySelectorAll('mark').length, 2000);
  assert.equal(p.statusEl.textContent, '共2001处，仅高亮前2000处');
  assert.equal(code.textContent, text);
  p.find.value = 'absent'; p.render();
  assert.ok(p.body.querySelector('code') === code, 'changing the search reuses the same node');
  assert.equal(code.textContent, text);
  assert.equal(p.body.querySelectorAll('mark').length, 0);
  p.sourceButton.click();
  assert.equal(p.plainView, null);
  await prepare(previews(f).at(-1), text);
  const second = frame(p);
  assert.notEqual(second, first);
  p.render();
  assert.ok(frame(p) === second);
  assert.equal(second.getAttribute('srcdoc'), text);
  p.sourceButton.click();
  assert.ok(p.body.querySelector('.file-code') !== root);
  p.find.value = 'x'; p.render();
  assert.equal(p.body.querySelectorAll('mark').length, 2000);
  assert.equal(p.statusEl.textContent, '共2001处，仅高亮前2000处');
  assert.equal(p.body.querySelector('code').textContent, text);
  assert.equal(frame(p), null);
});

test('toggling while a new read is pending never reuses the previous HTML', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  await prepare(await readHTML(f));
  const reload = p.load();
  p.sourceButton.click();
  p.sourceButton.click();
  assert.equal(frame(p), null);
  assert.equal(previews(f).length, 1);
  const next = await readHTML(f, '<main>Next</main>');
  await reload;
  assert.equal(next.text, '<main>Next</main>');
  await prepare(next, next.text);
  assert.equal(frame(p).getAttribute('srcdoc'), next.text);
});

test('switching to source during download reads the current document only once', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  p.sourceButton.click();
  await readHTML(f, '<main>Once</main>');
  assert.equal(previews(f).length, 0);
  assert.equal(downloads(f).length, 1);
  assert.equal(p.body.querySelector('code').textContent, '<main>Once</main>');
  p.sourceButton.click();
  assert.equal(previews(f)[0].text, '<main>Once</main>');
});

test('an old text response cannot replace a preview the reader returned to', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  await prepare(await readHTML(f));
  let fail;
  p.readText = () => new Promise((resolve, reject) => { fail = reject; });
  p.sourceButton.click();
  p.sourceButton.click();
  await prepare(previews(f).at(-1));
  const expected = frame(p);
  assert.ok(expected);
  fail(Object.assign(new Error('read only'), { status: 403 }));
  await flush();
  assert.ok(frame(p) === expected, 'keep the selected preview visible');
  assert.equal(downloads(f).length, 1);
});

test('HTML reload and disposal retire pending preparation without restoring a stale document', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  const stale = await readHTML(f);
  const loading = p.load();
  assert.equal(stale.signal.aborted, true);
  const current = await readHTML(f, '<h1>Latest</h1>');
  assert.equal(await loading, true);
  await prepare(stale);
  assert.equal(frame(p), null);
  await prepare(current, '<h1>Latest</h1>');
  const latest = frame(p);
  assert.equal(latest.getAttribute('srcdoc'), '<h1>Latest</h1>');

  const lastLoad = p.load();
  const disposed = await readHTML(f);
  assert.equal(await lastLoad, true);
  p.dispose();
  assert.equal(disposed.signal.aborted, true);
  await prepare(disposed);
  assert.equal(frame(p), null);
  assert.equal(f.urls.length, 0);
});

test('HTML renders a complete long last line and keeps a UTF-8 aligned source prefix', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  const head = '<!doctype html>\n<main>';
  const prefix = head + 'A'.repeat((1 << 20) - head.length - 1);
  const text = prefix + '结尾</main>';
  const preview = await readHTML(f, text);
  assert.equal(preview.text, text);
  await prepare(preview, text);
  assert.equal(frame(p).getAttribute('srcdoc'), text);
  assert.doesNotMatch(p.statusEl.textContent, /开头/);
  p.sourceButton.click();
  assert.equal(p.text, prefix);
  assert.match(p.statusEl.textContent, /开头/);
  p.sourceButton.click();
  assert.equal(previews(f).at(-1).text, text);
  assert.equal(downloads(f).length, 1);
});

test('HTML preview preserves content after 10,000 lines while source view stays bounded', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  const text = '<br>\n'.repeat(10000) + '<footer>Done</footer>';
  const preview = await readHTML(f, text);
  assert.equal(preview.text, text);
  await prepare(preview, text);
  assert.equal(p.loadedLines.lines.length, 10000);
  assert.doesNotMatch(p.statusEl.textContent, /开头/);
});

test('an oversized HTML response offers source and download instead of parsing a cut document', async t => {
  const f = await fixture({ realPanes: true }), p = openHTML(f);
  t.after(() => p.dispose());
  const request = downloads(f).at(-1);
  assert.equal(request.init.headers.Range, 'bytes=0-20971519');
  const bytes = new TextEncoder().encode('<style>\nbody{');
  const headers = new Headers({ 'Content-Range': `bytes 0-${bytes.length - 1}/20971521` });
  request.resolve({ ok: true, headers, arrayBuffer: async () => bytes.buffer });
  await flush();
  assert.equal(previews(f).length, 0);
  assert.equal(frame(p), null);
  assert.match(p.statusEl.textContent, /20 MiB/);
  assert.match(p.body.textContent, /下载/);
  p.sourceButton.click();
  assert.equal(p.text, '<style>\nbody{');
  assert.match(p.statusEl.textContent, /开头/);
});
