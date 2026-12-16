// Exercise the real input/click/load/dispose entries with delayed read APIs.
// Run: node --test --test-concurrency=1 web/dev/test/file-browser-races.test.mjs
import test from 'node:test';
import assert from 'node:assert/strict';
import { fixture, initialTree, entry, flush, deferred } from './support/file-browser-fixture.mjs';
import { MarkdownEditModel, applySourceInput } from '../../js/markdown-edit-model.js';

const trees = f => f.reads.filter(r => r.kind === 'tree');
const searches = f => f.reads.filter(r => r.kind === 'search');
const downloads = f => f.reads.filter(r => r.kind === 'download');
const hits = f => f.list.querySelectorAll('.files-hit');
const rows = f => f.list.querySelectorAll('.files-row');
const settle = (r, fail, items) => fail ? r.reject(new Error('OLD_FAILURE')) : r.resolve({ items });
const changeContext = (f, path) => { f.app.ui.ctx = 'root:' + path; f.bus.emit('context', f.app.ui.ctx); };

for (const move of ['host', 'workspace', 'context', 'root selector']) test(`scope: ${move} retires old file/directory/menu actions and accepts the new tree`, async () => {
  const f = await fixture({ realPanes: true });
  f.app.ws.roots.push({ path: '/fixture/repo-b' });
  if (move === 'root selector') {
    f.app.ws.tasks = [{ name: 'both', roots: ['/fixture/repo-a', '/fixture/repo-b'] }];
    f.app.ui.ctx = 'task:both';
  }
  await initialTree(f, [entry('/fixture/repo-a/old.md'), entry('/fixture/repo-a/subdir', { dir: true })]);
  const [oldFile, oldDir] = rows(f);
  oldFile.click();
  assert.equal(f.opened.length, 1);
  if (move === 'host') f.navigate({ host: 'host-b' }); // same workspace ID and absolute path
  if (move === 'workspace') f.navigate({ ws: 'ws-b', roots: ['/fixture/repo-a'] });
  if (move === 'context') changeContext(f, '/fixture/repo-b');
  if (move === 'root selector') {
    const select = f.root.querySelector('.files-root');
    select.value = '/fixture/repo-b'; select.fire('change');
  }
  assert.equal(rows(f).length, 0, 'scope change synchronously removes old interactive rows');
  const readsBeforeStaleActions = f.reads.length;
  oldFile.click(); oldDir.click(); oldFile.fire('contextmenu');
  assert.equal(f.opened.length, 1, 'a retained/queued old handler cannot open a pane in the new scope');
  assert.equal(f.reads.length, readsBeforeStaleActions, 'a stale directory cannot issue a new-scope read');
  assert.equal(f.menus.length, 0);
  assert.equal(trees(f).length, 2);
  const next = trees(f)[1], nextPath = next.path + '/new.md';
  next.resolve({ items: [entry(nextPath)] }); await flush();
  rows(f)[0].click();
  assert.equal(f.opened.at(-1).hostID, f.hostID());
  assert.equal(f.opened.at(-1).ws, f.app.wsId);
  assert.equal(f.opened.at(-1).ctx, f.app.ui.ctx);
  assert.equal(f.opened.at(-1).path, nextPath);
  assert.equal(f.reads.filter(r => r.kind === 'markdown').at(-1).hostID, f.hostID());
});

for (const fail of [false, true]) test(`scope A→B→A drops late directory ${fail ? 'errors' : 'successes'}`, async () => {
  const f = await fixture();
  f.app.ws.roots.push({ path: '/fixture/repo-b' });
  f.explorer.renderFiles();
  changeContext(f, '/fixture/repo-b'); changeContext(f, '/fixture/repo-a');
  assert.equal(trees(f).length, 3);
  trees(f)[2].resolve({ items: [entry('/fixture/repo-a/latest.txt')] }); await flush();
  settle(trees(f)[0], fail, [entry('/fixture/repo-a/old.txt')]);
  settle(trees(f)[1], fail, [entry('/fixture/repo-b/old.txt')]); await flush();
  assert.equal(rows(f)[0].dataset.path, '/fixture/repo-a/latest.txt');
  assert.equal(f.list.textContent.includes('OLD_FAILURE'), false);
  assert.equal(f.list.textContent.includes('读取中'), false);
});

test('scope: retained row is invalid even after returning to the same directory', async () => {
  const f = await fixture(); f.app.ws.roots.push({ path: '/fixture/repo-b' });
  await initialTree(f);
  const old = rows(f)[0];
  changeContext(f, '/fixture/repo-b'); changeContext(f, '/fixture/repo-a');
  old.click();
  assert.equal(f.opened.length, 0);
});

test('same-scope clicks keep row identity, selection and preview reuse', async () => {
  const f = await fixture({ realPanes: true }); await initialTree(f);
  const row = rows(f)[0]; row.click(); row.click();
  assert.equal(rows(f)[0], row);
  assert.equal(row.getAttribute('aria-selected'), 'true');
  assert.equal(f.opened.length, 1);
  assert.equal(f.reads.filter(r => r.kind === 'markdown').length, 1);
  f.explorer.renderFiles();
  assert.equal(trees(f).length, 1, 'same-scope rendering does not refetch the directory');
});

test('manual refresh failure keeps the last good tree; retry and directory changes preserve the right scope', async () => {
  const f = await fixture();
  await initialTree(f, [entry('/fixture/repo-a/before.txt')]);
  const refresh = f.root.querySelector('[aria-label="刷新文件列表"]');
  assert.ok(refresh);

  refresh.click();
  assert.equal(trees(f).length, 2);
  f.bus.emit('file-selected', { ws: 'ws-a', path: '/fixture/repo-a/new-selection.txt' });
  trees(f)[1].reject(new Error('REFRESH_FAILED')); await flush();
  assert.deepEqual(rows(f).map(r => r.dataset.path), ['/fixture/repo-a/before.txt']);
  assert.match(f.hint.textContent, /刷新失败：REFRESH_FAILED/);

  refresh.click();
  trees(f)[2].resolve({ items: [entry('/fixture/repo-a/after.txt'), entry('/fixture/repo-a/new-selection.txt')] }); await flush();
  assert.deepEqual(rows(f).map(r => r.dataset.path), ['/fixture/repo-a/after.txt', '/fixture/repo-a/new-selection.txt']);
  assert.equal(rows(f)[1].getAttribute('aria-selected'), 'true');
  assert.doesNotMatch(f.hint.textContent, /REFRESH_FAILED/);

  f.app.ws.roots.push({ path: '/fixture/repo-b' });
  changeContext(f, '/fixture/repo-b');
  assert.equal(rows(f).length, 0, 'navigation never retains the previous directory entries');
  trees(f)[3].resolve({ items: [entry('/fixture/repo-b/current.txt')] }); await flush();
  assert.deepEqual(rows(f).map(r => r.dataset.path), ['/fixture/repo-b/current.txt']);
});

test('late tree refresh failure preserves the newer search status and cached tree', async () => {
  const f = await fixture();
  await initialTree(f, [entry('/fixture/repo-a/before.txt')]);
  f.root.querySelector('[aria-label="刷新文件列表"]').click();
  assert.equal(trees(f).length, 2);

  f.search.input('latest'); f.tick(200);
  searches(f)[0].resolve({ items: [entry('/fixture/repo-a/latest.txt')], truncated: true }); await flush();
  const status = f.hint.textContent;
  assert.equal(status, '1 处结果 · 结果未全部显示，请缩小范围');

  trees(f)[1].reject(new Error('STALE_REFRESH_FAILURE')); await flush();
  assert.equal(f.hint.textContent, status);
  assert.deepEqual(hits(f).map(r => r.dataset.path), ['/fixture/repo-a/latest.txt']);
  assert.equal(f.list.textContent.includes('搜索中'), false);

  f.search.input(''); await flush();
  assert.deepEqual(rows(f).map(r => r.dataset.path), ['/fixture/repo-a/before.txt']);
  assert.equal(f.list.textContent.includes('读取中'), false);
});

test('leaving the last workspace clears the list and rejects its pending search', async () => {
  const f = await fixture(); await initialTree(f);
  f.search.input('old'); f.tick(200); await flush();
  f.navigate({ ws: null });
  assert.equal(searches(f)[0].signal.aborted, true);
  searches(f)[0].resolve({ items: [entry('/fixture/repo-a/old.txt')] }); await flush();
  assert.equal(hits(f).length, 0);
  assert.equal(rows(f).length, 0);
  assert.equal(f.list.textContent.includes('搜索中'), false);
});

for (const fail of [false, true]) for (const newIntent of [false, true]) test(`hidden scope: task/worktree A→B→A rejects old ${fail ? 'error' : 'success'} and preserves ${newIntent ? 'a newer' : 'the original'} query`, async () => {
  const f = await fixture({ realPanes: true });
  f.app.ws.roots[0].kind = 'worktree';
  f.app.ws.tasks = [{ name: 'same', roots: ['/fixture/repo-a'] }];
  await initialTree(f);
  f.search.input('old'); f.tick(200); const old = searches(f)[0];
  if (newIntent) f.search.input('latest'); // Its timer must also lose to navigation.
  f.explorer.setRightPanel('history');
  f.app.ui.ctx = 'task:same'; f.bus.emit('context', f.app.ui.ctx);
  assert.equal(old.signal.aborted, true);
  assert.equal(searches(f).length, 1, 'hidden navigation does not launch reads');
  settle(old, fail, [entry('/fixture/repo-a/old.txt')]); await flush();
  changeContext(f, '/fixture/repo-a'); f.tick(200); await flush();
  assert.equal(searches(f).length, 1);
  assert.equal(hits(f).length, 0); assert.equal(f.hint.textContent.includes('OLD_FAILURE'), false);
  f.explorer.setRightPanel('files');
  assert.equal(searches(f).length, 2, 'show starts the pending scope intent even though its identity returned to A');
  assert.equal(searches(f)[1].q, newIntent ? 'latest' : 'old'); assert.equal(hits(f).length, 0);
  searches(f)[1].resolve({ items: [entry('/fixture/repo-a/latest.txt')] }); await flush();
  hits(f)[0].click();
  assert.equal(f.opened[0].ctx, 'root:/fixture/repo-a');
  assert.equal(f.opened[0].path, '/fixture/repo-a/latest.txt');
});

test('hidden scope: same-path task navigation retires file/directory/menu callbacks and cached rows', async () => {
  const f = await fixture();
  f.app.ws.roots[0].kind = 'worktree';
  f.app.ws.tasks = [{ name: 'same', roots: ['/fixture/repo-a'] }];
  await initialTree(f, [entry('/fixture/repo-a/old.txt'), entry('/fixture/repo-a/sub', { dir: true })]);
  const [oldFile, oldDir] = rows(f);
  f.explorer.setRightPanel('history');
  f.app.ui.ctx = 'task:same'; f.bus.emit('context', f.app.ui.ctx);
  const count = f.reads.length;
  oldFile.click(); oldDir.click(); oldFile.fire('contextmenu');
  assert.equal(f.opened.length, 0); assert.equal(f.menus.length, 0); assert.equal(f.reads.length, count);
  changeContext(f, '/fixture/repo-a'); oldFile.click();
  assert.equal(f.opened.length, 0); assert.equal(rows(f).length, 0);
  f.explorer.setRightPanel('files');
  assert.equal(trees(f).length, 2); assert.notEqual(rows(f)[0], oldFile);
  trees(f)[1].resolve({ items: [entry('/fixture/repo-a/current.txt')] }); await flush();
  rows(f)[0].click(); assert.equal(f.opened[0].ctx, 'root:/fixture/repo-a');
});

for (const axis of ['host', 'workspace']) test(`hidden scope: ${axis} A→B→A records transitions without hidden reads`, async () => {
  const f = await fixture();
  f.app.workspaces[1].roots = [{ path: '/fixture/repo-a' }];
  await initialTree(f); const old = rows(f)[0];
  f.explorer.setRightPanel('history');
  if (axis === 'host') { f.navigate({ host: 'host-b' }); f.navigate({ host: 'host-a' }); }
  else { f.navigate({ ws: 'ws-b' }); f.navigate({ ws: 'ws-a' }); }
  old.click(); old.fire('contextmenu');
  assert.equal(f.opened.length, 0); assert.equal(f.menus.length, 0);
  assert.equal(trees(f).length, 1);
  f.explorer.setRightPanel('files'); assert.equal(trees(f).length, 2);
  trees(f)[1].resolve({ items: [entry('/fixture/repo-a/current.txt')] }); await flush();
  rows(f)[0].click();
  assert.equal(f.opened[0].hostID, 'host-a'); assert.equal(f.opened[0].ws, 'ws-a');
});

test('same-scope hide/show keeps valid cached rows and origin without extra reads', async () => {
  const f = await fixture(); await initialTree(f); const row = rows(f)[0];
  f.explorer.setRightPanel('history'); f.explorer.setRightPanel('files');
  assert.equal(rows(f)[0], row); assert.equal(trees(f).length, 1);
  row.click(); assert.equal(f.opened[0].ctx, 'root:/fixture/repo-a');
});

for (const timerWhileHidden of [false, true]) test(`same-scope show resumes a new query ${timerWhileHidden ? 'after' : 'before'} its hidden debounce without duplicate reads`, async () => {
  const f = await fixture(); await initialTree(f);
  f.search.input('latest'); f.explorer.setRightPanel('history');
  if (timerWhileHidden) f.tick(200);
  assert.equal(searches(f).length, 0);
  f.explorer.setRightPanel('files'); assert.equal(searches(f).length, 1);
  f.tick(200); assert.equal(searches(f).length, 1);
  assert.equal(searches(f)[0].q, 'latest');
  searches(f)[0].resolve({ items: [entry('/fixture/repo-a/latest.txt')] }); await flush();
  hits(f)[0].click(); assert.equal(f.opened[0].ctx, 'root:/fixture/repo-a');
});

for (const mode of ['name', 'content']) for (const fail of [false, true]) test(`${mode}: input immediately invalidates old ${fail ? 'error' : '200-hit success'} before debounce`, async () => {
  const f = await fixture(); await initialTree(f);
  if (mode === 'content') f.root.querySelector('.files-mode').querySelectorAll('button')[1].click();
  f.search.input('old'); f.tick(200); await flush();
  const old = searches(f)[0];
  f.search.input('new');
  assert.equal(old.signal.aborted, true, 'cancellation happens at the input event');
  assert.equal(searches(f).length, 1, 'only request launch is debounced');
  settle(old, fail, Array.from({ length: 200 }, (_, i) => entry(`/fixture/repo-a/old-${i}.txt`, { line: i + 1, text: 'old' })));
  await flush();
  assert.equal(hits(f).length, 0);
  assert.equal(f.hint.textContent.includes('OLD_FAILURE'), false);
  f.tick(199); await flush(); assert.equal(searches(f).length, 1);
  f.tick(1); await flush(); assert.equal(searches(f).length, 2);
  assert.equal(searches(f)[1].q, 'new'); assert.equal(searches(f)[1].mode, mode);
  searches(f)[1].resolve({ items: [entry('/fixture/repo-a/new.txt', { line: 42, text: 'new' })] }); await flush();
  hits(f)[0].click();
  assert.equal(f.opened[0].path, '/fixture/repo-a/new.txt');
  assert.equal(f.list.textContent.includes('搜索中'), false);
  assert.equal(f.hint.textContent.includes('OLD_FAILURE'), false);
});

test('changing input retires already visible results and their queued click handlers', async () => {
  const f = await fixture(); await initialTree(f);
  f.search.input('old'); f.tick(200);
  searches(f)[0].resolve({ items: [entry('/fixture/repo-a/old.txt')] }); await flush();
  const oldHit = hits(f)[0]; f.search.input('new');
  assert.equal(hits(f).length, 0);
  oldHit.click();
  assert.equal(f.opened.length, 0);
});

for (const fail of [false, true]) test(`query A→B→A rejects the first A ${fail ? 'error' : 'success'}`, async () => {
  const f = await fixture(); await initialTree(f);
  f.search.input('alpha'); f.tick(200);
  const old = searches(f)[0];
  f.search.input('beta'); f.search.input('alpha');
  settle(old, fail, [entry('/fixture/repo-a/old-alpha.txt')]); await flush();
  assert.equal(hits(f).length, 0); assert.equal(f.hint.textContent.includes('OLD_FAILURE'), false);
  f.tick(200); assert.equal(searches(f).length, 2);
  searches(f)[1].resolve({ items: [entry('/fixture/repo-a/latest-alpha.txt')] }); await flush();
  assert.equal(hits(f)[0].dataset.path, '/fixture/repo-a/latest-alpha.txt');
});

for (const cancel of ['Escape', 'clear', 'scope', 'mode']) test(`${cancel} supersedes a pending debounce without duplicate reads or stuck loading`, async () => {
  const f = await fixture(); await initialTree(f);
  f.search.input('old'); f.tick(200); const old = searches(f)[0];
  f.search.input('next');
  if (cancel === 'Escape') f.search.fire('keydown', { key: 'Escape' });
  if (cancel === 'clear') f.search.input('');
  if (cancel === 'scope') f.navigate({ ws: 'ws-b' });
  if (cancel === 'mode') f.root.querySelector('.files-mode').querySelectorAll('button')[1].click();
  await flush();
  const beforeTimer = searches(f).length;
  f.tick(200); await flush();
  assert.equal(searches(f).length, beforeTimer, 'the old debounce must not restart a superseded intent');
  old.resolve({ items: [entry('/fixture/repo-a/old.txt')] }); await flush();
  if (cancel === 'Escape' || cancel === 'clear') {
    assert.equal(rows(f).length, 1); assert.equal(f.list.textContent.includes('搜索中'), false);
  } else {
    assert.equal(searches(f).length, 2);
    searches(f)[1].resolve({ items: [entry('/fixture/repo-b/latest.txt')] }); await flush();
    assert.equal(hits(f)[0].dataset.path, '/fixture/repo-b/latest.txt');
  }
});

test('current search error ends loading and a later query recovers', async () => {
  const f = await fixture(); await initialTree(f);
  f.search.input('broken'); f.tick(200);
  searches(f)[0].reject(new Error('CURRENT_FAILURE')); await flush();
  assert.match(f.hint.textContent, /CURRENT_FAILURE/);
  assert.equal(f.list.textContent.includes('搜索中'), false);
  f.search.input('fixed'); f.tick(200);
  searches(f)[1].resolve({ items: [entry('/fixture/repo-a/fixed.txt')] }); await flush();
  assert.equal(hits(f)[0].dataset.path, '/fixture/repo-a/fixed.txt');
  assert.equal(f.hint.textContent.includes('CURRENT_FAILURE'), false);
});

const stats = f => f.reads.filter(r => r.kind === 'stat');
const openTextProbe = f => f.view.openFileView({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/probe.txt' });
async function finishTextProbe(f) {
  const bytes = new TextEncoder().encode('small text\n');
  downloads(f).at(-1).resolve({ ok: true, status: 206, headers: new Headers({
    'Content-Range': `bytes 0-${bytes.length - 1}/${bytes.length}`,
  }), arrayBuffer: async () => bytes.buffer });
  await flush();
}
async function openLifecycleMarkdown(f) {
  const { MarkdownEditModel, applySourceInput } = await import('../../js/markdown-edit-model.js');
  const pane = f.view.openFileView({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/lifecycle.md' });
  pane.edit = new MarkdownEditModel({ text: 'base', revision: 'r1' });
  pane.applySourceInput = applySourceInput; pane.updateEditUI();
  return pane;
}

test('text probes belong to their load: replacement and AbortError never start fallback HEAD', async () => {
  const f = await fixture({ realPanes: true }), p = openTextProbe(f);
  await finishTextProbe(f);
  const first = stats(f)[0], firstCtl = p.ctl;
  assert.equal(first.signal, firstCtl.signal);
  const loading = p.load();
  assert.equal(firstCtl.signal.aborted, true, 'replacement load aborts the old stat');
  await finishTextProbe(f);
  assert.equal(await loading, true);
  const second = stats(f)[1];
  assert.equal(second.signal, p.ctl.signal);
  first.reject(Object.assign(new Error('late stat failure'), { status: 403 })); await flush();
  assert.equal(downloads(f).length, 2, 'a stale stat failure cannot start HEAD');
  second.reject(new DOMException('cancelled', 'AbortError')); await flush();
  assert.equal(downloads(f).length, 2, 'AbortError is not a fallback condition');
  p.dispose();
  assert.equal(second.signal.aborted, true);
});

test('an equal-size preview replacement changes both workspace and terminal stamps', async () => {
  const f = await fixture({ realPanes: true }), p = openTextProbe(f);
  await finishTextProbe(f);
  stats(f)[0].resolve({ mtime: 1, size: 11, stamp: 'first' }); await flush();
  assert.equal(p.stamp, 'first');
  const changed = p.probe();
  stats(f).at(-1).resolve({ mtime: 1, size: 11, stamp: 'second' });
  assert.equal(await changed, 'second');
  const temp = p.probe();
  stats(f).at(-1).reject(Object.assign(new Error('temporary file'), { status: 403 })); await flush();
  downloads(f).at(-1).resolve({ ok: true, status: 206, headers: new Headers({
    'x-loom-file-stamp': 'second', 'content-range': 'bytes 0-0/11', 'content-length': '1',
  }) });
  assert.equal(await temp, 'second');
  p.dispose();
});

test('an active stat fallback and its HEAD share the load signal', async () => {
  const f = await fixture({ realPanes: true }), p = openTextProbe(f);
  await finishTextProbe(f);
  const stat = stats(f)[0];
  stat.reject(Object.assign(new Error('outside stat scope'), { status: 403 })); await flush();
  const head = downloads(f)[1];
  assert.equal(head.init.method, 'HEAD');
  assert.equal(head.init.signal, stat.signal);
  p.dispose();
  assert.equal(head.init.signal.aborted, true);
  head.resolve({ ok: true, status: 206, headers: new Headers({ 'content-range': 'bytes 0-0/11', 'content-length': '1' }) });
  await flush();
  assert.equal(p.stamp, null, 'a disposed pane cannot accept the late stamp');
});

test('Markdown background checks keep their own load owner across reload and dispose', async () => {
  const f = await fixture({ realPanes: true }), p = await openLifecycleMarkdown(f);
  p.checkChanged();
  const oldCheck = f.reads.filter(r => r.kind === 'markdown').at(-1);
  assert.equal(oldCheck.signal, p.ctl.signal);
  p.load();
  assert.equal(oldCheck.signal.aborted, true);
  p.checkChanged();
  const currentCheck = f.reads.filter(r => r.kind === 'markdown').at(-1);
  assert.equal(currentCheck.signal, p.ctl.signal);
  assert.equal(p.probing, true);
  oldCheck.reject(Object.assign(new Error('stale disk check'), { status: 403 })); await flush();
  assert.equal(p.probing, true, 'the old request cannot clear the new owner state');
  assert.doesNotMatch(p.statusEl.textContent, /stale disk check/);
  p.dispose();
  assert.equal(currentCheck.signal.aborted, true);
  currentCheck.reject(new DOMException('cancelled', 'AbortError')); await flush();
  assert.doesNotMatch(p.statusEl.textContent, /磁盘检查失败/);
});

test('an accepted Markdown save survives read reload, disposal and reopening', async () => {
  const f = await fixture({ realPanes: true }), p = await openLifecycleMarkdown(f);
  p.setDraft('draft');
  const saving = p.save(), request = f.reads.find(r => r.kind === 'save');
  const readCtl = p.ctl;
  assert.equal(await p.load(), false, 'saving keeps the accepted save transaction');
  assert.equal(readCtl.signal.aborted, false);
  f.navigate({ host: 'host-b' });
  assert.equal(readCtl.signal.aborted, true, 'only the read lifecycle is cancelled');
  f.navigate({ host: 'host-a' });
  const reopened = f.view.openFileView({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/lifecycle.md' });
  assert.equal(reopened.edit, p.edit);
  assert.ok(reopened.edit.saving);
  request.resolve({ text: 'draft', revision: 'r2' });
  assert.equal(await saving, true);
  assert.equal(reopened.edit.saving, null);
  assert.equal(reopened.edit.dirty, false);
  reopened.checkChanged();
  const diskCheck = f.reads.filter(r => r.kind === 'markdown').at(-1);
  assert.ok(reopened.ctl, 'a reopened saving pane still owns later read-only checks');
  assert.equal(diskCheck.signal, reopened.ctl.signal);
  reopened.dispose();
  assert.equal(diskCheck.signal.aborted, true);
  diskCheck.reject(new DOMException('cancelled', 'AbortError')); await flush();
});

const openPdf = f => f.view.openFileView({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/report.pdf' });
async function holdPdf(f, text) {
  const header = deferred(), blob = new Blob([text]);
  let started = false;
  blob.slice = () => ({ text: () => { started = true; return header.promise; } });
  downloads(f).at(-1).resolve({ ok: true, blob: async () => blob }); await flush();
  assert.equal(started, true, 'the real PDF loader reached the last async header read');
  return header;
}
const pdfURL = p => p.body.querySelector('iframe')?.getAttribute('src');

for (const fail of [false, true]) test(`PDF reload A→B→A: old signature ${fail ? 'failure' : 'success'} leaves latest content and URL intact`, async () => {
  const f = await fixture({ realPanes: true }), p = openPdf(f);
  const first = await holdPdf(f, '%PDF-1.7 old-A');
  const secondLoad = p.load(), second = await holdPdf(f, '%PDF-1.7 B');
  const latestLoad = p.load(), latest = await holdPdf(f, '%PDF-1.7 latest-A');
  latest.resolve('%PDF-'); assert.equal(await latestLoad, true);
  const url = pdfURL(p);
  if (fail) { first.reject(new Error('OLD_SIGNATURE')); second.reject(new Error('OLD_SIGNATURE')); }
  else { first.resolve('%PDF-'); second.resolve('%PDF-'); }
  await flush(); assert.equal(await secondLoad, false);
  assert.equal(pdfURL(p), url); assert.equal(f.urls.length, 1);
  assert.equal(await f.urls[0].blob.text(), '%PDF-1.7 latest-A');
  assert.equal(p.statusEl.textContent.includes('OLD_SIGNATURE'), false);
  p.dispose(); assert.deepEqual(f.revoked, [url]);
});

test('PDF host A→B→A: disposed old panes cannot create URLs after the final pane loads', async () => {
  const f = await fixture({ realPanes: true });
  const a = openPdf(f), first = await holdPdf(f, '%PDF-1.7 old-host-A');
  f.navigate({ host: 'host-b' });
  const b = openPdf(f), second = await holdPdf(f, '%PDF-1.7 host-B');
  f.navigate({ host: 'host-a' });
  const latest = openPdf(f), finalHeader = await holdPdf(f, '%PDF-1.7 latest-host-A');
  finalHeader.resolve('%PDF-'); await flush();
  const url = pdfURL(latest);
  second.resolve('%PDF-'); first.resolve('%PDF-'); await flush();
  assert.equal(a.disposed, true); assert.equal(b.disposed, true);
  assert.equal(pdfURL(a), undefined); assert.equal(pdfURL(b), undefined);
  assert.equal(pdfURL(latest), url); assert.equal(f.urls.length, 1);
  assert.equal(await f.urls[0].blob.text(), '%PDF-1.7 latest-host-A');
  latest.dispose(); assert.deepEqual(f.revoked, [url]);
});

test('PDF normal reload revokes the old URL; disposal during its next signature read creates none', async () => {
  const f = await fixture({ realPanes: true }), p = openPdf(f);
  const first = await holdPdf(f, '%PDF-1.7 first'); first.resolve('%PDF-'); await flush();
  const firstURL = pdfURL(p);
  const loading = p.load(), second = await holdPdf(f, '%PDF-1.7 second');
  assert.deepEqual(f.revoked, [firstURL]);
  second.resolve('%PDF-'); assert.equal(await loading, true);
  const secondURL = pdfURL(p);
  const pending = p.load(), third = await holdPdf(f, '%PDF-1.7 disposed');
  p.dispose(); third.resolve('%PDF-'); assert.equal(await pending, false);
  assert.equal(f.urls.length, 2);
  assert.deepEqual(f.revoked, [firstURL, secondURL]);
});

test('latest invalid PDF reports an error and creates no object URL', async () => {
  const f = await fixture({ realPanes: true }), p = openPdf(f);
  const header = await holdPdf(f, 'not a PDF'); header.resolve('wrong'); await flush();
  assert.match(p.statusEl.textContent, /文件不是有效的 PDF/);
  assert.equal(f.urls.length, 0);
});

async function openReadonlyMarkdown(f, sample) {
  const pane = f.view.openFileView({ ws: 'ws-a', path: '/fixture/repo-a/report.md', ctx: 'root:/fixture/repo-a' });
  const markdown = f.reads.find(r => r.kind === 'markdown');
  assert.ok(markdown);
  markdown.reject(Object.assign(new Error('readonly fixture'), { status: 400 }));
  await flush();
  const bytes = new TextEncoder().encode(sample);
  const download = downloads(f)[0];
  assert.ok(download);
  download.resolve({
    ok: true, status: 206,
    arrayBuffer: async () => bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength),
    headers: { get: name => name.toLowerCase() === 'content-range' ? `bytes 0-${bytes.length - 1}/${bytes.length}` : null },
  });
  await flush();
  return pane;
}

test('a same-document line anchor leaves preview and scrolls the selected source line', async () => {
  const f = await fixture({ realPanes: true });
  const sample = Array.from({ length: 30 }, (_, i) => `line ${i + 1}`).join('\n');
  const pane = await openReadonlyMarkdown(f, sample);
  pane.source = false;
  pane.render();
  pane.openTarget({ path: pane.file.path, fragment: 'L12', line: 12 });
  assert.equal(pane.source, true);
  const row = pane.body.querySelector('[data-line="12"]');
  assert.ok(row);
  assert.equal(row.scrolledIntoView, true);
  assert.equal(row.scrollBlock, 'center');
});

test('a line jump from a constructed rich-editor state selects the source position', async () => {
  const f = await fixture({ realPanes: true });
  const pane = await openReadonlyMarkdown(f, 'initial');
  const input = {
    value: Array.from({ length: 20 }, (_, i) => `line ${i + 1}`).join('\n'),
    selection: null, scrollTop: 0,
    setSelectionRange(start, end) { this.selection = [start, end]; },
  };
  Object.assign(pane, { rich: true, source: true, edit: {}, sourceInput: null });
  pane.render = () => { pane.sourceInput = input; };
  pane.jump(7);
  assert.equal(pane.rich, false);
  assert.equal(pane.source, true);
  assert.deepEqual(input.selection, [42, 42]);
  assert.equal(input.scrollTop, 48);
});

const lineBase = Array.from({ length: 20 }, (_, i) => `line ${i + 1}`).join('\n');
const lineSnapshot = (text = lineBase, revision = 'r1') => ({ text, revision });
const lineMarkdownFile = f => ({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/note.md' });

function captureLineTextarea(pane) {
  const replaceChildren = pane.body.replaceChildren;
  pane.body.replaceChildren = function (...nodes) {
    for (const node of nodes) if (node.tagName === 'textarea') node.setSelectionRange = function (start, end) { this.selection = [start, end]; };
    return replaceChildren.apply(this, nodes);
  };
}

function openLineMarkdownPending(f) {
  const pane = f.view.openFileView(lineMarkdownFile(f));
  captureLineTextarea(pane);
  return pane;
}

async function openLoadedLineMarkdown(f) {
  const pane = openLineMarkdownPending(f);
  f.reads.find(r => r.kind === 'markdown').resolve(lineSnapshot());
  await flush();
  return pane;
}

test('an explicit jump before the initial load keeps its source caret', async () => {
  const f = await fixture({ realPanes: true }), pane = openLineMarkdownPending(f);
  pane.jump(7);
  f.reads.find(r => r.kind === 'markdown').resolve(lineSnapshot());
  await flush();
  assert.equal(pane.edit.draft, lineBase);
  assert.equal(!!pane.rich, false);
  assert.equal(pane.source, true);
  assert.equal(pane.sourceInput.value, lineBase);
  assert.deepEqual(pane.sourceInput.selection, [42, 42]);
  assert.equal(pane.sourceInput.scrollTop, 48);
});

test('a dirty explicit jump followed by rich reload preserves the selected mode and draft', async () => {
  const f = await fixture({ realPanes: true }), pane = await openLoadedLineMarkdown(f);
  const dirty = lineBase.replace('line 2', 'line 2 edited 中文');
  pane.setDraft(dirty);
  Object.assign(pane, { rich: true, source: true });
  pane.jump(7);
  const start = dirty.split('\n').slice(0, 6).reduce((n, line) => n + line.length + 1, 0);
  assert.equal(pane.rich, false);
  assert.equal(pane.source, true);
  assert.equal(pane.edit.draft, dirty);
  assert.equal(pane.sourceInput.value, dirty);
  assert.deepEqual(pane.sourceInput.selection, [start, start]);
  assert.equal(pane.sourceInput.scrollTop, 48);

  Object.assign(pane, { rich: true, source: true });
  const renders = [];
  pane.render = () => renders.push({ rich: pane.rich, source: pane.source, draft: pane.edit.draft });
  const loading = pane.load();
  f.reads.filter(r => r.kind === 'markdown').at(-1).resolve(lineSnapshot());
  assert.equal(await loading, true);
  assert.equal(pane.rich, true);
  assert.equal(pane.source, true);
  assert.equal(pane.edit.draft, dirty);
  assert.equal(pane.edit.dirty, true);
  assert.equal(pane.text, dirty);
  assert.deepEqual(renders, [{ rich: true, source: true, draft: dirty }]);
});

test('a pending jump followed by a rich selection keeps rich through the initial load', async () => {
  const f = await fixture({ realPanes: true }), pane = openLineMarkdownPending(f);
  pane.jump(7);
  Object.assign(pane, { rich: true, source: true });
  const renders = [];
  pane.render = () => renders.push({ rich: pane.rich, source: pane.source });
  f.reads.find(r => r.kind === 'markdown').resolve(lineSnapshot());
  await flush();
  assert.equal(pane.edit.draft, lineBase);
  assert.equal(pane.rich, true);
  assert.equal(pane.source, true);
  assert.deepEqual(renders, [{ rich: true, source: true }]);
});

test('disposed text preview still drops its late range response', async () => {
  const f = await fixture({ realPanes: true });
  const p = f.view.openFileView({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/sample.txt' });
  const read = downloads(f)[0]; p.dispose();
  read.resolve({ ok: true, headers: new Headers(), arrayBuffer: async () => new TextEncoder().encode('OLD TEXT').buffer }); await flush();
  assert.equal(read.init.signal.aborted, true); assert.equal(p.text, '');
});

const snapshot = (text, revision) => ({ text, revision });
const markdownFile = f => ({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/note.md' });
const saves = f => f.reads.filter(r => r.kind === 'save');
function openMarkdown(f, text = 'base', revision = 'r1') {
  const pane = f.view.openFileView(markdownFile(f));
  pane.edit = new MarkdownEditModel(snapshot(text, revision));
  pane.applySourceInput = applySourceInput; pane.updateEditUI();
  return pane;
}

for (const outcome of ['success', 'failure']) test(`Markdown save: reopened pane receives late ${outcome}, keeps newer edits and can retry`, async () => {
  const f = await fixture({ realPanes: true }), first = openMarkdown(f);
  first.setDraft('first');
  const saving = first.save(), request = saves(f)[0];
  f.navigate({ host: 'host-b' }); f.navigate({ host: 'host-a' });
  const reopened = f.view.openFileView(markdownFile(f));
  assert.equal(reopened.edit, first.edit);
  assert.equal(reopened.saveButton.disabled, true);
  reopened.setDraft('second');
  const disposedStatus = first.statusEl.textContent;
  if (outcome === 'success') request.resolve(snapshot('first', 'r2'));
  else request.reject(new Error('late EACCES fixture'));
  assert.equal(await saving, false);
  assert.equal(first.disposed, true);
  assert.equal(first.statusEl.textContent, disposedStatus, 'disposed DOM stays untouched');
  assert.equal(reopened.edit.draft, 'second');
  assert.equal(reopened.edit.dirty, true);
  assert.equal(reopened.edit.saving, null);
  assert.equal(reopened.saveButton.disabled, false);
  assert.equal(reopened.saveButton.textContent, '保存');
  assert.match(reopened.label(), /\*$/);
  assert.doesNotMatch(reopened.statusEl.textContent, /保存中/);
  if (outcome === 'failure') {
    assert.match(reopened.statusEl.textContent, /保存失败：late EACCES fixture；草稿已保留/);
    reopened.checkChanged();
    f.reads.filter(r => r.kind === 'markdown').at(-1).resolve(snapshot('base', 'r1'));
    await flush();
    assert.match(reopened.statusEl.textContent, /保存失败：late EACCES fixture；草稿已保留/);
    assert.equal(reopened.saveButton.disabled, false);
  }
  // A second navigation proves settlement retained the newer parked draft.
  f.navigate({ host: 'host-b' }); f.navigate({ host: 'host-a' });
  const retryPane = f.view.openFileView(markdownFile(f));
  assert.equal(retryPane.edit, first.edit);
  assert.equal(retryPane.edit.draft, 'second');
  const retry = retryPane.save(), retried = saves(f)[1];
  assert.equal(retried.hostID, 'host-a'); assert.equal(retried.ws, 'ws-a');
  assert.equal(retried.path, markdownFile(f).path); assert.equal(retried.text, 'second');
  assert.equal(retried.revision, outcome === 'success' ? 'r2' : 'r1');
  retried.resolve(snapshot('second', 'r3'));
  assert.equal(await retry, true);
  assert.equal(retryPane.edit.dirty, false);
  assert.equal(retryPane.saveButton.disabled, true);
  assert.match(retryPane.statusEl.textContent, /已保存/);
  assert.doesNotMatch(retryPane.statusEl.textContent, /保存失败|EACCES|保存中/);
});

for (const outcome of ['success', 'failure']) test(`Markdown save: late host-A ${outcome} leaves the same-path host-B draft and notice intact`, async () => {
  const f = await fixture({ realPanes: true }), a = openMarkdown(f, 'base A', 'a1');
  a.setDraft('A draft');
  const saving = a.save(), request = saves(f)[0];
  f.navigate({ host: 'host-b' });
  const b = openMarkdown(f, 'base B', 'b1'); b.setDraft('B draft');
  const status = b.statusEl.textContent;
  if (outcome === 'success') request.resolve(snapshot('A draft', 'a2'));
  else request.reject(new Error('host-A EACCES fixture'));
  assert.equal(await saving, outcome === 'success');
  assert.equal(request.hostID, 'host-a');
  assert.notEqual(a.draftKey, b.draftKey); assert.notEqual(a.edit, b.edit);
  assert.equal(b.edit.base.revision, 'b1'); assert.equal(b.edit.draft, 'B draft');
  assert.equal(b.edit.dirty, true); assert.equal(b.edit.saving, null);
  assert.equal(b.saveButton.disabled, false); assert.match(b.label(), /\*$/);
  assert.equal(b.statusEl.textContent, status);
});

for (const outcome of ['success', 'failure']) test(`Markdown save: late ${outcome} cannot notify or clear a replacement model at the same draft key`, async () => {
  const f = await fixture({ realPanes: true }), first = openMarkdown(f);
  first.setDraft('first');
  const saving = first.save(), request = saves(f)[0];
  // Explicit final disposal removes the old parked model, unlike navigation.
  first.dispose({ closed: true });
  f.navigate({ host: 'host-b' }); f.navigate({ host: 'host-a' });
  const replacement = openMarkdown(f, 'replacement base', 'replacement-r1');
  replacement.setDraft('replacement draft');
  assert.equal(replacement.draftKey, first.draftKey); assert.notEqual(replacement.edit, first.edit);
  const status = replacement.statusEl.textContent;
  if (outcome === 'success') request.resolve(snapshot('first', 'r2'));
  else request.reject(new Error('old-model EACCES'));
  assert.equal(await saving, outcome === 'success');
  assert.equal(replacement.statusEl.textContent, status);
  assert.equal(replacement.saveButton.disabled, false);
  f.navigate({ host: 'host-b' }); f.navigate({ host: 'host-a' });
  const reopened = f.view.openFileView(markdownFile(f));
  assert.equal(reopened.edit, replacement.edit);
  assert.equal(reopened.edit.base.revision, 'replacement-r1');
  assert.equal(reopened.edit.draft, 'replacement draft'); assert.equal(reopened.edit.dirty, true);
});

test('Markdown save: a reopened pane with no later edit becomes clean and refreshes its tab', async () => {
  const f = await fixture({ realPanes: true }), first = openMarkdown(f);
  first.setDraft('first');
  const saving = first.save();
  f.navigate({ ws: 'ws-b' }); f.navigate({ ws: 'ws-a' });
  const reopened = f.view.openFileView(markdownFile(f));
  let dirtyEvents = 0; f.bus.on('file-dirty', () => dirtyEvents++);
  saves(f)[0].resolve(snapshot('first', 'r2'));
  assert.equal(await saving, true);
  assert.equal(reopened.edit, first.edit); assert.equal(reopened.edit.dirty, false);
  assert.equal(reopened.saveButton.disabled, true); assert.equal(reopened.saveButton.textContent, '保存');
  assert.doesNotMatch(reopened.label(), /\*$/); assert.equal(dirtyEvents, 1);
  assert.match(reopened.statusEl.textContent, /已保存.*已与磁盘同步/);
});

test('Markdown save: repeated failure reports the current error and a successful retry clears it', async () => {
  const f = await fixture({ realPanes: true }), first = openMarkdown(f);
  first.setDraft('first');
  const saving = first.save();
  f.navigate({ host: 'host-b' }); f.navigate({ host: 'host-a' });
  const reopened = f.view.openFileView(markdownFile(f));
  saves(f)[0].reject(new Error('first EACCES'));
  assert.equal(await saving, false);
  assert.match(reopened.statusEl.textContent, /保存失败：first EACCES；草稿已保留/);
  const retry = reopened.save();
  assert.match(reopened.statusEl.textContent, /保存中/);
  assert.doesNotMatch(reopened.statusEl.textContent, /first EACCES/);
  saves(f)[1].reject(new Error('second ENOSPC'));
  assert.equal(await retry, false);
  assert.match(reopened.statusEl.textContent, /保存失败：second ENOSPC；草稿已保留/);
  assert.doesNotMatch(reopened.statusEl.textContent, /first EACCES/);
  assert.equal(reopened.saveButton.disabled, false);
  assert.equal(reopened.edit.draft, 'first');
  const final = reopened.save(); saves(f)[2].resolve(snapshot('first', 'r2'));
  assert.equal(await final, true);
  assert.doesNotMatch(reopened.statusEl.textContent, /保存失败|ENOSPC|EACCES|保存中/);
});

async function checkMarkdown(f, pane, text = 'base', revision = 'r1') {
  pane.checkChanged();
  f.reads.filter(r => r.kind === 'markdown').at(-1).resolve(snapshot(text, revision));
  await flush();
}
function reopenMarkdown(f) {
  f.navigate({ host: 'host-b' }); f.navigate({ host: 'host-a' });
  return f.view.openFileView(markdownFile(f));
}

test('Markdown save: parked failure without a live pane survives reopening and a newer retry', async () => {
  const f = await fixture({ realPanes: true }), first = openMarkdown(f);
  first.setDraft('first');
  const saving = first.save();
  f.navigate({ host: 'host-b' });
  assert.equal(f.panes.some(p => p.edit === first.edit && !p.disposed), false);
  saves(f)[0].reject(new Error('away EACCES'));
  assert.equal(await saving, false);
  f.navigate({ host: 'host-a' });
  const reopened = f.view.openFileView(markdownFile(f));
  assert.equal(reopened.edit, first.edit); assert.equal(reopened.edit.draft, 'first');
  assert.equal(reopened.edit.dirty, true); assert.equal(reopened.edit.saving, null);
  await checkMarkdown(f, reopened);
  assert.match(reopened.statusEl.textContent, /保存失败：away EACCES；草稿已保留/);
  assert.equal(reopened.saveButton.disabled, false);

  const retry = reopened.save();
  const pending = reopenMarkdown(f);
  assert.equal(pending.edit, first.edit);
  assert.match(pending.statusEl.textContent, /保存中/);
  assert.doesNotMatch(pending.statusEl.textContent, /away EACCES/);
  saves(f)[1].reject(new Error('retry ENOSPC'));
  assert.equal(await retry, false);
  const failedAgain = reopenMarkdown(f);
  await checkMarkdown(f, failedAgain);
  assert.match(failedAgain.statusEl.textContent, /保存失败：retry ENOSPC；草稿已保留/);
  assert.doesNotMatch(failedAgain.statusEl.textContent, /away EACCES/);

  const finalSave = failedAgain.save(); failedAgain.setDraft('second');
  saves(f)[2].resolve(snapshot('first', 'r2'));
  assert.equal(await finalSave, false, 'the edit during the successful retry remains dirty');
  const afterSuccess = reopenMarkdown(f);
  await checkMarkdown(f, afterSuccess, 'first', 'r2');
  assert.equal(afterSuccess.edit, first.edit); assert.equal(afterSuccess.edit.draft, 'second');
  assert.equal(afterSuccess.edit.dirty, true); assert.equal(afterSuccess.saveButton.disabled, false);
  assert.match(afterSuccess.statusEl.textContent, /已保存/);
  assert.doesNotMatch(afterSuccess.statusEl.textContent, /保存失败|EACCES|ENOSPC|保存中/);
});

test('Markdown save: parked failure already shown survives navigation until a new edit clears it', async () => {
  const f = await fixture({ realPanes: true }), first = openMarkdown(f);
  first.setDraft('first');
  const saving = first.save();
  saves(f)[0].reject(new Error('shown ENOSPC'));
  assert.equal(await saving, false);
  assert.match(first.statusEl.textContent, /保存失败：shown ENOSPC；草稿已保留/);
  const reopened = reopenMarkdown(f);
  await checkMarkdown(f, reopened);
  assert.equal(reopened.edit, first.edit); assert.equal(reopened.edit.draft, 'first');
  assert.equal(reopened.edit.dirty, true); assert.equal(reopened.saveButton.disabled, false);
  assert.match(reopened.statusEl.textContent, /保存失败：shown ENOSPC；草稿已保留/);

  reopened.setDraft('edited after failure');
  assert.doesNotMatch(reopened.statusEl.textContent, /保存失败|ENOSPC/);
  const edited = reopenMarkdown(f);
  await checkMarkdown(f, edited);
  assert.equal(edited.edit, first.edit); assert.equal(edited.edit.draft, 'edited after failure');
  assert.equal(edited.edit.dirty, true); assert.equal(edited.saveButton.disabled, false);
  assert.doesNotMatch(edited.statusEl.textContent, /保存失败|ENOSPC/);
});

const TEXT_MAX_BYTES = 1 << 20;
const openText = f => f.view.openFileView({ hostID: f.hostID(), ws: f.app.wsId, ctx: f.app.ui.ctx, path: '/fixture/repo-a/preview.txt' });
function resolveText(f, bytes, total = bytes.length) {
  const read = downloads(f).at(-1), partial = bytes.length < total;
  read.resolve({ ok: true, status: partial ? 206 : 200, headers: new Headers(partial ? {
    'Content-Range': `bytes 0-${bytes.length - 1}/${total}`,
  } : {}), arrayBuffer: async () => bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength) });
  return read;
}
async function disposeText(f, p) {
  p.dispose({ closed: true });
  for (const stat of f.reads.filter(r => r.kind === 'stat')) stat.resolve({ size: 1, mtime: 1 });
  await flush();
}

test('single-line text preview preserves its bounded prefix and truncation status', async () => {
  const f = await fixture({ realPanes: true }), p = openText(f);
  const text = 'VISIBLE_PREFIX_' + 'x'.repeat(TEXT_MAX_BYTES - 15), head = new TextEncoder().encode(text);
  const read = resolveText(f, head, TEXT_MAX_BYTES + 64); await flush();
  assert.equal(read.init.headers.Range, `bytes=0-${TEXT_MAX_BYTES - 1}`);
  assert.equal(head.length, TEXT_MAX_BYTES);
  assert.equal(p.text, text);
  assert.equal(p.body.querySelector('code').textContent, text);
  assert.equal(p.partial, true);
  assert.match(p.statusEl.textContent, /显示文件开头部分/);
  await disposeText(f, p);
});

test('single-line text preview omits a UTF-8 character cut by the byte limit', async () => {
  const f = await fixture({ realPanes: true }), p = openText(f);
  const prefix = '可见前缀_', padding = TEXT_MAX_BYTES - new TextEncoder().encode(prefix).length - 2;
  const text = prefix + 'x'.repeat(padding), encoded = new TextEncoder().encode(text), head = new Uint8Array(TEXT_MAX_BYTES);
  head.set(encoded); head.set(new TextEncoder().encode('界').slice(0, 2), encoded.length);
  resolveText(f, head, TEXT_MAX_BYTES + 1); await flush();
  assert.equal(p.text, text);
  assert.equal(p.text.endsWith('�'), false);
  assert.equal(p.partial, true);
  await disposeText(f, p);
});

test('complete ordinary multiline text preview remains unchanged', async () => {
  const f = await fixture({ realPanes: true }), p = openText(f);
  const text = 'first line\n第二行\nthird line';
  resolveText(f, new TextEncoder().encode(text)); await flush();
  assert.equal(p.text, text);
  assert.equal(p.partial, false);
  assert.equal(p.statusEl.textContent, '');
  await disposeText(f, p);
});
