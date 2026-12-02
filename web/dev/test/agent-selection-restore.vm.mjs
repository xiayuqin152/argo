// Session and team member selection survive the ordinary layout leaf round trip. The
// production AgentSessionPane and terminals.js leaf writer run without a
// browser, server or Agent process.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { HostScopedMap } from '../../js/host-client.js';
import { sanitizeUi } from '../../js/layout-model.js';
import { FOCUSABLE } from '../../js/focus.js';
import { teamFixture } from '../team-workspace-fixture.mjs';

const terminalsSource = fs.readFileSync(new URL('../../js/terminals.js', import.meta.url), 'utf8');
const clone = (value) => JSON.parse(JSON.stringify(value));
const flush = () => new Promise((resolve) => setImmediate(resolve));

function realPaneLeafWriter(context) {
  const line = (pattern) => pattern.exec(terminalsSource)[0].replace('export ', '');
  const start = terminalsSource.indexOf('export function savePaneLeaf(');
  assert.notEqual(start, -1, 'terminals.js exposes its layout leaf writer');
  const end = terminalsSource.indexOf('\n}\n', start) + 3;
  const source = [
    line(/^export const paneKey = .*$/m),
    line(/^const leaves = .*$/m),
    line(/^const leafKeys = .*$/m),
    line(/^const treeHasKey = .*$/m),
    line(/^const tabOf = .*$/m),
    terminalsSource.slice(start, end).replace('export ', ''),
  ].join('\n');
  return vm.runInContext(`${source}\nsavePaneLeaf;`, context);
}

// The list/back cases exercise ordinary sessions. Lead panes have a persistent
// outline and independent member reads; their contract is covered below using
// the same production renderer, navigation, API envelopes and leaf writer.
async function createHarness({ trackFocus = false, leader = false } = {}) {
  let writeLeaf, holdRenders = false, timerID = 0;
  const renders = [], timers = new Map();
  const f = await teamFixture({ members: [],
    writeLeaf: (...args) => writeLeaf(...args),
    deferPaneRender: (fn) => { if (!holdRenders) return false; renders.push(fn); return true; },
  });
  const { app, state, context, Element, util } = f;
  state.hostID = 'host-a';
  const focuses = [], saves = [], agentCalls = [], memberCalls = [];
  const saved = new Map(), details = new Map(), memberDetails = new Map(), missingMembers = new Set(), agentFailures = new Map();
  const heldAgents = [], heldMembers = [];
  let deferNextAgent = false, deferNextMember = false;
  const panes = new HostScopedMap(() => state.hostID);
  app.agents = new HostScopedMap(() => state.hostID);
  app.agentsByWs = new HostScopedMap(() => state.hostID);
  const scope = (host = state.hostID, ws = app.wsId) => `${host}/${ws}`;
  const freshUi = () => ({
    ctx: 'root:/repo', sidebarHidden: true,
    contexts: { 'root:/repo': { active: 'tab-team', futureField: { kept: true }, tabs: [{
      id: 'tab-team', focus: 'agent-session:shared@team',
      tree: { d: 'h', r: 0.37, a: { k: 'terminal', id: 'lead-terminal' },
        b: { k: 'agent-session', id: 'shared@team', run: 'shared', view: 'team', futureLeaf: { kept: true } } },
    }] } },
  });
  const saveUiNow = () => {
    saves.push(scope()); saved.set(scope(), clone(sanitizeUi(app.ui))); return true;
  };
  Object.assign(context, { app, panes, activeHostID: () => state.hostID, saveUiNow,
    setTimeout: (fn, ms) => { const id = ++timerID; timers.set(id, { fn, ms }); return id; },
    clearTimeout: (id) => timers.delete(id),
  });
  writeLeaf = realPaneLeafWriter(context);
  const { document } = context;
  const matches = Element.prototype.matches;
  Element.prototype.matches = function (selector) {
    // The shared inert DOM handles selectors used by the team. Add the exact
    // focus selector (and its comma-split branches used by querySelectorAll)
    // used by the production logical-focus helpers.
    if (selector === FOCUSABLE) return ['button', 'input', 'select', 'textarea'].includes(this.tagName) && !this.disabled
      || this.getAttribute('href') !== null || this.getAttribute('tabindex') !== null && this.getAttribute('tabindex') !== '-1';
    if (selector === 'button:not([disabled])') return this.tagName === 'button' && !this.disabled;
    if (selector === 'input:not([disabled])') return this.tagName === 'input' && !this.disabled;
    if (selector === '[tabindex]:not([tabindex="-1"])') return this.getAttribute('tabindex') !== null && this.getAttribute('tabindex') !== '-1';
    return matches.call(this, selector);
  };
  const focus = Element.prototype.focus;
  Element.prototype.focus = function (options) {
    focuses.push(this); this.focusOptions = options;
    if (trackFocus) focus.call(this);
  };
  const outside = util.h('input', { 'aria-label': '另一个 pane 的输入' });
  document.body.append(outside);
  f.state.agent = async (run) => {
    const host = state.hostID, ws = app.wsId;
    agentCalls.push([host, ws, run]);
    const failure = agentFailures.get(`${host}/${ws}/${run}`);
    const response = failure ? null : clone(details.get(`${host}/${ws}/${run}`));
    const answer = () => failure ? Promise.reject(failure) : response;
    if (!deferNextAgent) return answer();
    deferNextAgent = false;
    return new Promise((resolve) => heldAgents.push(() => resolve(answer())));
  };
  // Capture host/workspace and the server snapshot at request start. A late
  // answer must not read from the newly active scope or resurrect a deleted id.
  f.api.member = async (run, id, options) => {
    const key = `${scope()}/${run}/${id}`;
    memberCalls.push([state.hostID, app.wsId, run, String(id)]);
    const data = memberDetails.get(key), missing = missingMembers.has(key) || !data;
    if (deferNextMember) {
      deferNextMember = false;
      await new Promise((resolve) => heldMembers.push(resolve));
    }
    if (missing) throw Object.assign(new Error('gone'), { status: 404 });
    const result = clone(data);
    return options?.conditional ? { notModified: false, etag: '', data: result } : result;
  };
  function currentLeaf(run = 'shared', ui = app.ui) {
    const find = (node) => node?.k
      ? (node.k === 'agent-session' && node.run === run ? node : null)
      : (find(node?.a) || find(node?.b));
    return find(ui.contexts['root:/repo'].tabs[0].tree);
  }
  function activate(nextHost, ws) {
    state.hostID = nextHost; app.wsId = ws; app.ws = { id: ws, roots: [] };
    panes.clear(); app.agents.clear();
    for (const [key, detail] of details) if (key.startsWith(scope() + '/')) {
      app.agents.set(detail.run, { run: detail.run, ws, hostID: nextHost, leader, members: detail.members });
    }
    app.ui = clone(saved.get(scope()) || freshUi());
    return currentLeaf();
  }
  async function settle(pane) {
    for (let i = 0; i < 6; i++) await flush();
    assert.equal(pane.loading, false);
    assert.equal(pane.member?.loading || false, false);
  }
  async function open(run = 'shared', { hidden = false } = {}) {
    const pane = new f.agents.AgentSessionPane(currentLeaf(run), 'root:/repo');
    panes.set(pane.key, pane); document.body.append(pane.el);
    if (hidden) pane.el.offsetParent = null;
    await settle(pane);
    return pane;
  }
  return {
    app, document, outside, saves, focuses, agentCalls, memberCalls, currentLeaf, saved,
    dispatch: f.dispatch,
    addMemberAction() {
      f.agents.memberExtras.push((_m, _a, options) => options.detail
        ? util.h('button', { dataset: { key: 'member-action' } }, '详情操作') : null);
    },
    setDetail(host, ws, run, ids) {
      const prefix = `${host}/${ws}/${run}/`;
      for (const key of memberDetails.keys()) if (key.startsWith(prefix)) memberDetails.delete(key);
      const members = ids.map((id) => ({ id, name: id, status: 'active', changes: [] }));
      details.set(`${host}/${ws}/${run}`, { id: 'lead', run, ws, leader, changes: [], members });
      for (const member of members) memberDetails.set(`${host}/${ws}/${run}/${member.id}`, member);
      if (host === state.hostID && ws === app.wsId) {
        const card = app.agents.get(run);
        if (card) card.members = members;
      }
    },
    pruneSummary(host, ws, run, ids) {
      const detail = details.get(`${host}/${ws}/${run}`);
      detail.members = detail.members.filter((member) => ids.includes(member.id));
      if (host === state.hostID && ws === app.wsId) app.agents.get(run).members = detail.members;
    },
    removeMember(host, ws, run, id) { memberDetails.delete(`${host}/${ws}/${run}/${id}`); },
    addRun(run) {
      const tab = app.ui.contexts['root:/repo'].tabs[0];
      tab.tree.b = { d: 'v', r: 0.62, a: tab.tree.b,
        b: { k: 'agent-session', id: `${run}@team`, run, view: 'team', futureLeaf: { kept: true } } };
      const detail = details.get(`${scope()}/${run}`);
      app.agents.set(run, { run, leader, members: detail.members });
    },
    failMember(host, ws, run, id) { missingMembers.add(`${host}/${ws}/${run}/${id}`); },
    failAgent(host, ws, run, error) {
      const key = `${host}/${ws}/${run}`;
      if (error) agentFailures.set(key, error); else agentFailures.delete(key);
    },
    reopen(run = 'shared') {
      const tab = app.ui.contexts['root:/repo'].tabs[0], old = currentLeaf(run);
      const fresh = { k: 'agent-session', id: `${run}@team`, run, view: 'team' };
      const swap = (node) => node === old ? fresh : node?.k ? node : { ...node, a: swap(node.a), b: swap(node.b) };
      tab.tree = swap(tab.tree); panes.delete(`agent-session:${run}@team`); return open(run);
    },
    deferAgent() { deferNextAgent = true; },
    deferMember() { deferNextMember = true; },
    releaseMember() { assert.equal(heldMembers.length, 1); heldMembers.shift()(); },
    holdRenders() { holdRenders = true; },
    releaseRenders() { holdRenders = false; for (const render of renders.splice(0)) render(); },
    advance(ms) { for (const [id, timer] of [...timers]) if (timer.ms <= ms) { timers.delete(id); timer.fn(); } },
    releaseAgent() { assert.equal(heldAgents.length, 1, 'one old detail response is held'); heldAgents.shift()(); },
    activate, open, settle,
    async rebuild(nextHost = state.hostID, ws = app.wsId) { activate(nextHost, ws); return open(); },
  };
}

test('member click writes only its leaf and a layout round trip restores it without reloading on redraw', async () => {
  const f = await createHarness();
  f.setDetail('host-a', 'ws-a', 'shared', ['m7', 'm8']);
  f.activate('host-a', 'ws-a');
  let pane = await f.open();
  pane.openMember('m7');
  await f.settle(pane);
  assert.equal(pane.selected, 'm7');
  pane = await f.rebuild();
  assert.equal(pane.selected, 'm7');
  assert.equal(pane.member.data.id, 'm7');
  assert.equal(f.currentLeaf().memberId, 'm7');
  assert.deepEqual(f.currentLeaf().futureLeaf, { kept: true });
  assert.equal(f.app.ui.contexts['root:/repo'].tabs[0].tree.r, 0.37);
  assert.equal(f.app.ui.contexts['root:/repo'].futureField.kept, true);
  assert.equal(f.app.ui.sidebarHidden, true);
  const calls = [f.agentCalls.length, f.memberCalls.length, f.focuses.length];
  pane.render();
  pane.render();
  assert.deepEqual([f.agentCalls.length, f.memberCalls.length, f.focuses.length], calls, 'redraw neither rereads nor steals focus');
  const reads = f.agentCalls.length;
  f.setDetail('host-a', 'ws-a', 'shared', []);
  f.deferAgent();
  const oldLoad = pane.load();
  pane.onAgents(new Set(['shared']));
  assert.equal(pane.needsRefresh, true, 'the event marks the in-flight old snapshot for refresh');
  f.setDetail('host-a', 'ws-a', 'shared', ['m7', 'm8']);
  f.releaseAgent();
  await oldLoad;
  await f.settle(pane);
  assert.equal(f.agentCalls.length, reads + 2, 'the queued newest detail was read');
  assert.equal(pane.selected, 'm7', 'an outdated missing-member snapshot cannot clear the selection');
  assert.equal(pane.member.data.id, 'm7');
  assert.equal(f.currentLeaf().memberId, 'm7');
  pane.back();
  assert.equal(pane.selected, null);
  assert.equal(Object.hasOwn(f.currentLeaf(), 'memberId'), false);
  assert.deepEqual(f.currentLeaf().futureLeaf, { kept: true });
});

test('same run id keeps independent selections by workspace and host', async () => {
  const f = await createHarness();
  for (const [h, ws, id] of [['host-a', 'ws-a', 'm7'], ['host-a', 'ws-b', 'm8'], ['host-b', 'ws-a', 'm9']]) {
    f.setDetail(h, ws, 'shared', ['m7', 'm8', 'm9']);
    f.activate(h, ws);
    const pane = await f.open();
    pane.openMember(id);
    await f.settle(pane);
  }
  for (const [h, ws, id] of [['host-a', 'ws-a', 'm7'], ['host-a', 'ws-b', 'm8'], ['host-b', 'ws-a', 'm9']]) {
    const pane = await f.rebuild(h, ws);
    assert.equal(pane.run, 'shared');
    assert.equal(pane.selected, id, `${h}/${ws}`);
    assert.equal(f.currentLeaf().memberId, id);
  }
});

test('two runs in one layout write only their own member leaves', async () => {
  const f = await createHarness();
  f.setDetail('host-a', 'ws-a', 'shared', ['m7']);
  f.setDetail('host-a', 'ws-a', 'other', ['m8']);
  f.activate('host-a', 'ws-a');
  f.addRun('other');
  let shared = await f.open('shared');
  shared.openMember('m7');
  await f.settle(shared);
  let other = await f.open('other');
  other.openMember('m8');
  await f.settle(other);
  assert.equal(f.currentLeaf('shared').memberId, 'm7');
  assert.equal(f.currentLeaf('other').memberId, 'm8');
  f.activate('host-a', 'ws-a');
  shared = await f.open('shared');
  other = await f.open('other');
  assert.equal(shared.selected, 'm7');
  assert.equal(other.selected, 'm8');
  assert.deepEqual(f.memberCalls.at(-2).slice(0, 4), ['host-a', 'ws-a', 'shared', 'm7']);
  assert.deepEqual(f.memberCalls.at(-1).slice(0, 4), ['host-a', 'ws-a', 'other', 'm8']);
});

test('a restored member that no longer exists returns to the team default and clears the leaf', async () => {
  const f = await createHarness();
  f.setDetail('host-a', 'ws-a', 'shared', ['m7']);
  f.activate('host-a', 'ws-a');
  let pane = await f.open();
  pane.openMember('m7');
  await f.settle(pane);
  f.setDetail('host-a', 'ws-a', 'shared', []);
  const before = f.memberCalls.length;
  const focuses = f.focuses.length;
  pane = await f.rebuild();
  assert.equal(pane.selected, null);
  assert.equal(pane.member, null);
  assert.equal(Object.hasOwn(f.currentLeaf(), 'memberId'), false);
  assert.equal(f.memberCalls.length, before + 1, 'the member endpoint owns existence; its 404 clears the saved selection');
  assert.equal(f.focuses.length, focuses, 'background restore adds no focus move after explicit navigation');
  f.setDetail('host-a', 'ws-a', 'shared', ['m7']);
  pane.openMember('m7');
  await f.settle(pane);
  const reads = f.agentCalls.length;
  f.setDetail('host-a', 'ws-a', 'shared', []);
  f.deferAgent();
  const oldLoad = pane.load();
  pane.onAgents(new Set(['shared']));
  assert.equal(pane.needsRefresh, true);
  f.releaseAgent();
  await oldLoad;
  await f.settle(pane);
  assert.equal(f.agentCalls.length, reads + 2, 'the newest detail was read before cleanup');
  assert.equal(pane.selected, null, 'only the newest detail that still lacks the member clears selection');
  assert.equal(pane.member, null);
  assert.equal(Object.hasOwn(f.currentLeaf(), 'memberId'), false);
});

test('a member read that reports 404 also returns to the team default', async () => {
  const f = await createHarness();
  f.setDetail('host-a', 'ws-a', 'shared', ['m7']);
  f.activate('host-a', 'ws-a');
  const pane = await f.open();
  pane.openMember('m7');
  await f.settle(pane);
  f.failMember('host-a', 'ws-a', 'shared', 'm7');
  const focuses = f.focuses.length;
  await pane.load();
  await f.settle(pane);
  assert.equal(pane.selected, null);
  assert.equal(pane.member, null);
  assert.equal(Object.hasOwn(f.currentLeaf(), 'memberId'), false);
  assert.equal(f.focuses.length, focuses, 'a response adds no focus move when the pane does not own focus');
});

test('a restored member whose parent detail fails shows the failure, retries, and never leaks across scope or reopen', async () => {
  const f = await createHarness();
  f.setDetail('host-a', 'ws-a', 'shared', ['m7']);
  f.setDetail('host-b', 'ws-a', 'shared', ['m7']);
  f.activate('host-a', 'ws-a');
  f.app.agents.set('shared', { run: 'shared', leader: false });
  let pane = await f.open();
  pane.openMember('m7');
  await f.settle(pane);
  for (const [status, message] of [[404, '这个 Agent 的会话信息已经不存在了'], [503, 'service unavailable']]) {
    f.failAgent('host-a', 'ws-a', 'shared', Object.assign(new Error('service unavailable'), { status }));
    const members = f.memberCalls.length;
    pane = await f.rebuild();
    assert.equal(pane.selected, 'm7', `${status}: the restored selection stays`);
    assert.equal(pane.loading, false);
    assert.equal(pane.member.loading, false, `${status}: no spinner state is left behind`);
    assert.equal(pane.member.error, message);
    assert.equal(f.memberCalls.length, members, `${status}: no member read without a parent detail`);
    assert.match(pane.body.textContent, new RegExp(message));
    assert.doesNotMatch(pane.body.textContent, /正在读取成员信息/);
    assert.equal(f.currentLeaf().memberId, 'm7', `${status}: a parent failure keeps the saved leaf`);
    f.failAgent('host-a', 'ws-a', 'shared', null);
    pane.ensureOpen();
    await f.settle(pane);
    assert.equal(pane.detailError, '');
    assert.equal(pane.member.data.id, 'm7', `${status}: a retry restores the member`);
    assert.doesNotMatch(pane.body.textContent, /正在读取成员信息/);
  }
  // A held detail answer for host-a cannot touch host-b's layout or member.
  f.deferAgent();
  const late = pane.load();
  const otherLeaf = f.activate('host-b', 'ws-a');
  assert.equal(Object.hasOwn(otherLeaf, 'memberId'), false);
  const members = f.memberCalls.length;
  f.releaseAgent();
  await late;
  for (let i = 0; i < 6; i++) await new Promise((resolve) => setImmediate(resolve));
  assert.equal(f.memberCalls.length, members, 'the departed scope starts no member read');
  assert.equal(Object.hasOwn(f.currentLeaf(), 'memberId'), false);
  assert.equal(f.saved.get('host-a/ws-a') && f.currentLeaf('shared', f.saved.get('host-a/ws-a')).memberId, 'm7');
  // Closing the pane and opening the run again starts on the team default;
  // an old pane's late answer cannot write the new leaf.
  f.activate('host-a', 'ws-a');
  pane = await f.open();
  assert.equal(pane.selected, 'm7');
  f.deferAgent();
  const closed = pane.load();
  pane.dispose();
  const fresh = await f.reopen();
  assert.equal(fresh.selected, null);
  f.releaseAgent();
  await closed;
  await f.settle(fresh);
  assert.equal(fresh.selected, null);
  assert.equal(Object.hasOwn(f.currentLeaf(), 'memberId'), false);
});

// The scout's original focus reproduction now asserts the intended navigation
// behavior, using the real key handlers and the real logical focus helpers.
const keyed = (pane, key) => pane.body.querySelectorAll('[data-key]').find((el) => el.dataset.key === key);
const pressMember = (row, key) => {
  let prevented = false;
  row._on.keydown({ key, keyCode: 0, target: row, currentTarget: row, preventDefault() { prevented = true; } });
  assert.equal(prevented, true, 'Enter and Space suppress their browser default');
};

for (const key of ['Enter', ' ']) test(`member navigation with ${JSON.stringify(key)} restores the source row and list scroll`, async () => {
  const f = await createHarness({ trackFocus: true });
  f.setDetail('host-a', 'ws-a', 'shared', ['m7', 'm8']);
  f.activate('host-a', 'ws-a');
  const pane = await f.open();
  const source = keyed(pane, 'member:m7');
  assert.ok(source, 'the real team renderer exposes the source member');
  pane.body.scrollTop = 736;
  source.focus();
  f.deferMember();
  pressMember(source, key);
  assert.equal(f.document.activeElement?.textContent, '返回', 'explicit navigation immediately enters the detail controls');
  assert.equal(pane.body.scrollTop, 0);
  assert.equal(f.currentLeaf().memberId, 'm7');
  f.releaseMember();
  await f.settle(pane);
  assert.equal(f.document.activeElement?.dataset.key, 'member-back', 'the async member answer retains detail focus');
  pane.body.scrollTop = 41;
  f.setDetail('host-a', 'ws-a', 'shared', ['m8', 'm7']);
  pane.onAgents(new Set(['shared']));
  f.advance(500);
  await f.settle(pane);
  assert.equal(f.document.activeElement?.dataset.key, 'member-back', 'feed redraw retains the current detail control');
  assert.equal(pane.body.scrollTop, 41, 'same-view refresh retains detail scroll');
  f.document.activeElement.click();
  assert.equal(f.document.activeElement, keyed(pane, 'member:m7'), 'Back uses the member id even after reordering');
  assert.equal(pane.body.scrollTop, 736, 'Back restores the source list position');
  assert.equal(f.document.activeElement.focusOptions.preventScroll, true);
  assert.equal(Object.hasOwn(f.currentLeaf(), 'memberId'), false);
  f.setDetail('host-a', 'ws-a', 'shared', ['m8']);
  pane.onAgents(new Set(['shared'])); f.advance(500); await f.settle(pane);
  assert.equal(f.document.activeElement, keyed(pane, 'member-list'), 'a keyed list row that disappears never falls back to another member');
  assert.equal(pane.body.scrollTop, 736);
});

test('member and feed answers preserve another pane input after explicit navigation', async () => {
  const f = await createHarness({ trackFocus: true });
  f.setDetail('host-a', 'ws-a', 'shared', ['m7', 'm8']);
  f.activate('host-a', 'ws-a');
  const pane = await f.open();
  const source = keyed(pane, 'member:m7');
  source.focus(); f.deferMember(); pressMember(source, 'Enter');
  f.outside.focus();
  const focuses = f.focuses.length;
  f.releaseMember(); await f.settle(pane);
  pane.onAgents(new Set(['shared'])); f.advance(500); await f.settle(pane);
  assert.equal(f.document.activeElement, f.outside);
  assert.equal(f.focuses.length, focuses, 'async reads do not issue a focus call in another pane');
});

test('a feed keeps the current detail action instead of replaying the opening focus', async () => {
  const f = await createHarness({ trackFocus: true });
  f.addMemberAction();
  f.setDetail('host-a', 'ws-a', 'shared', ['m7', 'm8']);
  f.activate('host-a', 'ws-a');
  const pane = await f.open();
  pane.openMember('m7'); await f.settle(pane);
  keyed(pane, 'member-action').focus();
  pane.onAgents(new Set(['shared'])); f.advance(500); await f.settle(pane);
  assert.equal(f.document.activeElement, keyed(pane, 'member-action'));
});

test('automatic removal leaves another pane input focused', async () => {
  const f = await createHarness({ trackFocus: true });
  f.setDetail('host-a', 'ws-a', 'shared', ['m7', 'm8']);
  f.activate('host-a', 'ws-a');
  const pane = await f.open();
  pane.body.scrollTop = 520;
  pane.openMember('m7'); await f.settle(pane);
  f.outside.focus();
  const focuses = f.focuses.length;
  f.setDetail('host-a', 'ws-a', 'shared', ['m8']);
  pane.onAgents(new Set(['shared'])); f.advance(500); await f.settle(pane);
  assert.equal(pane.selected, null);
  assert.equal(pane.body.scrollTop, 520);
  assert.equal(f.document.activeElement, f.outside);
  assert.equal(f.focuses.length, focuses);
});

for (const cause of ['back', 'detail', '404']) test(`a removed source member exposes the list entrance (${cause})`, async () => {
  const f = await createHarness({ trackFocus: true });
  f.setDetail('host-a', 'ws-a', 'shared', ['m7', 'm8']);
  f.activate('host-a', 'ws-a');
  const pane = await f.open();
  pane.body.scrollTop = 520;
  const source = keyed(pane, 'member:m7');
  source.focus(); pressMember(source, 'Enter'); await f.settle(pane);
  // Back is an explicit action; the other two cases are asynchronous removal.
  const back = pane.body.querySelectorAll(FOCUSABLE).find(el => el.textContent === '返回');
  back.focus();
  if (cause === 'back') {
    pane.detail.members = pane.detail.members.filter(m => m.id !== 'm7');
    back.click();
  } else {
    if (cause === 'detail') f.setDetail('host-a', 'ws-a', 'shared', ['m8']);
    else f.failMember('host-a', 'ws-a', 'shared', 'm7');
    pane.onAgents(new Set(['shared'])); f.advance(500); await f.settle(pane);
  }
  assert.equal(pane.selected, null);
  const entrance = keyed(pane, 'member-list');
  assert.ok(entrance, 'the list has a stable programmatic focus entrance');
  assert.equal(f.document.activeElement, entrance, 'removal never chooses a different member by position');
  assert.equal(entrance.getAttribute('aria-label'), '子 Agent 记录');
  assert.equal(entrance.getAttribute('tabindex'), '-1');
  assert.equal(pane.body.scrollTop, 520);
  assert.equal(Object.hasOwn(f.currentLeaf(), 'memberId'), false);
  const reachable = entrance.querySelectorAll(FOCUSABLE);
  assert.ok(reachable.some(el => el.dataset.key === 'member:m8'), 'Tab can reach the remaining members');
});

for (const missing of [false, true]) test(`saved selection restores in a background pane without taking focus (missing=${missing})`, async () => {
  const f = await createHarness({ trackFocus: true });
  f.setDetail('host-a', 'ws-a', 'shared', missing ? [] : ['m7', 'm8']);
  f.activate('host-a', 'ws-a');
  f.currentLeaf().memberId = 'm7';
  f.outside.focus();
  const focuses = f.focuses.length;
  const pane = await f.open('shared', { hidden: true });
  assert.equal(pane.selected, 'm7');
  assert.equal(f.document.activeElement, f.outside);
  assert.equal(f.focuses.length, focuses);
  pane.el.offsetParent = {};
  pane.ensureOpen(); await f.settle(pane);
  assert.equal(pane.selected, missing ? null : 'm7');
  assert.equal(f.document.activeElement, f.outside);
  assert.equal(f.focuses.length, focuses, 'showing the restored pane does not replay navigation focus');
});

for (const moved of [false, true]) test(`deferred navigation focuses only while its user action still owns focus (moved=${moved})`, async () => {
  const f = await createHarness({ trackFocus: true });
  f.setDetail('host-a', 'ws-a', 'shared', ['m7', 'm8']);
  f.activate('host-a', 'ws-a');
  const pane = await f.open();
  const source = keyed(pane, 'member:m7');
  source.focus(); f.holdRenders(); pressMember(source, ' ');
  if (moved) f.outside.focus();
  f.releaseRenders(); await f.settle(pane);
  assert.equal(f.document.activeElement, moved ? f.outside : keyed(pane, 'member-back'));
});

// Team panes use the same exact leaf writer, but retain the outline while
// selecting a member. Cover that product contract explicitly alongside the
// ordinary-session list/back cases above.
test('team selections restore their exact leaves independently by host and workspace', async () => {
  const f = await createHarness({ leader: true, trackFocus: true });
  const choices = [['host-a', 'ws-a', 'm8'], ['host-a', 'ws-b', 'm9'], ['host-b', 'ws-a', 'm7']];
  for (const [host, ws, id] of choices) {
    f.setDetail(host, ws, 'shared', ['m7', 'm8', 'm9']);
    f.activate(host, ws);
    const pane = await f.open();
    assert.equal(pane.selected, 'm7', 'the first active member is the initial team selection');
    assert.equal(pane.detail.run, 'shared');
    assert.equal(pane.detail.ws, ws, 'the HTTP fixture supplies the real workspace identity');
    assert.equal(pane.readingLeaf, f.currentLeaf(), 'reading and saved selection use the exact layout leaf');
    pane.openMember(id); await f.settle(pane);
    assert.equal(pane.member.data.id, id);
    assert.equal(f.currentLeaf().memberId, id);
  }
  f.outside.focus();
  for (const [host, ws, id] of choices) {
    const focuses = f.focuses.length;
    const pane = await f.rebuild(host, ws);
    assert.equal(pane.selected, id, `${host}/${ws}`);
    assert.equal(pane.member.data.id, id);
    assert.equal(keyed(pane, 'member:' + id).getAttribute('aria-current'), 'true');
    assert.equal(f.currentLeaf().memberId, id);
    assert.deepEqual(f.currentLeaf().futureLeaf, { kept: true });
    assert.equal(f.document.activeElement, f.outside);
    assert.equal(f.focuses.length, focuses, 'restoration never replays explicit navigation focus');
  }
});

test('team summary pruning and Lead failures retain a selected execution until its own 404', async () => {
  const f = await createHarness({ leader: true, trackFocus: true });
  f.setDetail('host-a', 'ws-a', 'shared', ['m7', 'm8']);
  f.activate('host-a', 'ws-a');
  const pane = await f.open();
  pane.openMember('m8'); await f.settle(pane);
  f.pruneSummary('host-a', 'ws-a', 'shared', ['m7']);
  await pane.load(); await f.settle(pane);
  assert.equal(keyed(pane, 'member:m8'), undefined, 'a pruned summary does not invent an outline row');
  assert.equal(pane.selected, 'm8');
  assert.equal(pane.member.data.id, 'm8', 'the authoritative execution endpoint still returns this member');
  assert.equal(f.currentLeaf().memberId, 'm8');
  assert.match(keyed(pane, 'team-selection').textContent, /m8/);
  f.outside.focus();
  const focuses = f.focuses.length;
  for (const status of [404, 503]) {
    f.failAgent('host-a', 'ws-a', 'shared', Object.assign(new Error('Lead unavailable'), { status }));
    const reads = f.memberCalls.length;
    await pane.load(); await f.settle(pane);
    assert.equal(f.memberCalls.length, reads + 1, 'the selected execution reads independently of Lead');
    assert.equal(pane.detailError, status === 404 ? '这个 Agent 的会话信息已经不存在了' : 'Lead unavailable');
    assert.equal(pane.selected, 'm8');
    assert.equal(pane.member.data.id, 'm8');
    assert.equal(pane.member.error, '');
    assert.equal(f.currentLeaf().memberId, 'm8');
    assert.match(keyed(pane, 'team-selection').textContent, /m8/);
  }
  f.removeMember('host-a', 'ws-a', 'shared', 'm8');
  await pane.loadMember('m8'); await f.settle(pane);
  assert.equal(pane.selected, null, 'only the execution 404 invalidates this saved selection');
  assert.equal(pane.member, null);
  assert.equal(Object.hasOwn(f.currentLeaf(), 'memberId'), false);
  assert.equal(pane.body.querySelectorAll('[aria-current="true"]').length, 0, 'the retired member leaves no current worker');
  assert.equal(f.document.activeElement, f.outside);
  assert.equal(f.focuses.length, focuses, 'background refresh and invalidation preserve another pane input');
});

for (const key of ['Enter', ' ']) test(`team navigation with ${JSON.stringify(key)} retains its outline focus and independent scroll`, async () => {
  const f = await createHarness({ leader: true, trackFocus: true });
  f.setDetail('host-a', 'ws-a', 'shared', ['m7', 'm8']);
  f.activate('host-a', 'ws-a');
  const pane = await f.open(), source = keyed(pane, 'member:m8');
  const outline = keyed(pane, 'team-outline');
  outline.scrollTop = 736;
  keyed(pane, 'team-selection').scrollTop = 41;
  source.focus(); f.deferMember(); pressMember(source, key);
  assert.equal(f.document.activeElement, keyed(pane, 'member:m8'));
  assert.equal(pane.selected, 'm8');
  assert.equal(f.currentLeaf().memberId, 'm8');
  assert.equal(keyed(pane, 'team-outline'), outline);
  assert.equal(outline.scrollTop, 736, 'member navigation retains the outline position');
  assert.equal(keyed(pane, 'team-selection').scrollTop, 0, 'a new selected member starts at the top');
  const focuses = f.focuses.length;
  f.releaseMember(); await f.settle(pane);
  assert.equal(pane.member.data.id, 'm8');
  assert.equal(f.document.activeElement, keyed(pane, 'member:m8'));
  assert.equal(f.focuses.length, focuses, 'the member response does not replay navigation');
  f.outside.focus();
  pane.onAgents(new Set(['shared'])); f.advance(500); await f.settle(pane);
  assert.equal(pane.member.data.id, 'm8');
  assert.equal(f.document.activeElement, f.outside);
  assert.equal(outline.scrollTop, 736);
});
