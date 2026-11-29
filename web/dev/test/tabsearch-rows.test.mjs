// node --test web/dev/test/tabsearch-rows.test.mjs
//
// bughunt9 #1: building the searchable 「更多标签」 rows must compute the
// workspace-wide Agent name table (workspaceTags) once per row build, not once
// per tab. With hundreds of tabs the old placement paid the full O(N) table
// N times on every keystroke and blocked the page thread for seconds.
//
// The real function bodies are sliced out of terminals.js and executed in a vm
// against the real sidebar-model/name-tags model functions, so this exercises
// the actual construction code rather than matching source text.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { agentRows, agentNameTags } from '../../js/sidebar-model.js';
import { startClock } from '../../js/name-tags.js';

const HERE = path.dirname(fileURLToPath(import.meta.url));
const source = fs.readFileSync(path.join(HERE, '../../js/terminals.js'), 'utf8');

function sliceFrom(marker, endMarker) {
  const start = source.indexOf(marker);
  assert.ok(start >= 0, `terminals.js must define ${marker}`);
  const end = source.indexOf(endMarker, start);
  assert.ok(end >= 0, `terminals.js must keep ${endMarker} after ${marker}`);
  return source.slice(start, end);
}

// The two function bodies under test, as ordinary (non-exported) declarations.
const tagsBody = sliceFrom('export function workspaceTags()', '// An open terminal').replace('export function workspaceTags()', 'function workspaceTagsImpl()');
const moreBody = sliceFrom('function openMoreTabs(', '// What a tab shows');

function harness(n) {
  const app = { wsId: 'w1', terms: new Map(), agentsByWs: new Map() };
  const tabs = [];
  for (let i = 0; i < n; i++) {
    const id = 't' + i;
    app.terms.set(id, {
      id, ws: 'w1', alive: true, title: 'Implementation ' + i,
      context: 'root:/repo/' + i, created: new Date(Date.now() - i * 60000).toISOString(),
      unmanaged: { engine: 'claude', state: 'waiting', title: 'Implementation ' + i },
    });
    tabs.push({ id });
  }
  let builder = null;
  const scope = {
    app, agentRows, agentNameTags, startClock,
    cliLabel: (x) => x,
    T: () => ({ tabs, active: 't0' }),
    tabState: (tab) => ({
      p: { kind: 'terminal', id: tab.id, label: () => app.terms.get(tab.id).title, logo: () => null },
      st: 'waiting', stText: '等你回答', unread: false,
    }),
    statusEl: () => null, closeTab: () => {}, activate: () => {}, focusActive: () => {},
    openTabSearch: (_anchor, rows) => { builder = rows; },
    tagCalls: 0,
  };
  vm.createContext(scope);
  // Wrap the real table builder in a counter, then run the real openMoreTabs.
  vm.runInContext(
    tagsBody +
    '\nfunction workspaceTags() { tagCalls++; return workspaceTagsImpl(); }' +
    '\n' + moreBody +
    '\nopenMoreTabs({});',
    scope,
  );
  return {
    build: () => {
      scope.tagCalls = 0;
      const rows = builder();
      return { rows, calls: scope.tagCalls };
    },
    scope,
  };
}

test('workspaceTags is computed once per row build, even with hundreds of tabs', () => {
  for (const n of [100, 300, 500]) {
    const h = harness(n);
    const first = h.build();
    assert.equal(first.rows.length, n, `${n} tabs produce ${n} rows`);
    assert.equal(first.calls, 1, `${n} tabs: the full name table is built once, not per tab`);
    // Every row still carries a looked-up tag path (terminal rows read the table).
    assert.ok(first.rows.every((r) => r && typeof r.tag === 'string'), 'every row resolves a tag from the single table');
  }
});

test('each fresh build recomputes the table once: no long-lived cache, always latest state', () => {
  const h = harness(300);
  for (let round = 0; round < 3; round++) {
    const { rows, calls } = h.build();
    assert.equal(calls, 1, `build #${round + 1} computes the table exactly once`);
    assert.equal(rows.length, 300);
  }
});

test('a build after a tab closes reads the current tab set and still computes once', () => {
  const h = harness(300);
  // Drop a tab the way a live refresh would: rebuild from the current array.
  const live = [];
  for (let i = 0; i < 300; i++) live.push({ id: 't' + i });
  live.splice(10, 1);
  h.scope.T = () => ({ tabs: live, active: 't0' });
  const { rows, calls } = h.build();
  assert.equal(rows.length, 299);
  assert.equal(calls, 1, 'the refreshed build still pays for the table only once');
  assert.ok(!rows.some((r) => r.id === 't10'), 'the closed tab leaves no stale row');
});
