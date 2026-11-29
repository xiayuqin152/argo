// node --test web/dev/test/project-views.test.mjs — reads that pick roots
// from app.ws (MR badges, git status) wait after a {type:"worktrees"} frame
// until the page has re-read the views, and skip a checkout this page is
// removing (int42: an MR badge of a just-removed worktree was refused 403).
import test from 'node:test';
import assert from 'node:assert/strict';

globalThis.localStorage ??= { getItem: () => null, setItem() {}, removeItem() {}, key: () => null, length: 0 };
globalThis.window ??= { localStorage: globalThis.localStorage, addEventListener() {}, removeEventListener() {} };
globalThis.document ??= { addEventListener() {}, removeEventListener() {}, hidden: false, visibilityState: 'visible', querySelector: () => null };
const S = await import('../../js/state.js');

const state = (p) => Promise.race([p.then(() => 'settled'), new Promise((r) => setTimeout(() => r('pending'), 20))]);
const json = (status, body) => new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } });

let answer = () => json(200, []);
globalThis.fetch = async () => answer();

test('a worktrees frame holds root reads until a re-read; a failed re-read releases them too', async () => {
  assert.equal(S.projectViewsSettled(), undefined, 'nothing to wait for before a frame');
  for (const ok of [true, false]) {
    S.markProjectViewsStale();
    const wait = S.projectViewsSettled();
    assert.equal(await state(wait), 'pending');
    answer = () => (ok ? json(200, []) : json(500, { error: 'boom' }));
    await S.refreshProjectViews().catch(() => {});
    assert.equal(await state(wait), 'settled', `re-read ok=${ok}`);
    assert.equal(S.projectViewsSettled(), undefined);
  }
  answer = () => json(200, []);
});

test('a removal skips only the removed roots, until the re-read after its answer', async () => {
  let finish;
  let release;
  const reread = new Promise((r) => { release = r; });
  const removal = S.whileRemovingRoots(['/r/gone'], () => new Promise((r) => { finish = r; }));
  assert.equal(S.projectViewsSettled(), undefined, 'other roots are not held');
  assert.ok(S.removingRoot('/r/gone') && !S.removingRoot('/r/other'));
  answer = async () => { await reread; return json(200, []); };
  finish('removed');
  assert.equal(await removal, 'removed', 'the caller is not held by the re-read');
  assert.ok(S.removingRoot('/r/gone'), 'still skipped while the re-read runs');
  release();
  await new Promise((r) => setTimeout(r, 20));
  assert.ok(!S.removingRoot('/r/gone'), 'released once the views were re-read');
  answer = () => json(200, []);
});

test('a successful re-read announces live lists (boot snapshot, sidebar 暂无项目 gate); a failed one does not', async () => {
  const { bus } = await import('../../js/util.js');
  const seen = [];
  const off = bus.on('workspace-lists', () => seen.push(S.app.projects.length));
  try {
    answer = () => json(200, [{ id: 'p1', name: 'p', path: '/p', roots: [] }]);
    await S.refreshProjectViews();
    assert.deepEqual(seen, [1], 'once, after the lists were assigned');
    answer = () => json(500, { error: 'boom' });
    await S.refreshProjectViews().catch(() => {});
    assert.deepEqual(seen, [1]);
  } finally { off(); answer = () => json(200, []); }
});
