// Bounded offline regressions against the production explorer and transport.
import test from 'node:test';
import assert from 'node:assert/strict';
import { fixture, initialTree, entry, flush } from './support/file-browser-fixture.mjs';

const root = '/fixture/repo-a', sub = root + '/sub', sibling = root + '/sibling';
const trees = f => f.reads.filter(r => r.kind === 'tree');
const searches = f => f.reads.filter(r => r.kind === 'search');
const row = (f, path) => f.list.querySelector(`.files-row[data-path="${path}"]`);
const retry = (f, path = root) => f.list.querySelector(`.files-retry[data-retry="${path}"]`);
const paths = f => f.list.querySelectorAll('.files-row[data-path]').map(r => r.dataset.path);
async function failRoot(f) {
  f.explorer.renderFiles(); trees(f)[0].reject(new Error('FIRST_FAILURE')); await flush();
  assert.ok(retry(f));
}

test('root retry is accessible, deduplicated, repeatable after failure and never loops', async () => {
  const f = await fixture(); await failRoot(f);
  const button = retry(f);
  assert.equal(button.tagName, 'button'); assert.equal(button.getAttribute('type'), 'button');
  assert.equal(button.getAttribute('role'), 'treeitem'); assert.equal(button.getAttribute('aria-level'), '1');
  assert.equal(button.getAttribute('aria-label'), '重试读取文件夹 ' + root);
  f.search.fire('keydown', { key: 'ArrowDown' }); assert.equal(f.document.activeElement, button);
  button.click(); button.click();
  assert.equal(f.document.activeElement, f.search, 'root retry keeps focus in the search while loading');
  assert.equal(trees(f).length, 2); assert.equal(trees(f)[1].path, root);
  assert.equal(trees(f)[1].signal.aborted, false); assert.equal(retry(f), null);
  trees(f)[1].reject(new Error('SECOND_FAILURE')); await flush();
  assert.match(f.list.textContent, /SECOND_FAILURE/); assert.doesNotMatch(f.list.textContent, /FIRST_FAILURE/);
  f.tick(10000); f.explorer.renderFiles(); f.explorer.setRightPanel('none'); f.explorer.setRightPanel('files');
  assert.equal(trees(f).length, 2, 'a settled failure waits for the next explicit retry');
  button.click(); assert.equal(trees(f).length, 2, 'a detached first-generation button stays inert');
  retry(f).click(); assert.equal(trees(f).length, 3);
  trees(f)[2].resolve({ items: [entry(root + '/current.txt')] }); await flush();
  assert.deepEqual(paths(f), [root + '/current.txt']); assert.equal(retry(f), null);
  assert.equal(f.timers.size + f.intervals.size, 0);
});

test('child retry preserves sibling caches, expansion, selection, mode and tree keyboard focus', async () => {
  const f = await fixture(); await initialTree(f, [entry(sub, { dir: true }), entry(sibling, { dir: true })]);
  row(f, sibling).click(); trees(f)[1].resolve({ items: [entry(sibling + '/keep.txt')] }); await flush();
  row(f, sub).click(); trees(f)[2].reject(new Error('CHILD_FAILURE')); await flush();
  f.bus.emit('file-selected', { ws: 'ws-a', path: sibling + '/keep.txt' });
  let button = retry(f, sub);
  assert.equal(button.getAttribute('aria-level'), '2');
  row(f, sub).focus(); f.list.fire('keydown', { key: 'ArrowDown', target: row(f, sub) });
  assert.equal(f.document.activeElement, button, 'the retry participates in the existing tree navigation');
  f.root.querySelector('.files-mode').querySelectorAll('button')[1].click();
  button = retry(f, sub); assert.equal(f.document.activeElement, button, 'unrelated tree paints preserve retry focus');
  button.click(); button.click();
  assert.equal(trees(f).length, 4); assert.equal(trees(f)[3].path, sub);
  assert.equal(f.document.activeElement, row(f, sub), 'child retry returns focus to its owning directory');
  assert.equal(row(f, sibling).getAttribute('aria-expanded'), 'true');
  assert.equal(row(f, sibling + '/keep.txt').getAttribute('aria-selected'), 'true');
  trees(f)[3].resolve({ items: [entry(sub + '/current.txt')], truncated: true }); await flush();
  assert.deepEqual(paths(f), [sub, sub + '/current.txt', sibling, sibling + '/keep.txt']);
  assert.match(f.hint.textContent, /前 2000 项/);
  assert.equal(f.root.querySelector('.files-mode').querySelectorAll('button')[1].getAttribute('aria-pressed'), 'true');
  for (const path of [sub, sibling]) { row(f, path).click(); row(f, path).click(); }
  assert.equal(trees(f).length, 4, 'both successful directory caches survive');
  assert.equal(row(f, sibling + '/keep.txt').getAttribute('aria-selected'), 'true');
  assert.equal(f.timers.size + f.intervals.size, 0);
});

for (const move of ['host', 'workspace', 'context', 'root selector', 'refresh', 'hidden panel', 'layout hiding', 'repaint']) test(`a failed root button cannot issue an obsolete read after ${move}`, async () => {
  const f = await fixture();
  f.app.ws.roots.push({ path: '/fixture/repo-b' });
  f.app.ws.tasks = [{ name: 'both', roots: [root, '/fixture/repo-b'] }]; f.app.ui.ctx = 'task:both';
  await failRoot(f); const button = retry(f);
  if (move === 'host') f.navigate({ host: 'host-b' });
  if (move === 'workspace') f.navigate({ ws: 'ws-b' });
  if (move === 'context') { f.app.ui.ctx = 'root:/fixture/repo-b'; f.bus.emit('context'); }
  if (move === 'root selector') { const select = f.root.querySelector('.files-root'); select.value = '/fixture/repo-b'; select.fire('change'); }
  if (move === 'refresh') f.root.querySelector('[aria-label="刷新文件列表"]').click();
  if (move === 'hidden panel') f.explorer.setRightPanel('history');
  if (move === 'layout hiding') button.offsetParent = null;
  if (move === 'repaint') f.root.querySelector('.files-mode').querySelectorAll('button')[1].click();
  const count = trees(f).length, contents = f.list.textContent, hint = f.hint.textContent;
  button.click(); await flush();
  assert.equal(trees(f).length, count); assert.equal(f.list.textContent, contents); assert.equal(f.hint.textContent, hint);
  if (move === 'repaint') { retry(f).click(); assert.equal(trees(f).length, count + 1, 'the replacement button remains usable in the same scope and epoch'); }
  f.explorer.setRightPanel('none');
  assert.equal(f.timers.size + f.intervals.size, 0);
});

test('a failed directory button stays inert under pending and completed queries', async () => {
  const f = await fixture(); await failRoot(f); const button = retry(f);
  f.search.input('latest'); button.click(); assert.equal(trees(f).length, 1);
  const pendingHint = f.hint.textContent, pendingContents = f.list.textContent;
  button.click(); assert.equal(f.hint.textContent, pendingHint); assert.equal(f.list.textContent, pendingContents);
  f.tick(200); searches(f)[0].resolve({ items: [entry(root + '/latest.txt')], truncated: true }); await flush();
  const hit = f.list.querySelector('.files-hit'), hint = f.hint.textContent;
  button.click(); f.explorer.setRightPanel('none'); f.explorer.setRightPanel('files');
  assert.equal(trees(f).length, 1); assert.equal(searches(f).length, 1);
  assert.equal(f.list.querySelector('.files-hit'), hit); assert.equal(f.hint.textContent, hint);
  f.search.input(''); await flush();
  assert.ok(retry(f)); assert.equal(trees(f).length, 1, 'returning to a settled failure does not start a retry');
  button.click(); assert.equal(trees(f).length, 1); retry(f).click(); assert.equal(trees(f).length, 2);
  f.explorer.setRightPanel('none'); assert.equal(trees(f)[1].signal.aborted, true);
  assert.equal(f.timers.size + f.intervals.size, 0);
});

test('an interrupted root retry resumes once and old completions cannot release its replacement controller', async () => {
  const f = await fixture(); await failRoot(f); retry(f).click(); const old = trees(f)[1];
  f.explorer.setRightPanel('none'); assert.equal(old.signal.aborted, true);
  f.explorer.setRightPanel('files'); assert.equal(trees(f).length, 3); const resumed = trees(f)[2];
  old.resolve({ items: [entry(root + '/old.txt')], truncated: true }); await flush();
  assert.deepEqual(paths(f), []); assert.equal(f.hint.textContent, '');
  f.explorer.setRightPanel('none'); assert.equal(resumed.signal.aborted, true);
  f.explorer.setRightPanel('files'); assert.equal(trees(f).length, 4);
  resumed.reject(new Error('OLD_RETRY_FAILURE')); await flush();
  trees(f)[3].resolve({ items: [entry(root + '/current.txt')] }); await flush();
  assert.deepEqual(paths(f), [root + '/current.txt']); assert.doesNotMatch(f.list.textContent, /OLD_RETRY_FAILURE/);
  f.explorer.setRightPanel('none'); f.explorer.setRightPanel('files'); assert.equal(trees(f).length, 4);
});

test('collapsed ancestors suppress stale retry buttons and only visible interrupted retries resume', async () => {
  const f = await fixture(), child = sub + '/child';
  await initialTree(f, [entry(sub, { dir: true })]);
  row(f, sub).click(); trees(f)[1].resolve({ items: [entry(child, { dir: true })] }); await flush();
  row(f, child).click(); trees(f)[2].reject(new Error('NESTED_FAILURE')); await flush();
  const stale = retry(f, child); row(f, sub).click(); stale.click();
  assert.equal(trees(f).length, 3, 'an expanded descendant under a collapsed ancestor cannot retry');
  row(f, sub).click(); const button = retry(f, child); assert.ok(button); assert.equal(trees(f).length, 3);
  row(f, child).click(); button.click(); assert.equal(trees(f).length, 3, 'the failed directory itself is also protected while collapsed');
  row(f, child).click(); retry(f, child).click(); const old = trees(f)[3];
  assert.equal(old.path, child); row(f, sub).click(); f.explorer.setRightPanel('none');
  assert.equal(old.signal.aborted, true); f.explorer.setRightPanel('files');
  old.reject(new Error('OLD_NESTED_FAILURE')); await flush();
  assert.equal(trees(f).length, 4, 'hidden descendants do not resume on panel reopen');
  row(f, sub).click(); assert.equal(trees(f).length, 5); assert.equal(trees(f)[4].path, child);
  trees(f)[4].resolve({ items: [entry(child + '/current.txt')] }); await flush();
  assert.deepEqual(paths(f), [sub, child, child + '/current.txt']); assert.equal(f.hint.textContent, '');
});

test('an interrupted child retry preserves completed search and its truncated hint until the tree returns', async () => {
  const f = await fixture(); await initialTree(f, [entry(sub, { dir: true })]);
  row(f, sub).click(); trees(f)[1].reject(new Error('CHILD_FAILURE')); await flush();
  retry(f, sub).click(); const old = trees(f)[2];
  f.search.input('latest'); f.tick(200);
  searches(f)[0].resolve({ items: [entry(root + '/latest.txt')], truncated: true }); await flush();
  const hit = f.list.querySelector('.files-hit'), hint = f.hint.textContent;
  f.explorer.setRightPanel('none'); f.explorer.setRightPanel('files');
  assert.equal(old.signal.aborted, true); assert.equal(trees(f).length, 3); assert.equal(searches(f).length, 1);
  old.resolve({ items: [entry(sub + '/old.txt')], truncated: true }); await flush();
  assert.equal(f.list.querySelector('.files-hit'), hit); assert.equal(f.hint.textContent, hint);
  f.search.input(''); await flush();
  assert.equal(trees(f).length, 4); assert.equal(trees(f)[3].path, sub);
  trees(f)[3].resolve({ items: [entry(sub + '/current.txt')] }); await flush();
  assert.deepEqual(paths(f), [sub, sub + '/current.txt']); assert.equal(f.hint.textContent, '');
  assert.equal(f.timers.size + f.intervals.size, 0);
});
