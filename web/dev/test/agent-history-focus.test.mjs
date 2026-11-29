import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { teamFixture } from '../team-workspace-fixture.mjs';
import * as history from '../../js/agent-history-model.js';
import { vaultKey } from '../../js/session-vault-model.js';

const session = (id, extra = {}) => ({
  id, engine: 'codex', ws: 'workspace', project: 'project', projectName: 'Project',
  title: id, messages: 1, updated: '2026-11-16T01:00:00Z', ...extra,
});

// Reuse the accepted inert DOM and production h/morph. Only the history list's
// data, host and external actions are substituted; no browser or service starts.
async function fixture() {
  const f = await teamFixture({ members: [] });
  const { morph } = f.util, { document } = f.context;
  // 补齐原生 DOM 的 className → class/classList 同步语义。
  const h = (...args) => {
    const node = f.util.h(...args);
    if (node.className) node.setAttribute('class', node.className);
    return node;
  };
  const list = h('div.ahp-list'); document.body.append(list);
  const events = [], menus = [];
  const context = {
    ...history, h, morph, vaultKey, document, listEl: list,
    rows: [], sort: 'updated', selectedKey: '', collapsed: new Set(),
    host: 'host-a', resultQuery: 'needle', currentHost: () => context.host,
    hostIsActive: () => true, sessionDragAttrs: () => ({}),
    sessionFavoriteButton: () => null, timeTag: () => null,
    cliLogo: () => '', icon: () => '', CSS: { escape: String },
    bus: { emit: (...args) => events.push(args) },
    showMore: (row, node) => menus.push({ row, node }), resumeSession() {},
    emptyNode: () => h('p', 'Empty'), paint: () => context.paintRows(),
  };
  const source = fs.readFileSync(new URL('../../js/agent-history.js', import.meta.url), 'utf8');
  vm.runInNewContext(source.slice(source.indexOf('function rowAction('), source.indexOf('\nfunction emptyNode('))
    + '\n' + source.slice(source.indexOf('function paintRows('), source.indexOf('\nfunction paintLive('))
    + '\nthis.paintRows = paintRows;', context);
  return {
    ...f, document, list, events, menus,
    render(rows, host = context.host) { context.rows = rows; context.host = host; context.paintRows(); },
    row: id => list.querySelectorAll('.ahp-row').find(node => node.dataset.session === id),
    titled: text => list.querySelectorAll('.ahp-row').find(node => node.textContent.includes(text)),
    group: id => list.querySelectorAll('.ahp-group').find(node => node.dataset.group === id),
    selection: () => context.selectedKey,
    action: (row, label) => row.querySelectorAll('button').find(node => node.getAttribute('aria-label') === label),
  };
}

test('sidebar refresh keeps the focused row mounted and its keyboard actions current', async () => {
  const f = await fixture(), first = session('first'), second = session('second');
  f.render([first, second]);
  const row = f.row('first'); row.focus();
  const latest = { ...first, title: 'renamed first', updated: '2026-11-16T02:00:00Z' };
  f.render([{ ...second, updated: '2026-11-16T03:00:00Z' }, latest, session('third')]);
  assert.ok(f.row('first') === row, 'same session row stays mounted');
  assert.equal(f.document.activeElement, row);
  assert.ok(f.list.contains(f.document.activeElement));
  assert.match(row.textContent, /renamed first/);
  assert.equal(f.list.querySelectorAll('.ahp-row')[1], row, 'the focused row can change position');

  f.dispatch(row, 'click');
  assert.equal(row.classList.contains('selected'), true, 'selection uses the retained row');
  f.dispatch(row, 'keydown', { key: 'ArrowDown' });
  assert.equal(f.document.activeElement, f.row('third'), 'arrows follow the current list order');
  f.dispatch(row, 'keydown', { key: 'Enter' });
  assert.equal(f.events.at(-1)[0], 'session-open');
  assert.equal(f.events.at(-1)[1].session.title, latest.title);
  assert.equal(f.events.at(-1)[1].hostID, 'host-a');
  assert.equal(f.events.at(-1)[1].query, 'needle');
});

test('sidebar append and regroup keep focused actions anchored to the live row', async () => {
  const f = await fixture(), first = session('first');
  f.render([first]);
  const row = f.row('first'), more = f.action(row, '更多操作'); more.focus();
  const latest = { ...first, title: 'latest first', project: 'other', projectName: 'Other' };
  f.render([latest, session('page-two')]);
  assert.ok(f.row('first') === row, 'regrouping keeps the same session row');
  assert.ok(f.action(row, '更多操作') === more, 'the focused action stays mounted');
  assert.equal(f.document.activeElement, more);
  assert.ok(f.list.contains(more));
  f.dispatch(more, 'click');
  assert.equal(f.menus.at(-1).node, row, 'the menu uses the retained row as its anchor');
  assert.equal(f.menus.at(-1).row.title, latest.title);
  f.dispatch(row, 'keydown', { key: 'ContextMenu' });
  assert.equal(f.menus.at(-1).node, row);
  f.dispatch(row, 'contextmenu');
  assert.equal(f.menus.at(-1).node, row);
});

test('sidebar host changes replace matching ids and empty results remove old rows', async () => {
  const f = await fixture(), first = session('shared');
  f.render([first]);
  const row = f.row('shared'), group = f.list.querySelector('.ahp-group');
  group.focus(); f.render([{ ...first, title: 'refreshed', projectName: 'Renamed project' }]);
  assert.equal(f.list.querySelector('.ahp-group'), group, 'the group button also keeps focus on refresh');
  assert.equal(f.document.activeElement, group);
  assert.match(group.textContent, /Renamed project/);
  f.render([first], 'host-b');
  assert.ok(f.row('shared') !== row, 'the same engine/id on another host gets its own row');
  assert.equal(f.list.contains(row), false);
  assert.ok(f.list.querySelector('.ahp-group') !== group, 'groups belong to their source host');
  f.dispatch(f.row('shared'), 'keydown', { key: 'Enter' });
  assert.equal(f.events.at(-1)[1].hostID, 'host-b');
  f.render([]);
  assert.equal(f.list.querySelectorAll('.ahp-row').length, 0);
  assert.equal(f.list.textContent, 'Empty');
});

test('sidebar refresh preserves explicit collapse without merging same-named projects', async () => {
  const f = await fixture(), first = session('first');
  const other = session('other', { project: 'other', projectName: 'Project' });
  f.render([first, other]);
  f.dispatch(f.group('project'), 'click');
  assert.equal(f.group('project').getAttribute('aria-expanded'), 'false');
  assert.equal(f.row('first'), undefined);
  assert.equal(f.group('other').getAttribute('aria-expanded'), 'true', 'a shared display name is not a project identity');
  assert.ok(f.row('other'));
  f.render([{ ...first, title: 'renamed' }, other]);
  assert.equal(f.group('project').getAttribute('aria-expanded'), 'false', 'same-host refresh retains the explicit collapse');
  f.dispatch(f.group('project'), 'click');
  assert.equal(f.group('project').getAttribute('aria-expanded'), 'true');
  assert.match(f.row('first').textContent, /renamed/);
});

test('sidebar collapse state is isolated by host and restored on return', async () => {
  const f = await fixture();
  f.render([session('from-a')], 'host-a');
  f.dispatch(f.group('project'), 'click');
  assert.equal(f.group('project').getAttribute('aria-expanded'), 'false');
  f.render([session('from-b')], 'host-b');
  assert.equal(f.group('project').getAttribute('aria-expanded'), 'true', 'host-b has an independent default');
  assert.ok(f.row('from-b'), 'host-a cannot hide host-b rows');
  f.render([session('from-a', { title: 'renamed a' })], 'host-a');
  assert.equal(f.group('project').getAttribute('aria-expanded'), 'false', 'returning to host-a restores its own collapse');
  assert.equal(f.row('from-a'), undefined);
  f.dispatch(f.group('project'), 'click');
  assert.match(f.row('from-a').textContent, /renamed a/);
});

test('sidebar refresh retains selection and focus only for the exact session source', async () => {
  const f = await fixture();
  const first = session('shared', { title: 'first', source: 'native-a' });
  const second = session('shared', { title: 'second', source: 'native-b' });
  f.render([first, second]);
  const row = f.titled('first'); row.focus(); f.dispatch(row, 'click');
  assert.equal(row.classList.contains('selected'), true);
  assert.equal(f.selection(), vaultKey(first));
  f.render([second, { ...first, title: 'first renamed', updated: '2026-11-16T02:00:00Z' }]);
  assert.equal(f.selection(), vaultKey(first));
  assert.ok(f.titled('first renamed') === row);
  assert.equal(f.document.activeElement, row);
  assert.equal(row.classList.contains('selected'), true);
  assert.equal(f.titled('second').classList.contains('selected'), false);
});
