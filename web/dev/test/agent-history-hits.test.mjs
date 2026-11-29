import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { snippetParts, matchRoleLabel } from '../../js/sessions-model.js';
import { vaultKey } from '../../js/session-vault-model.js';
import { historyTitle, historyPreview, historyRowMeta } from '../../js/agent-history-model.js';

const read = (file) => fs.readFileSync(new URL(`../../js/${file}`, import.meta.url), 'utf8');
const plain = (value) => JSON.parse(JSON.stringify(value));
const favorites = {};
vm.runInNewContext(read('session-favorites.js').replace(/^import .*;\n/gm, '').replace(/^export /gm, '') + '\nthis.sameFavorite = sameFavorite;', favorites);
const { sameFavorite } = favorites;
const session = { source: 'private-source', id: 'fixture', engine: 'claude', ws: 'target', context: 'root:/target', title: 'Private fixture', matches: [
  { offset: 123, role: 'user', snippet: '😀 找到 needle <img>', ranges: [[5, 11]] },
  { offset: 456, role: 'assistant', snippet: 'Second needle message', ranges: [[7, 13]] },
] };

function rowHarness() {
  const emitted = [], notices = [];
  const h = (selector, props, ...children) => {
    if (!props || typeof props !== 'object' || Array.isArray(props) || props.selector) { children.unshift(props); props = {}; }
    return { selector, props, children: children.flat().filter((c) => c != null) };
  };
  const source = read('agent-history.js');
  const context = vm.createContext({
    h, icon: () => null, cliLogo: () => null, sessionFavoriteButton: () => null, sessionDragAttrs: () => ({}),
    sameFavorite, rows: [session], snippetParts, matchRoleLabel, vaultKey, historyTitle, historyPreview, historyRowMeta, timeTag: () => null,
    selectedKey: '', host: 'source-host', currentHost() { return context.host; }, hostIsActive: () => true,
    resultQuery: 'needle', bus: { emit: (...args) => emitted.push(args) }, toast: (...args) => notices.push(args),
    listEl: { querySelectorAll: () => [] },
  });
  vm.runInContext(source.slice(source.indexOf('function rowAction('), source.indexOf('\nfunction groupHeader(')), context);
  const nodes = (node) => node && typeof node === 'object' ? [node, ...node.children.flatMap(nodes)] : [];
  const text = (node) => typeof node === 'string' ? node : node?.children.map(text).join('') || '';
  const click = (node) => node.props.onclick({ stopPropagation() {} });
  return { context, emitted, notices, nodes, text, click };
}

test('history snippets show rune-safe highlights and keep their source host/query when clicked', () => {
  const h = rowHarness(), row = h.context.rowNode(session);
  const snippets = h.nodes(row).filter((n) => n.selector === 'button.vault-snippet.session-snippet');
  assert.equal(snippets.length, 2);
  assert.equal(h.text(snippets[0]), '你😀 找到 needle <img>');
  assert.equal(h.text(h.nodes(snippets[0]).find((n) => n.selector === 'mark')), 'needle');
  assert.equal(h.text(snippets[1]), 'AgentSecond needle message');
  h.context.resultQuery = 'new input';
  h.context.host = 'another-host';
  h.click(snippets[1]);
  assert.deepEqual(plain(h.emitted), [['session-open', {
    hostID: 'source-host', session, ws: 'target', ctx: 'root:/target', match: session.matches[1], query: 'needle',
  }]]);
  h.click(h.nodes(row).find((n) => n.props['aria-label'] === '查看记录'));
  assert.equal(h.emitted[1][1].match.offset, 123, 'the record button opens the first body hit');
  assert.equal(h.emitted[1][1].query, 'needle');
  row.props.onkeydown({ key: 'Enter', target: { closest: () => null }, preventDefault() {} });
  assert.equal(h.emitted[2][1].match.offset, 123, 'keyboard opening uses the same first hit');
  assert.equal(h.emitted[2][1].hostID, 'source-host');
});

test('the record menu keeps the result query while its detail read is pending', async () => {
  const h = rowHarness();
  let items;
  Object.assign(h.context, {
    apiFor: () => ({ sessionDetails: async () => { h.context.resultQuery = 'a newer result'; return { ...session }; } }),
    chosen: () => '', contextMenu: (_x, _y, menu) => { items = menu; },
  });
  const source = read('agent-history.js');
  vm.runInContext(source.slice(source.indexOf('async function showMore('), source.indexOf('// ---------- UI ----------')), h.context);
  await h.context.showMore(session, { getBoundingClientRect: () => ({ left: 0, bottom: 0 }) });
  items.find((item) => item.label === '查看记录').onClick();
  assert.equal(h.emitted[0][1].query, 'needle');
  assert.equal(h.emitted[0][1].match.offset, 123);
});

test('unassigned history snippets preserve the existing read boundary', () => {
  const h = rowHarness(), unassigned = { ...session, ws: '' };
  const row = h.context.rowNode(unassigned);
  const snippets = h.nodes(row).filter((n) => n.selector === 'button.vault-snippet.session-snippet');
  assert.ok(snippets.every((n) => n.props.disabled));
  h.context.openRecord(unassigned, { match: session.matches[1] });
  assert.equal(h.emitted.length, 0);
  assert.match(h.notices[0][0], /没有归属工作区/);
});

function navigation({ duringSwitch } = {}) {
  const steps = [], opened = [];
  const context = vm.createContext({
    host: 'initial-host', app: { wsId: 'initial', workspaces: [{ id: 'initial' }, { id: 'target' }] },
    activeHostID() { return context.host; },
    async focusHost(id, opts) { steps.push(['host', id, opts.ws]); context.host = id; },
    async switchWorkspace(ws, ctx) { steps.push(['workspace', ws, ctx]); context.app.wsId = ws; await duringSwitch?.(context); },
    openSessionView: (...args) => opened.push(plain(args)), toast: () => {},
    bus: { on: (_event, fn) => { context.open = fn; } },
  });
  const source = read('main.js'), start = source.indexOf('let sessionOpenSeq = 0;');
  vm.runInContext(source.slice(start, source.indexOf('\n});', start) + 4), context);
  return { context, steps, opened };
}

test('history navigation forwards the exact match after its source host and workspace are focused', async () => {
  const h = navigation();
  await h.context.open({ hostID: 'source-host', session, match: session.matches[1], query: 'needle' });
  assert.deepEqual(h.steps, [['host', 'source-host', 'target'], ['workspace', 'target', 'root:/target']]);
  assert.deepEqual(h.opened, [[session, { ws: 'target', ctx: 'root:/target', match: session.matches[1], query: 'needle' }]]);
});

test('a host move during workspace loading wins over the old search navigation', async () => {
  const h = navigation({ duringSwitch: (context) => { context.host = 'later-host'; } });
  await h.context.open({ hostID: 'source-host', session, match: session.matches[0], query: 'needle' });
  assert.equal(h.opened.length, 0);
});

test('the second hit wins while the first hit is still waiting for the same workspace', async () => {
  let release;
  const loading = new Promise((resolve) => { release = resolve; });
  const h = navigation({ duringSwitch: () => loading });
  h.context.host = 'source-host';
  const first = h.context.open({ hostID: 'source-host', session, match: session.matches[0], query: 'needle' });
  assert.equal(h.context.app.wsId, session.ws);
  await h.context.open({ hostID: 'source-host', session, match: session.matches[1], query: 'needle' });
  release();
  await first;
  assert.deepEqual(h.opened.map(([, options]) => options.match.offset), [456]);
});

test('the existing session viewer reuses one tab and jumps to a second history hit', () => {
  const panes = [], jumps = [], revealed = [];
  const context = vm.createContext({
    pendingJumps: new Map(), app: { wsId: 'target' }, toast: () => {}, allPanes: () => panes,
    revealPane: (key) => revealed.push(key),
    addPane: (leaf) => {
      const pane = { key: 'session:' + leaf.id, jump: (jump) => jumps.push(plain(jump)) };
      panes.push(pane);
      jumps.push(plain(context.pendingJumps.get(pane.key)));
      return pane;
    },
  });
  const source = read('session-view.js');
  vm.runInContext(source.slice(source.indexOf('export function sessionPaneKey('), source.indexOf('\nclass SessionPane')).replace(/^export /gm, ''), context);
  for (const match of session.matches) context.openSessionView(session, { ws: session.ws, ctx: session.context, match, query: 'needle' });
  assert.equal(panes.length, 1);
  assert.deepEqual(jumps, session.matches.map((match) => ({ match, query: 'needle' })));
  assert.deepEqual(revealed, ['session:claude:fixture:private-source', 'session:claude:fixture:private-source']);
  assert.equal(context.pendingJumps.size, 0);
  context.openSessionView({ ...session, source: 'another-source' }, { ws: session.ws, ctx: session.context, match: session.matches[0], query: 'needle' });
  assert.equal(panes.length, 2, 'another physical source has its own viewer');
  assert.equal(panes[1].key, 'session:claude:fixture:another-source');
  assert.deepEqual(jumps.at(-1), { match: session.matches[0], query: 'needle' });
});
