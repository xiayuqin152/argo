import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import vm from 'node:vm';
import { fileURLToPath } from 'node:url';
import { filterTabRows } from '../../js/tabsearch-model.js';

const terminalsPath = process.env.ARGO_TAB_TYPE_SOURCE || fileURLToPath(new URL('../../js/terminals.js', import.meta.url));
const terminals = fs.readFileSync(terminalsPath, 'utf8');
const rows = [
  { id: 'agent-a', type: 'agent', title: '普通终端', tag: 'repo', words: '' },
  { id: 'shell-a', type: 'shell', title: 'Agent 控制台', tag: '', words: '' },
  { id: 'agent-cn', type: 'agent', title: '修复中文报错', tag: '', words: '等你回答' },
  { id: 'shell-cn', type: 'shell', title: '修复中文报错', tag: '', words: '等你回答' },
  { id: 'browser', type: '', title: '修复中文报错', tag: '', words: '' },
  { id: 'missing-type', title: 'type:foo literal', tag: '', words: '' },
];

test('leading type tokens select only exact row types and preserve their order', () => {
  assert.deepEqual(filterTabRows(rows, 'type:agent').items.map(x => x.row.id), ['agent-a', 'agent-cn']);
  assert.deepEqual(filterTabRows(rows, 'type:shell').items.map(x => x.row.id), ['shell-a', 'shell-cn']);
  assert.equal(filterTabRows(rows, 'type:agent').total, 2);
  assert.equal(filterTabRows(rows, '   type:shell   ').total, 2);
  assert.equal(filterTabRows(rows, '').total, rows.length, 'no token keeps every row and strip order');
});

test('type combines with Chinese title and status through the existing AND matcher', () => {
  assert.deepEqual(filterTabRows(rows, 'type:agent 中文').items.map(x => x.row.id), ['agent-cn']);
  assert.deepEqual(filterTabRows(rows, 'type:shell 等你回答').items.map(x => x.row.id), ['shell-cn']);
  assert.deepEqual(filterTabRows(rows, 'type:agent 普通').items.map(x => x.row.id), ['agent-a']);
  assert.equal(filterTabRows(rows, 'type:agent Agent 控制台').total, 0, 'a misleading title never reclassifies a shell');
});

test('unknown type values remain literal queries and missing types are never inferred', () => {
  assert.deepEqual(filterTabRows(rows, 'type:foo').items.map(x => x.row.id), ['missing-type'], 'unknown prefix keeps literal title semantics');
  assert.deepEqual(filterTabRows(rows, 'type:').items.map(x => x.row.id), ['missing-type'], 'a bare prefix is also literal text');
  for (const query of ['type:AGENT', 'type:agentx', 'type:agent type:shell']) {
    assert.equal(filterTabRows(rows, query).total, 0, query);
  }
  assert.equal(filterTabRows([{ id: 'unknown', title: '普通终端' }], 'type:agent').total, 0);
  assert.equal(filterTabRows([{ id: 'unknown', title: '普通终端' }], 'type:shell').total, 0);
});

test('openMoreTabs uses actual pane kind and CLI metadata without title guessing or identity changes', () => {
  const from = terminals.indexOf('function openMoreTabs('), to = terminals.indexOf('// What a tab shows', from);
  assert.ok(from >= 0 && to > from);
  const getterStart = terminals.indexOf('  get agent()'), getterEnd = terminals.indexOf('  get bracketedMode', getterStart);
  assert.ok(getterStart >= 0 && getterEnd > getterStart);
  const proto = vm.runInNewContext(`(class { ${terminals.slice(getterStart, getterEnd)} }).prototype`);
  const definitions = [
    { id: 'managed', kind: 'terminal', title: '普通终端', info: { agent: { run: 'managed-run' } }, words: '' },
    { id: 'session', kind: 'agent-session', title: '团队', info: {}, words: '' },
    { id: 'manual', kind: 'terminal', title: '手写CLI', info: { unmanaged: { engine: 'codex' } }, words: '等你回答' },
    { id: 'shell', kind: 'terminal', title: 'Agent 控制台', info: {}, words: '' },
    { id: 'browser', kind: 'browser', title: '网页', info: {}, words: '' },
  ];
  const panes = new Map(definitions.map(d => {
    const p = Object.create(proto);
    Object.assign(p, d, { label: () => d.title, logo: () => null });
    return [d.id, p];
  }));
  let builder, activated = [], deleted = [];
  const scope = {
    T: () => ({ tabs: definitions.map(d => ({ id: d.id })), active: 'managed' }),
    workspaceTags: () => new Map(),
    tabState: tab => ({ p: panes.get(tab.id), st: tab.id === 'manual' ? 'waiting' : null, stText: tab.id === 'manual' ? '等你回答' : '', unread: false }),
    statusEl: () => null, openTabSearch: (_anchor, rows) => { builder = rows; },
    activate: id => activated.push(id), focusActive() {}, closeTab: id => deleted.push(id),
  };
  vm.runInNewContext(terminals.slice(from, to), scope);
  scope.openMoreTabs({});
  const built = builder();
  assert.deepEqual(built.map(r => [r.id, r.type]), [
    ['managed', 'agent'], ['session', 'agent'], ['manual', 'agent'], ['shell', 'shell'], ['browser', ''],
  ]);
  assert.deepEqual(filterTabRows(built, 'type:agent').items.map(x => x.row.id), ['managed', 'session', 'manual']);
  assert.deepEqual(filterTabRows(built, 'type:shell').items.map(x => x.row.id), ['shell']);
  assert.deepEqual(filterTabRows(built, 'type:agent 等你回答').items.map(x => x.row.id), ['manual']);
  const target = filterTabRows(built, 'type:agent 手写').items[0].row;
  target.onActivate(); target.onDelete();
  assert.deepEqual(activated, ['manual']);
  assert.deepEqual(deleted, ['manual']);
  assert.equal(built.find(r => r.id === 'shell').title, 'Agent 控制台', 'visible misleading title is unchanged');
});
