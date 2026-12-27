// Offline UI regressions against the production explorer and FilePane.
// Requests deliberately deliver late results even after cancellation.
import test from 'node:test';
import assert from 'node:assert/strict';
import { fixture, initialTree, entry, flush } from './support/file-browser-fixture.mjs';

const trees = f => f.reads.filter(r => r.kind === 'tree');
const searches = f => f.reads.filter(r => r.kind === 'search');
const rows = f => f.list.querySelectorAll('.files-row');
const subdir = '/fixture/repo-a/sub';
const settleOld = (read, fail) => fail
  ? read.reject(new Error('OLD_DIRECTORY_FAILURE'))
  : read.resolve({ items: [entry(read.path + '/old.txt')], truncated: true });

for (const completed of [false, true]) test(`a truncated directory reply preserves the ${completed ? 'completed' : 'pending'} search status`, async () => {
  const f = await fixture();
  await initialTree(f);
  f.root.querySelector('[aria-label="刷新文件列表"]').click();
  const directory = trees(f).at(-1);
  f.search.input('latest'); f.tick(200);
  if (completed) {
    searches(f)[0].resolve({ items: [entry('/fixture/repo-a/latest.txt')], truncated: true });
    await flush();
  }
  const hint = f.hint.textContent, contents = f.list.textContent;
  const items = Array.from({ length: 2000 }, (_, i) => entry(`/fixture/repo-a/item-${i}.txt`));
  directory.resolve({ items, truncated: true }); await flush();
  assert.equal(f.hint.textContent, hint, 'a directory status cannot replace the current search status');
  assert.equal(f.list.textContent, contents);
  f.search.input(''); await flush();
  assert.equal(rows(f).length, 2000, 'the bounded directory result remains available in its own view');
  assert.equal(trees(f).length, 2, 'returning to the tree uses the completed directory cache');
});

for (const move of ['host', 'workspace', 'context', 'root selector', 'refresh']) test(`${move} aborts the superseded directory request`, async () => {
  const f = await fixture();
  f.app.ws.roots.push({ path: '/fixture/repo-b' });
  if (move === 'root selector') {
    f.app.ws.tasks = [{ name: 'both', roots: ['/fixture/repo-a', '/fixture/repo-b'] }];
    f.app.ui.ctx = 'task:both';
  }
  f.explorer.renderFiles();
  const old = trees(f)[0];
  assert.ok(old.signal, 'directory reads use the existing API cancellation argument');
  if (move === 'host') f.navigate({ host: 'host-b' });
  if (move === 'workspace') f.navigate({ ws: 'ws-b' });
  if (move === 'context') { f.app.ui.ctx = 'root:/fixture/repo-b'; f.bus.emit('context'); }
  if (move === 'root selector') {
    const select = f.root.querySelector('.files-root'); select.value = '/fixture/repo-b'; select.fire('change');
  }
  if (move === 'refresh') f.root.querySelector('[aria-label="刷新文件列表"]').click();
  assert.equal(old.signal.aborted, true);
  const current = trees(f).at(-1);
  assert.notEqual(current, old); assert.equal(current.signal.aborted, false);
  settleOld(old, true); await flush();
  current.resolve({ items: [entry(current.path + '/current.txt')] }); await flush();
  assert.deepEqual(rows(f).map(row => row.dataset.path), [current.path + '/current.txt']);
  assert.doesNotMatch(f.hint.textContent + f.list.textContent, /OLD_DIRECTORY_FAILURE/);
});

for (const panel of ['none', 'history']) for (const fail of [false, true]) test(`${panel}: closing during a root read drops its late ${fail ? 'failure' : 'success'} and resumes once`, async () => {
  const f = await fixture(); f.explorer.renderFiles();
  const old = trees(f)[0];
  const contents = f.list.textContent;
  f.explorer.setRightPanel(panel);
  assert.equal(old.signal?.aborted, true, 'closing the panel cancels its directory transport');
  f.explorer.renderFiles();
  assert.equal(trees(f).length, 1, 'hidden rendering starts no directory read');
  f.explorer.setRightPanel('files');
  assert.equal(trees(f).length, 2, 'show retries the interrupted root exactly once');
  const current = trees(f)[1];
  settleOld(old, fail); await flush();
  assert.equal(f.list.textContent, contents, 'the obsolete finally cannot replace or finish the current read');
  assert.equal(f.hint.textContent, '');
  f.explorer.renderFiles(); assert.equal(trees(f).length, 2);
  current.resolve({ items: [entry('/fixture/repo-a/current.txt')] }); await flush();
  assert.deepEqual(rows(f).map(row => row.dataset.path), ['/fixture/repo-a/current.txt']);
});

for (const fail of [false, true]) test(`closing an expanding directory preserves cached parents and drops its late ${fail ? 'failure' : 'success'}`, async () => {
  const f = await fixture(); await initialTree(f, [entry(subdir, { dir: true })]);
  rows(f)[0].click();
  const old = trees(f)[1];
  f.explorer.setRightPanel('none');
  assert.equal(old.signal?.aborted, true);
  assert.equal(f.app.settings.rightPanel, 'none');
  f.explorer.setRightPanel('files');
  assert.equal(trees(f).length, 3, 'only the interrupted child is read again');
  assert.equal(trees(f)[2].path, subdir);
  assert.equal(rows(f)[0].getAttribute('aria-expanded'), 'true');
  const current = trees(f)[2];
  current.resolve({ items: [entry(subdir + '/current.txt')] }); await flush();
  const currentRow = rows(f)[1];
  settleOld(old, fail); await flush();
  assert.equal(rows(f)[1], currentRow, 'an obsolete completion does not repaint the current tree');
  assert.equal(f.hint.textContent, '');
  assert.doesNotMatch(f.list.textContent, /OLD_DIRECTORY_FAILURE|old.txt|读取中/);
  rows(f)[0].click(); rows(f)[0].click(); await flush();
  assert.equal(trees(f).length, 3, 'collapse and reopen reuse the completed child cache');
});

test('closing a pending reveal stops its remaining directory chain', async () => {
  const f = await fixture(); await initialTree(f);
  f.bus.emit('files-reveal', { hostID: 'host-a', ws: 'ws-a', ctx: f.app.ui.ctx, path: subdir + '/target.txt' });
  const old = trees(f).at(-1), count = trees(f).length;
  f.explorer.setRightPanel('none');
  assert.equal(old.signal?.aborted, true);
  f.explorer.setRightPanel('files');
  const current = trees(f).at(-1);
  settleOld(old, false); await flush();
  assert.equal(trees(f).length, count + 1, 'a closed reveal cannot restart its old path after show');
  current.resolve({ items: [entry('/fixture/repo-a/current.txt')] }); await flush();
  assert.equal(trees(f).length, count + 1);
  assert.deepEqual(rows(f).map(row => row.dataset.path), ['/fixture/repo-a/current.txt']);
});

test('completed trees survive repeated hide/show without reads, row replacement or extra bus listeners', async () => {
  const f = await fixture();
  await initialTree(f, Array.from({ length: 2000 }, (_, i) => entry(`/fixture/repo-a/item-${i}.txt`)));
  const firstRow = rows(f)[0], listeners = [...f.bus.m.values()].reduce((n, set) => n + set.size, 0);
  for (let i = 0; i < 20; i++) { f.explorer.setRightPanel('none'); f.explorer.setRightPanel('files'); }
  assert.equal(trees(f).length, 1); assert.equal(rows(f).length, 2000); assert.equal(rows(f)[0], firstRow);
  assert.equal([...f.bus.m.values()].reduce((n, set) => n + set.size, 0), listeners);
});

test('canceling a background directory preserves a completed search across hide/show', async () => {
  const f = await fixture(); f.explorer.renderFiles();
  const old = trees(f)[0];
  f.search.input('latest'); f.tick(200);
  searches(f)[0].resolve({ items: [entry('/fixture/repo-a/latest.txt')] }); await flush();
  const hit = f.list.querySelector('.files-hit'), hint = f.hint.textContent;
  f.explorer.setRightPanel('none'); f.explorer.setRightPanel('files');
  assert.equal(searches(f).length, 1, 'canceling a tree read does not refetch a completed search');
  assert.equal(f.list.querySelector('.files-hit'), hit); assert.equal(f.hint.textContent, hint);
  assert.equal(old.signal?.aborted, true);
  f.search.input(''); await flush();
  assert.equal(trees(f).length, 2, 'the canceled directory resumes when the user returns to the tree');
  trees(f)[1].resolve({ items: [entry('/fixture/repo-a/current.txt')] }); await flush();
  settleOld(old, false); await flush();
  assert.deepEqual(rows(f).map(row => row.dataset.path), ['/fixture/repo-a/current.txt']);
});

test('repeated file pane closes release polling and drop pending reads without accumulating listeners', async () => {
  const f = await fixture({ realPanes: true });
  const listeners = [...f.bus.m.values()].reduce((n, set) => n + set.size, 0);
  for (let i = 0; i < 20; i++) {
    const pane = f.view.openFileView({ hostID: 'host-a', ws: 'ws-a', ctx: f.app.ui.ctx, path: '/fixture/repo-a/probe.txt' });
    const read = f.reads.filter(r => r.kind === 'download').at(-1);
    assert.equal(f.intervals.size, 1);
    pane.find.input('probe');
    f.panes.pop().dispose({ closed: true });
    assert.equal(f.intervals.size, 0); assert.equal(read.init.signal.aborted, true);
    const contents = pane.body.textContent;
    read.resolve({ ok: true, status: 200, headers: new Headers(), arrayBuffer: async () => new TextEncoder().encode('probe').buffer });
    f.tick(120); await flush();
    assert.equal(pane.body.textContent, contents, 'a disposed pane ignores both late reads and its queued find debounce');
    assert.equal(f.timers.size, 0);
  }
  assert.equal([...f.bus.m.values()].reduce((n, set) => n + set.size, 0), listeners);
});

for (const fail of [false, true]) test(`F1: cached refresh resumes once and isolates stale ${fail ? 'failure' : 'success'} and finally across repeated closes`, async () => {
  const f = await fixture(); await initialTree(f);
  const completed = trees(f)[0], cachedPath = rows(f)[0].dataset.path;
  f.root.querySelector('[aria-label="刷新文件列表"]').click();
  const old = trees(f)[1];
  f.explorer.setRightPanel(fail ? 'history' : 'none');
  assert.equal(old.signal.aborted, true); assert.equal(completed.signal.aborted, false);
  f.explorer.setRightPanel('files');
  assert.equal(trees(f).length, 3, 'show resumes the interrupted explicit refresh despite the completed root cache');
  const resumed = trees(f)[2];
  assert.deepEqual(rows(f).map(row => row.dataset.path), [cachedPath]);
  f.search.input(''); await flush(); f.explorer.renderFiles();
  assert.equal(trees(f).length, 3, 'repeated tree rendering joins the in-flight explicit refresh');
  settleOld(old, fail); await flush();
  assert.deepEqual(rows(f).map(row => row.dataset.path), [cachedPath]);
  assert.equal(f.hint.textContent, '');
  f.explorer.setRightPanel('none');
  assert.equal(resumed.signal.aborted, true, 'the same-path replacement remains tracked after the old finally');
  f.explorer.setRightPanel('files');
  assert.equal(trees(f).length, 4, 'the next show still restores the canceled explicit refresh exactly once');
  settleOld(resumed, !fail); await flush();
  const current = trees(f)[3], currentPath = current.path + '/current.txt';
  assert.deepEqual(rows(f).map(row => row.dataset.path), [cachedPath]);
  current.resolve({ items: [entry(currentPath)] }); await flush();
  assert.deepEqual(rows(f).map(row => row.dataset.path), [currentPath]);
  f.explorer.setRightPanel('none'); f.explorer.setRightPanel('files');
  assert.equal(trees(f).length, 4, 'a completed explicit refresh clears the retry intent');
  assert.equal(current.signal.aborted, false); assert.equal(f.hint.textContent, '');
});

test('F1: current resumed refresh failure keeps the cache and manual retry without automatic rereads', async () => {
  const f = await fixture(); await initialTree(f);
  const cachedPath = rows(f)[0].dataset.path;
  f.root.querySelector('[aria-label="刷新文件列表"]').click();
  f.explorer.setRightPanel('none'); f.explorer.setRightPanel('files');
  assert.equal(trees(f).length, 3);
  trees(f)[2].reject(new Error('CURRENT_REFRESH_FAILURE')); await flush();
  assert.deepEqual(rows(f).map(row => row.dataset.path), [cachedPath]);
  assert.match(f.hint.textContent, /刷新失败：CURRENT_REFRESH_FAILURE/);
  f.explorer.setRightPanel('none'); f.explorer.setRightPanel('files');
  assert.equal(trees(f).length, 3, 'a current failure ends this intent and stays available for manual retry');
  f.root.querySelector('[aria-label="刷新文件列表"]').click();
  assert.equal(trees(f).length, 4);
  trees(f)[3].resolve({ items: [entry('/fixture/repo-a/current.txt')] }); await flush();
  assert.deepEqual(rows(f).map(row => row.dataset.path), ['/fixture/repo-a/current.txt']);
  assert.equal(f.hint.textContent, '');
});

test('F1: a canceled explicit refresh waits behind a completed search and preserves short-query status on resume', async () => {
  const f = await fixture(); await initialTree(f);
  f.root.querySelector('[aria-label="刷新文件列表"]').click();
  const old = trees(f)[1];
  f.search.input('latest'); f.tick(200);
  searches(f)[0].resolve({ items: [entry('/fixture/repo-a/latest.txt')] }); await flush();
  const hit = f.list.querySelector('.files-hit'), hint = f.hint.textContent;
  f.explorer.setRightPanel('none'); f.explorer.setRightPanel('files');
  assert.equal(old.signal.aborted, true); assert.equal(trees(f).length, 2);
  assert.equal(searches(f).length, 1); assert.equal(f.list.querySelector('.files-hit'), hit); assert.equal(f.hint.textContent, hint);
  f.search.input(''); await flush();
  assert.equal(trees(f).length, 3, 'returning to the tree restores the pending explicit refresh');
  settleOld(old, false); await flush();
  assert.equal(f.hint.textContent, '');
  f.root.querySelector('.files-mode').querySelectorAll('button')[1].click();
  assert.equal(trees(f).length, 3, 'mode changes also join the same root read');
  f.search.input('x'); f.tick(200);
  assert.equal(searches(f).length, 1); assert.match(f.hint.textContent, /输入至少 2 个字符/);
  const shortHint = f.hint.textContent;
  trees(f)[2].resolve({ items: [entry('/fixture/repo-a/current.txt')], truncated: true }); await flush();
  assert.equal(f.hint.textContent, shortHint);
  f.search.input(''); await flush();
  assert.equal(trees(f).length, 3, 'the successful resumed read clears the pending intent even under a search');
  assert.deepEqual(rows(f).map(row => row.dataset.path), ['/fixture/repo-a/current.txt']);
});

test('PERF-03: refreshFiles does not duplicate tree paints on fetch or cache hit', async () => {
  const f = await fixture();
  let paints = 0;
  const orig = f.list.replaceChildren.bind(f.list);
  f.list.replaceChildren = (...nodes) => {
    if (nodes.length) paints++;
    return orig(...nodes);
  };
  f.explorer.renderFiles();
  assert.equal(paints, 1, 'initial loading state paints once');
  trees(f)[0].resolve({ items: [entry('/fixture/repo-a/a.txt')] });
  await flush();
  assert.equal(paints, 2, 'completed root fetch paints once in finally, with no post-await duplicate');
  // Switching search mode with empty query calls refreshFiles() on a cached root.
  f.root.querySelector('.files-mode').querySelectorAll('button')[1].click();
  await flush();
  assert.equal(paints, 3, 'cached refreshFiles paints once, with no post-await duplicate');
});

test('PERF-03: multi-level files-reveal paints the tree once after all directories resolve', async () => {
  const f = await fixture();
  await initialTree(f, [entry('/fixture/repo-a/a', { dir: true })]);
  let treePaints = 0;
  const orig = f.list.replaceChildren.bind(f.list);
  f.list.replaceChildren = (...nodes) => {
    if (nodes.length) treePaints++;
    return orig(...nodes);
  };
  const target = '/fixture/repo-a/a/b/c.txt';
  f.bus.emit('files-reveal', { hostID: 'host-a', ws: 'ws-a', ctx: f.app.ui.ctx, path: target });
  // root read
  trees(f).at(-1).resolve({ items: [entry('/fixture/repo-a/a', { dir: true })] });
  await flush();
  assert.equal(treePaints, 0, 'root read during files-reveal does not paint yet');
  // /a read
  trees(f).at(-1).resolve({ items: [entry('/fixture/repo-a/a/b', { dir: true })] });
  await flush();
  assert.equal(treePaints, 0, 'intermediate directory /a does not paint yet');
  // /a/b read
  trees(f).at(-1).resolve({ items: [entry(target)] });
  await flush();
  assert.ok(!trees(f).some(read => read.path === target), 'a source file is never requested as a directory');
  assert.equal(treePaints, 1, 'files-reveal paints the tree exactly once at the end');
  const leaf = f.list.querySelector(`[data-path="${target}"]`);
  assert.ok(leaf);
  assert.equal(leaf.scrolledIntoView, true);
});

test('PERF-03: renderFiles caches rootSelect options and handles empty roots on first render', async () => {
  const f = await fixture();
  const select = f.root.querySelector('.files-root');
  let rebuilds = 0;
  const orig = select.replaceChildren.bind(select);
  select.replaceChildren = (...nodes) => { rebuilds++; return orig(...nodes); };

  f.explorer.renderFiles();
  assert.equal(rebuilds, 1);
  for (let i = 0; i < 5; i++) f.explorer.renderFiles();
  assert.equal(rebuilds, 1, 'unchanged roots do not rebuild rootSelect options');

  f.app.ws.roots.push({ path: '/fixture/repo-b' });
  f.app.ws.tasks = [{ name: 'both', roots: ['/fixture/repo-a', '/fixture/repo-b'] }];
  f.app.ui.ctx = 'task:both';
  f.explorer.renderFiles();
  assert.equal(rebuilds, 2, 'changed roots rebuild rootSelect options once');
  assert.equal(select.querySelectorAll('option').length, 2);

  // During host handoff there is no workspace between the two catalogs.
  f.app.wsId = null;
  f.app.ui.ctx = null;
  f.explorer.renderFiles();
  assert.equal(select.querySelectorAll('option').length, 0);

  // Empty roots on a fresh explorer still clears rootSelect (lastRootsKey initialized to null).
  const fEmpty = await fixture();
  const emptySelect = fEmpty.root.querySelector('.files-root');
  let emptyRebuilds = 0;
  const origEmpty = emptySelect.replaceChildren.bind(emptySelect);
  emptySelect.replaceChildren = (...nodes) => { emptyRebuilds++; return origEmpty(...nodes); };
  fEmpty.app.ws.roots = [];
  fEmpty.app.ui.ctx = null;
  fEmpty.explorer.renderFiles();
  assert.equal(emptyRebuilds, 1);
  fEmpty.explorer.renderFiles();
  assert.equal(emptyRebuilds, 1);
});

test('the file tree remembers each task’s checkout without changing its launch directory', async () => {
  const f = await fixture();
  const a = '/fixture/repo-a', b = '/fixture/repo-b';
  f.app.ws.roots.push({ path: b });
  f.app.ws.tasks = ['one', 'two'].map(name => ({ name, roots: [a, b] }));
  const state = f.app.ui.contexts;
  state['task:one'] = { lastRoot: b };
  f.navigate({ ctx: 'task:one' });
  const select = f.root.querySelector('.files-root');
  assert.equal(select.value, b);
  select.value = a;
  select.fire('change');
  assert.equal(state['task:one'].lastRoot, b);
  assert.equal(state['task:one'].filesRoot, a);
  f.navigate({ ctx: 'task:two' });
  f.bus.emit('file-selected', { ws: 'ws-a', ctx: 'task:two', path: b + '/main.go' });
  assert.equal(select.value, b);
  f.navigate({ ctx: 'task:one' });
  assert.equal(select.value, a);
  f.navigate({ ctx: 'task:two' });
  assert.equal(select.value, b);
  f.app.ws.roots[1].missing = true;
  f.explorer.renderFiles();
  assert.equal(select.value, a);
  f.app.ws.roots[1].missing = false;
  f.explorer.renderFiles();
  assert.equal(select.value, b);
});

test('multi-repository file scopes stay distinct and do not change the terminal launch root', async () => {
  const f = await fixture();
  const paths = ['/src/one/worktrees/fix', '/src/two/worktrees/fix', '/a/copy', '/b/copy'];
  f.app.ws.roots = paths.map((path, i) => ({ path, worktree: i < 2 ? 'fix' : '', name: ['one · fix', 'two · fix', 'copy', 'copy'][i] }));
  f.app.ws.tasks = [{ name: 'fix', roots: paths }];
  f.app.ui.ctx = 'task:fix';
  const saved = f.app.ui.contexts['task:fix'] = { lastRoot: paths[1] };
  f.explorer.renderFiles();
  const select = f.root.querySelector('.files-root');
  assert.deepEqual(Array.from(select.querySelectorAll('option'), option => option.textContent), ['one', 'two', 'a/copy', 'b/copy']);
  assert.equal(select.value, paths[1]);
  select.value = paths[2];
  select.fire('change');
  f.explorer.renderFiles();
  assert.equal(select.value, paths[2]);
  assert.deepEqual(saved, { lastRoot: paths[1], filesRoot: paths[2] });
});
