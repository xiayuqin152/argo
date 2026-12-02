// OVF: the 「总览」 project / state / MR filters (overview-model.js). Pure
// model tests: buckets, combined filtering, faceted hit counts and the
// per-window persistence. The DOM wiring is covered by e2e-overview-filters.
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  OVERVIEW_STATES, MR_FILTERS, OVERVIEW_FILTER_KEY, stateBucket, mrBucket,
  sanitizeFilters, hasFilters, loadOverviewFilters, saveOverviewFilters,
  filterCards, filterCounts, projectOptions, projectKey,
} from '../../js/overview-model.js';

const stateKeys = OVERVIEW_STATES.map((x) => x.key);
const mrKeys = MR_FILTERS.map((x) => x.key);
const p1 = projectKey('h1', 'w1');
const p2 = projectKey('h1', 'w2');

test('state buckets: five exclusive buckets, questions as waiting, interrupted as done, unknown as none', () => {
  const ago = new Date(Date.now() - 5 * 60_000).toISOString();
  const cases = [
    [{ state: 'waiting', ask: { text: '继续？' } }, 'waiting'],
    // FT79-01: a done turn ending with a question stands in for waiting.
    [{ state: 'done', unread: true, endsAsking: '先合哪个？', stateStartedAt: ago }, 'waiting'],
    [{ state: 'working' }, 'working'],
    [{ state: 'error' }, 'error'],
    [{ state: 'done', stateStartedAt: ago }, 'done'],
    [{ state: 'done', interrupted: true, stateStartedAt: ago }, 'done'],
    // idle = done without any state start time (uiStatus's own rule).
    [{ state: 'done' }, 'idle'],
    [{ state: 'done', stateStartedAt: '0001-01-01T00:00:00Z' }, 'idle'],
    // A hand-started CLI before its first signal: never guessed into 空闲.
    [{ state: 'unknown' }, ''],
    [{}, ''],
    [null, ''],
  ];
  for (const [card, want] of cases) assert.equal(stateBucket(card), want, JSON.stringify(card));
  assert.deepEqual(stateKeys, ['waiting', 'working', 'done', 'idle', 'error']);
});

test('stateBucket promotes done leads with active workflows or native subagents without touching detached tasks', () => {
  const ago = new Date(Date.now() - 5 * 60_000).toISOString();
  const zero = '0001-01-01T00:00:00Z';
  assert.equal(stateBucket({ state: 'done', stateStartedAt: ago, workflows: [{ id: 'wf1', status: 'running' }] }), 'working');
  assert.equal(stateBucket({ state: 'done', stateStartedAt: ago, members: [{ id: 'c1', status: 'active', ended: zero }] }), 'working');
  assert.equal(stateBucket({ state: 'done', stateStartedAt: ago, members: [{ id: 'c1', status: 'waiting', ended: zero }] }), 'waiting');
  assert.equal(stateBucket({ state: 'done', stateStartedAt: ago, members: [{ id: 'c1', status: 'active', ended: ago }] }), 'done');
  assert.equal(stateBucket({ state: 'done', stateStartedAt: ago, members: [{ id: 'task:t1', status: 'active', ended: zero, task: { id: 't1', state: 'running' } }] }), 'done');
  assert.equal(stateBucket({ state: 'error', stateStartedAt: ago, members: [{ id: 'c1', status: 'active', ended: zero }] }), 'error');
});

test('MR buckets: open/draft/merged/closed/none, unknown is not 「无 MR」', () => {
  const info = (mr, extra = {}) => ({ mr, at: '2026-11-10T10:00:00Z', error: '', ...extra });
  const cases = [
    [info({ status: 'open', draft: false }), 'open'],
    [info({ status: 'open', draft: true }), 'draft'],
    [info({ status: 'merged' }), 'merged'],
    [info({ status: 'closed' }), 'closed'],
    [info(null), 'none'],
    [{ na: true }, 'none'], // a root read as not a repository
    [null, ''],
    [undefined, ''],
    [{ mr: { status: 'open' }, at: '', error: '' }, ''], // never read
    [{ mr: null, at: '2026-11-10T10:00:00Z', error: '登录过期' }, ''], // failed read
    [info({ status: 'other' }), ''], // an unknown status from the server
  ];
  for (const [i, want] of cases) assert.equal(mrBucket(i), want, JSON.stringify(i));
  assert.deepEqual(mrKeys, ['open', 'draft', 'merged', 'closed', 'none']);
});

test('sanitizeFilters keeps only known keys and host-scoped project ids, idempotently', () => {
  // '' is the workspace of a card without one (labelled 未知工作区), still
  // host-scoped. A legacy bare workspace id cannot say which host it meant and
  // is dropped instead of hiding every card.
  const raw = { projects: [p1, projectKey('h1', ''), 'w1', 3, p1, null], hosts: ['h1', 'H1', '', 3], states: ['waiting', 'bogus', 'waiting'], mrs: ['draft', 'unknown'], query: 'ignored' };
  const want = { projects: [p1, projectKey('h1', '')], hosts: ['h1'], states: ['waiting'], mrs: ['draft'] };
  assert.deepEqual(sanitizeFilters(raw), want);
  assert.deepEqual(sanitizeFilters(sanitizeFilters(raw)), want);
  assert.deepEqual(sanitizeFilters(null), { projects: [], hosts: [], states: [], mrs: [] });
  assert.deepEqual(sanitizeFilters({ projects: 'w1', hosts: 'h1', states: 'waiting', mrs: {} }), { projects: [], hosts: [], states: [], mrs: [] });
  assert.equal(hasFilters(want), true);
  assert.equal(hasFilters({ projects: [projectKey('h1', '')], hosts: [], states: [], mrs: [] }), true);
  assert.equal(hasFilters({ projects: [], hosts: ['h1'], states: [], mrs: [] }), true);
  assert.equal(hasFilters({ projects: [], hosts: [], states: [], mrs: [] }), false);
  assert.equal(hasFilters(null), false);
});

test('filters persist per window: saved in sessionStorage, reloaded, removed when empty', () => {
  const mem = new Map();
  const storage = {
    getItem: (k) => (mem.has(k) ? mem.get(k) : null),
    setItem: (k, v) => mem.set(k, String(v)),
    removeItem: (k) => mem.delete(k),
  };
  saveOverviewFilters(storage, { projects: [p1], hosts: ['h1'], states: ['waiting'], mrs: ['draft'] });
  assert.deepEqual(loadOverviewFilters(storage), { projects: [p1], hosts: ['h1'], states: ['waiting'], mrs: ['draft'] });
  assert.equal(JSON.parse(mem.get(OVERVIEW_FILTER_KEY)).states[0], 'waiting');
  saveOverviewFilters(storage, { projects: [], hosts: [], states: [], mrs: [] });
  assert.equal(mem.has(OVERVIEW_FILTER_KEY), false);
  assert.deepEqual(loadOverviewFilters(storage), { projects: [], hosts: [], states: [], mrs: [] });
});

test('storage failures never break filtering', () => {
  const broken = { getItem() { throw new Error('denied'); }, setItem() { throw new Error('denied'); }, removeItem() { throw new Error('denied'); } };
  assert.deepEqual(loadOverviewFilters(broken), { projects: [], hosts: [], states: [], mrs: [] });
  assert.doesNotThrow(() => saveOverviewFilters(broken, { projects: [p1], hosts: [], states: [], mrs: [] }));
  assert.deepEqual(loadOverviewFilters(undefined), { projects: [], hosts: [], states: [], mrs: [] });
  assert.doesNotThrow(() => saveOverviewFilters(undefined, { projects: [], hosts: [], states: ['working'], mrs: [] }));
});

// ws1: A working/open, B waiting/merged, E done-with-question/draft;
// ws2: C working/none, D error/unknown MR; U unknown state/none.
const ago = new Date(Date.now() - 5 * 60_000).toISOString();
const cards = [
  { run: 'A', hostID: 'h1', ws: 'w1', state: 'working', title: '账单 api' },
  { run: 'B', hostID: 'h1', ws: 'w1', state: 'waiting', title: '账单 web' },
  { run: 'E', hostID: 'h1', ws: 'w1', state: 'done', unread: true, endsAsking: '继续？', stateStartedAt: ago, title: '登录修复' },
  { run: 'C', hostID: 'h1', ws: 'w2', state: 'working', title: 'api 重试' },
  { run: 'D', hostID: 'h1', ws: 'w2', state: 'error', title: 'web 出错' },
  { run: 'U', hostID: 'h1', ws: 'w2', state: 'unknown', title: '手动 CLI' },
];
const MR = {
  A: { mr: { status: 'open', draft: false }, at: '2026-11-10T10:00:00Z', error: '' },
  B: { mr: { status: 'merged' }, at: '2026-11-10T10:00:00Z', error: '' },
  E: { mr: { status: 'open', draft: true }, at: '2026-11-10T10:00:00Z', error: '' },
  C: { mr: null, at: '2026-11-10T10:00:00Z', error: '' },
  D: { mr: null, at: '', error: '读不到' },
};
const helpers = { fields: (a) => [a.title, a.ws], mr: (a) => MR[a.run] || null };
const runs = (list) => list.map((a) => a.run);

test('filterCards combines project, host, state, MR and the text query', () => {
  assert.deepEqual(runs(filterCards(cards, { ...helpers })), ['A', 'B', 'E', 'C', 'D', 'U'], 'no conditions keeps every card');
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { projects: [p1] } })), ['A', 'B', 'E']);
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { hosts: ['h1'] } })), ['A', 'B', 'E', 'C', 'D', 'U']);
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { hosts: ['h2'] } })), [], 'another host matches nothing');
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { states: ['working'] } })), ['A', 'C']);
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { states: ['waiting'] } })), ['B', 'E'], 'a question-ending done turn is waiting');
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { mrs: ['open'] } })), ['A']);
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { mrs: ['none'] } })), ['C'], 'only a successful read without an MR is 无 MR');
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { projects: [p1], hosts: ['h1'], states: ['waiting'], mrs: ['draft'] } })), ['E']);
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { projects: [p2], states: ['working'] }, query: 'API' })), ['C'], 'the text query narrows the same list');
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { projects: [p1] }, query: 'web' })), ['B']);
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { states: ['idle'] } })), [], 'unknown state never matches 空闲');
  // A card without a workspace is its own selectable project (未知工作区).
  assert.deepEqual(runs(filterCards([{ run: 'X', hostID: 'h1', ws: '', state: 'idle' }, { run: 'Y', hostID: 'h1', ws: 'w1', state: 'idle' }], { ...helpers, filters: { projects: [projectKey('h1', '')] } })), ['X']);
  // A page without the ext capability ignores stored MR choices instead of
  // hiding every card behind a facet it no longer shows.
  assert.deepEqual(runs(filterCards(cards, { ...helpers, filters: { mrs: ['open'] }, mrOn: false })), ['A', 'B', 'E', 'C', 'D', 'U']);
});

test('filterCounts are faceted: each chip counts what clicking it would show', () => {
  const base = { ...helpers, filters: { projects: [p1], states: ['working'] } };
  const c = filterCounts(cards, base);
  // Project counts keep the state condition, not the project choice.
  assert.deepEqual(c.projects, { [p1]: 1, [p2]: 1 });
  // Host counts keep the project and state conditions.
  assert.deepEqual(c.hosts, { h1: 1 });
  // State counts keep the project condition, not the state choice (E is a
  // question-ending done turn, so it counts under 等你回答 too).
  assert.deepEqual(c.states, { waiting: 2, working: 1 });
  // MR counts keep both.
  assert.deepEqual(c.mrs, { open: 1 });

  // Only buckets with a hit are in the map; the chips read a missing key as 0.
  assert.deepEqual(filterCounts(cards, { ...helpers }).states, { waiting: 2, working: 2, error: 1 });
  assert.deepEqual(filterCounts(cards, { ...helpers }).hosts, { h1: 6 });
  assert.deepEqual(filterCounts(cards, { ...helpers }).mrs, { open: 1, draft: 1, merged: 1, none: 1 });
  assert.deepEqual(filterCounts(cards, { ...helpers, filters: { mrs: ['none'] } }).projects, { [p2]: 1 }, 'only C has a known 无 MR');
  // The text query narrows every count too.
  const q = filterCounts(cards, { ...helpers, query: '账单' });
  assert.deepEqual(q.projects, { [p1]: 2 });
  assert.deepEqual(q.states, { waiting: 1, working: 1 });
  assert.deepEqual(q.mrs, { open: 1, merged: 1 });
  // No ext capability: MR chips are hidden (counts all absent).
  assert.deepEqual(filterCounts(cards, { ...helpers, mrOn: false }).mrs, {});
});

test('projects list only places that have cards, first-seen order, unique', () => {
  assert.deepEqual(projectOptions(cards, (hostID, wsID) => `名称 ${hostID}/${wsID}`), [
    { id: p1, hostID: 'h1', wsID: 'w1', label: '名称 h1/w1' },
    { id: p2, hostID: 'h1', wsID: 'w2', label: '名称 h1/w2' },
  ]);
  // A workspace id that exists on two hosts is two projects, not one.
  const twin = projectOptions([{ hostID: 'h1', ws: 'w' }, { hostID: 'h2', ws: 'w' }], (hostID, wsID) => `${hostID}/${wsID}`);
  assert.deepEqual(twin.map((p) => p.id), [projectKey('h1', 'w'), projectKey('h2', 'w')]);
  assert.deepEqual(projectOptions([{ hostID: 'h1', ws: '' }, { hostID: 'h1', ws: 'w2' }], () => ''), [
    { id: projectKey('h1', ''), hostID: 'h1', wsID: '', label: '' },
    { id: projectKey('h1', 'w2'), hostID: 'h1', wsID: 'w2', label: '' },
  ]);
  assert.deepEqual(projectOptions([]), []);
});
