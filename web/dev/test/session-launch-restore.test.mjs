// Production resume callers with in-memory APIs only; no browser or process.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { beginNavigation } from '../../js/navigation.js';
import { resumeProfile } from '../../js/resume-paste-model.js';

const sourceRoot = new URL('../../js/', import.meta.url);
const read = name => fs.readFileSync(new URL(name, sourceRoot), 'utf8');
const plain = value => JSON.parse(JSON.stringify(value));

function launchFixture() {
  const calls = [], dialogs = [];
  const backend = {
    resumeCheck: async (id, body) => { calls.push(['check', id, plain(body)]); return { leader: true, codexContext: { windowTokens: 1200 } }; },
    resumeSession: async (id, body) => { calls.push(['resume', id, plain(body)]); return { id: 'new' }; },
    forkSession: async (id, body) => { calls.push(['fork', id, plain(body)]); return { id: 'forked' }; },
  };
  const sandbox = {
    app: { wsId: 'ws' }, focusRef: () => ({ hostID: 'host', wsID: 'ws' }), stillFocused: () => true, beginNavigation,
    apiFor: () => backend, codexContextDialog: async options => { dialogs.push(plain(options)); return {}; },
    adoptTerminal: () => ({ key: 'new' }), revealPane: () => {}, placePaneTabBefore: () => {}, openTerminal: async () => true,
    sessionDropPlacement: vm.runInNewContext(read('session-drop-model.js').replace(/^export /gm, '') + '\nsessionDropPlacement'),
  };
  const source = read('sessions.js').replace(/^import [^;]+;\n/gm, '').replace(/^export /gm, '');
  const launch = vm.runInNewContext(source + '\nlaunchNativeSession', sandbox);
  return { launch, calls, dialogs, sandbox };
}

test('history default resumes saved LD options without replacing the saved profile', async () => {
  for (const engine of ['codex', 'claude']) {
    const f = launchFixture();
    await f.launch({ id: 'native', engine, source: 'home-a', profile: 'saved', context: 'root:/repo' }, 'resume', 'ws', { newTab: true });
    const request = f.calls.at(-1);
    assert.equal(request[0], 'resume');
    assert.equal(Object.hasOwn(request[2], 'profile'), false, 'automatic preselection must restore the saved launch snapshot');
    assert.equal(Object.hasOwn(request[2], 'leader'), false);
    assert.equal(Object.hasOwn(request[2], 'codexContext'), false, 'unchanged LD options inherit on the server');
    assert.equal(request[2].newTab, true);
    assert.ok(f.calls.every(call => call[2].source === 'home-a'), 'preflight and resume must keep the selected physical source');
    if (engine === 'codex') assert.deepEqual(f.dialogs[0].initial, { windowTokens: 1200 });
    else assert.equal(f.dialogs.length, 0);
  }
});

test('an explicit new CLI or context update wins; fork keeps its own launch choices', async () => {
  const f = launchFixture();
  const session = { id: 'native', engine: 'codex', profile: 'saved' };
  await f.launch(session, 'resume', 'ws', { profile: 'new-choice', codexContext: null });
  assert.equal(f.calls.at(-1)[2].profile, 'new-choice');
  assert.equal(f.calls.at(-1)[2].codexContext, null);
  assert.equal(f.dialogs.length, 0);
  await f.launch(session, 'resume', 'ws', { profile: 'saved' });
  assert.equal(f.calls.at(-1)[2].profile, 'saved', 'an explicit same-name choice must reach the API');
  await f.launch(session, 'fork', 'ws', { profile: 'saved' });
  assert.deepEqual(f.calls.at(-1), ['fork', 'native', { ws: 'ws', engine: 'codex', profile: 'saved' }]);
  await f.launch({ id: 'unmanaged', engine: 'claude' }, 'resume', 'ws', { profile: 'chosen' });
  assert.equal(f.calls.at(-1)[2].profile, 'chosen', 'a session without recorded CLI still requires the user choice');
});

function mainDispatcher(f) {
  const source = read('main.js');
  const start = source.indexOf("bus.on('session-launch',");
  const end = source.indexOf('\n});', start) + '\n});'.length;
  assert.ok(start >= 0 && end > start);
  let handler;
  Object.assign(f.sandbox, {
    bus: { on: (_name, fn) => { handler = fn; } },
    activeHostID: () => 'host', focusHost: async () => {},
    switchWorkspace: async ws => { f.sandbox.app.wsId = ws; },
    toast: () => {}, toastError: (_prefix, error) => { throw error; },
  });
  f.sandbox.app.workspaces = [{ id: 'ws' }, { id: 'away' }];
  vm.runInNewContext(source.slice(start, end), f.sandbox);
  return handler;
}

test('session-launch does not revive after a workspace round trip during its switch', async () => {
  const f = launchFixture(), dispatch = mainDispatcher(f);
  let finish;
  f.sandbox.switchWorkspace = () => new Promise(resolve => { finish = resolve; });
  const pending = dispatch({ hostID: 'host', session: { id: 'older', engine: 'claude' }, mode: 'resume', ws: 'away' });
  f.sandbox.beginNavigation();
  f.sandbox.app.wsId = 'ws';
  f.sandbox.app.wsId = 'away';
  finish();
  await pending;
  assert.equal(f.calls.some(([name]) => name === 'resume'), false);
});

function eventRelay(f) {
  const dispatch = mainDispatcher(f), pending = [];
  return {
    bus: { emit: (name, payload) => { assert.equal(name, 'session-launch'); pending.push(dispatch(payload)); } },
    settled: () => Promise.all(pending),
  };
}

test('vault picker preserves default versus explicit same-name intent through local and workspace launches', async () => {
  const source = read('session-vault.js');
  const chosen = source.match(/^  const chosen = .*;$/m)?.[0];
  const pickerCode = source.match(/picker\.value = chosen\(s\); picker\.onchange = .*?\};/)?.[0];
  const start = source.indexOf('  const resume = async (s, newTab, drop = null) => {');
  const end = source.indexOf('  const clearDetail = ', start);
  assert.ok(chosen && pickerCode && start >= 0 && end > start);
  for (const engine of ['claude', 'codex']) for (const crossWorkspace of [false, true]) {
    for (const choices of [[], ['other'], ['other', 'saved']]) {
      const f = launchFixture(), relay = eventRelay(f), picked = new Map(), picker = { value: '' };
      const s = { id: 'native', engine, profile: 'saved', ws: crossWorkspace ? 'away' : 'ws' };
      const sandbox = {
        picked, picker, s, vaultKey: session => session.id, loadDetail: () => {}, safe: () => true,
        at: { wsID: 'ws' }, vaultResumeTarget: () => ({ ws: s.ws, context: 'root:/repo' }),
        launchNativeSession: f.launch, toast: () => {}, bus: relay.bus,
      };
      const resume = vm.runInNewContext(chosen + '\n' + pickerCode + '\n' + source.slice(start, end) + '\nresume', sandbox);
      for (const value of choices) { picker.value = value; picker.onchange(); }
      await resume(s, !crossWorkspace); await relay.settled();
      const body = f.calls.at(-1)[2];
      assert.equal(body.profile, choices.at(-1), `vault ${engine} explicit choice ${choices.join(' → ')} must survive`);
      assert.equal(body.ws, s.ws);
      assert.equal(Object.hasOwn(body, 'leader'), false);
    }
  }
});

test('history panel sends only real profile choices through the workspace event', async () => {
  const source = read('agent-history.js');
  const start = source.indexOf('function chosen(s) {');
  const end = source.indexOf('\nfunction showLocation(', start);
  assert.ok(start >= 0 && end > start);
  for (const engine of ['claude', 'codex']) for (const choice of [undefined, 'other', 'saved']) {
    const f = launchFixture(), relay = eventRelay(f), picked = new Map();
    const s = { id: 'native', engine, profile: 'saved', ws: 'away' };
    if (choice !== undefined) picked.set(`host\0${s.id}`, choice);
    const sandbox = {
      picked, vaultKey: session => session.id, currentHost: () => 'host', hostIsActive: () => false,
      app: f.sandbox.app, bus: relay.bus, toast: () => {}, vaultResumeTarget: () => ({ ws: 'away', context: 'root:/repo' }),
    };
    const resume = vm.runInNewContext(source.slice(start, end) + '\nresumeSession', sandbox);
    await resume(s); await relay.settled();
    assert.equal(f.calls.at(-1)[2].profile, choice, `history ${engine} must preserve explicit intent`);
  }
});

function historyFixture(engine, { profiles = [], fetched = profiles, selection, answer = 'resume', active = true } = {}) {
  const f = launchFixture(), relay = eventRelay(f), picked = new Map(), dialogs = [], warnings = [], events = [];
  const model = read('sessions-model.js').replace(/^import [^;]+;\n/gm, '').replace(/^export /gm, '');
  const sessionCliChoice = vm.runInNewContext(model + '\nsessionCliChoice', {});
  let select, profileReads = 0;
  const h = (tag, props, ...children) => {
    if (!props || typeof props !== 'object' || Array.isArray(props) || props.tag) { children.unshift(props); props = {}; }
    const node = { tag, ...props, children: children.flat().filter(Boolean) };
    if (tag.startsWith('select')) { select = node; node.value = node.children[0]?.value || ''; }
    return node;
  };
  const sandbox = {
    picked, profiles, sessionCliChoice, cliLabel: name => name, h,
    profilesFor: async () => { profileReads++; return fetched; },
    modal: async options => { dialogs.push(options); if (selection !== undefined) select.value = selection; return answer; },
    vaultKey: s => s.id, currentHost: () => 'host', hostIsActive: () => active,
    app: f.sandbox.app, toast: (...args) => warnings.push(args),
    bus: { emit: (name, payload) => { events.push(plain(payload)); relay.bus.emit(name, payload); } },
    vaultResumeTarget: (_s, ws) => ({ ws, context: 'root:/repo' }),
    selectedKey: '', resultQuery: '', historyRowMeta: () => ({ name: engine, messages: 1 }),
    historyTitle: () => 'history', historyPreview: () => '', timeTag: () => null,
    icon: () => null, cliLogo: () => null, sessionFavoriteButton: () => null,
    sessionDragAttrs: (s, { onDrop }) => ({ ondrop: target => onDrop(s, target) }),
  };
  const source = read('agent-history.js');
  const actions = source.slice(source.indexOf('function chosen(s) {'), source.indexOf('\nfunction showLocation('));
  const rows = source.slice(source.indexOf('function rowAction('), source.indexOf('\nfunction rowKeydown('));
  const api = vm.runInNewContext(actions + '\n' + rows + '\n({ resumeSession, rowNode })', sandbox);
  return { ...f, ...api, picked, dialogs, warnings, events, settled: relay.settled, reads: () => profileReads };
}

const historyProfiles = (engine, secondAvailable = false) => [
  { name: 'available', engine, available: true },
  { name: 'second', engine, available: secondAvailable },
  { name: 'other-home', engine, available: true },
  { name: 'hidden', engine, available: true, hidden: true },
  { name: 'other-engine', engine: engine === 'claude' ? 'codex' : 'claude', available: true },
];
const unknownHistory = engine => ({ id: 'native', engine, profile: '', ws: 'away', resumeProfiles: ['available', 'second', 'hidden'] });

test('history unknown CLI forwards its sole usable candidate without a dialog', async () => {
  for (const engine of ['claude', 'codex']) for (const active of [true, false]) for (const cached of [true, false]) {
    const profiles = historyProfiles(engine), s = unknownHistory(engine);
    const f = historyFixture(engine, { profiles: cached ? profiles : [], fetched: profiles, active });
    await f.resumeSession(s); await f.settled();
    assert.equal(f.calls.at(-1)[2].profile, undefined, 'automatic candidate must not be an explicit profile override');
    assert.equal(f.calls.at(-1)[2].autoProfile, 'available', 'unique available CLI must reach the request as a candidate');
    assert.equal(f.calls.at(-1)[2].ws, active ? 'ws' : 'away');
    assert.equal(f.calls.at(-1)[2].newTab, true);
    assert.equal(f.dialogs.length, 0, 'a sole usable candidate needs no new confirmation');
    assert.equal(f.picked.size, 0, 'automatic resolution must not masquerade as a later user override');
    assert.equal(f.reads(), cached ? 0 : 1);
  }
});

test('history unknown CLI keeps the existing multiple-candidate picker and forwards its choice', async () => {
  for (const engine of ['claude', 'codex']) {
    const f = historyFixture(engine, { profiles: historyProfiles(engine, true), selection: 'second' });
    await f.resumeSession(unknownHistory(engine)); await f.settled();
    assert.equal(f.dialogs.length, 1);
    assert.equal(f.calls.at(-1)[2].profile, 'second');
    assert.equal(f.picked.get('host\0native'), 'second');
    assert.deepEqual(f.dialogs[0].body.children.at(-1).children.map(o => o.value), ['available', 'second']);
  }
});

test('history with no usable CLI warns and sends no launch request', async () => {
  for (const engine of ['claude', 'codex']) {
    const profiles = historyProfiles(engine).map(p => ({ ...p, available: false }));
    const f = historyFixture(engine, { profiles });
    await f.resumeSession(unknownHistory(engine)); await f.settled();
    assert.equal(f.calls.length, 0);
    assert.equal(f.events.length, 0);
    assert.equal(f.dialogs.length, 0);
    assert.equal(f.warnings[0][1], 'warn');
    assert.match(f.warnings[0][0], /没有可用于续接这个会话的 CLI/);
  }
});

test('history cancelling the existing CLI picker leaves the session unopened', async () => {
  for (const engine of ['claude', 'codex']) {
    const f = historyFixture(engine, { profiles: historyProfiles(engine, true), answer: null, selection: 'second' });
    await f.resumeSession(unknownHistory(engine)); await f.settled();
    assert.equal(f.dialogs.length, 1);
    assert.equal(f.calls.length, 0);
    assert.equal(f.events.length, 0);
    assert.equal(f.picked.size, 0);
  }
});

test('history row resume and drop handlers both preserve unknown and known CLI intent', async () => {
  for (const engine of ['claude', 'codex']) for (const entry of ['button', 'drop']) {
    for (const [profile, explicit] of [['', false], ['available', false], ['available', true]]) {
      const f = historyFixture(engine, { profiles: historyProfiles(engine) });
      const s = { ...unknownHistory(engine), profile };
      if (explicit) f.picked.set(`host\0${s.id}`, 'available');
      const row = f.rowNode(s), drop = { anchor: 'pane', mode: 'tab-before' };
      if (entry === 'drop') await row.ondrop(drop);
      else {
        const button = row.children[0].children[1].children.find(n => n['aria-label'] === '在新终端里续接');
        assert.equal(button.disabled, false);
        await button.onclick({ stopPropagation() {} });
      }
      await f.settled();
      assert.equal(f.calls.at(-1)[2].profile, explicit ? 'available' : undefined);
      assert.equal(f.calls.at(-1)[2].autoProfile, !profile && !explicit ? 'available' : undefined);
      assert.equal(f.dialogs.length, 0);
      assert.deepEqual(f.events[0].drop, entry === 'drop' ? drop : undefined);
    }
  }
});

function productionAPI(f) {
  const source = read('api.js');
  const qs = source.match(/^export const qs = \(o\) => \{[\s\S]*?^\};/m)?.[0].replace('export ', '');
  const methods = ['resumeCheck', 'resumeSession', 'forkSession'].map(name => source.match(new RegExp(`^  ${name}: .*`, 'm'))?.[0]);
  assert.ok(qs && methods.every(Boolean));
  const start = source.indexOf('  const launchRequest = async');
  const end = source.indexOf('  return {', start);
  assert.ok(start >= 0 && end > start);
  const requests = [];
  const api = vm.runInNewContext(qs + '\n' + source.slice(start, end) + '\n({' + methods.join('\n') + '})', {
    URLSearchParams, enc: encodeURIComponent, ApiError: Error,
    req: async (method, path, body) => {
      requests.push({ method, path, ...(body ? { body: plain(body) } : {}) });
      if (path === '/api/health') return { capabilities: ['agents.await-viewer'] };
      return method === 'GET' ? { leader: true, codexContext: { windowTokens: 1200 } } : { id: 'new' };
    },
  });
  f.sandbox.apiFor = () => api;
  return requests;
}

test('history default automatic and explicit intents survive the real API without trusting missing-profile metadata', async () => {
  for (const engine of ['claude', 'codex']) for (const kind of ['known', 'removed', 'unknown']) for (const explicit of [false, true]) {
    const f = historyFixture(engine, { profiles: historyProfiles(engine) });
    const s = { ...unknownHistory(engine), ...(kind === 'known' ? { profile: 'available' } : kind === 'removed' ? { profileMissing: 'original' } : {}) };
    if (explicit) f.picked.set(`host\0${s.id}`, 'available');
    const requests = productionAPI(f);
    await f.resumeSession(s); await f.settled();
    const body = requests.at(-1).body;
    assert.equal(body.profile, explicit ? 'available' : undefined, 'automatic candidate must not be an explicit profile override');
    assert.equal(body.autoProfile, !explicit && kind !== 'known' ? 'available' : undefined);
    assert.equal(f.dialogs.length, 0);
    assert.equal(f.picked.has(`host\0${s.id}`), explicit);
    if (engine === 'codex') {
      const query = new URL(requests[0].path, 'http://fixture').searchParams;
      assert.equal(query.get('profile'), body.profile || null);
      assert.equal(query.get('autoProfile'), body.autoProfile || null);
      assert.equal(query.get('newTab'), '1');
      assert.equal(query.get('context'), body.context);
      assert.equal(query.get('ws'), body.ws);
      assert.equal(query.get('engine'), engine);
    } else assert.equal(requests.filter(r => r.path.includes('/resume-check?')).length, 0);
  }
});

test('transcript picker distinguishes its automatic value from user changes including back to the original CLI', async () => {
  const source = read('session-view.js');
  const pickerCode = source.match(/^    this\.cliEl = h\('select\.text\.session-cli'.*$/m)?.[0];
  const start = source.indexOf('  async launch(mode, button) {');
  const end = source.indexOf('\n  }\n}', start) + '\n  }'.length;
  assert.ok(pickerCode && start >= 0 && end > start);
  const method = source.slice(start, end).replace('  async launch(', 'async function launch(');
  for (const engine of ['claude', 'codex']) for (const crossWorkspace of [false, true]) {
    for (const choices of [[], ['other'], ['other', 'saved']]) {
      const f = launchFixture(), relay = eventRelay(f);
      const pane = { engine, sid: 'native', source: 'home-b', session: { context: 'root:/repo' }, ctx: 'root:/repo', ws: crossWorkspace ? 'away' : 'ws', external: false, cliPicked: false };
      const sandbox = { pane, h: (_tag, props) => ({ ...props, value: 'saved' }), app: f.sandbox.app, launchNativeSession: f.launch, bus: relay.bus, toast: () => {} };
      vm.runInNewContext('(function () {' + pickerCode + '\n}).call(pane)', sandbox);
      for (const value of choices) { pane.cliEl.value = value; pane.cliEl.onchange?.(); }
      const launch = vm.runInNewContext('(' + method + ')', sandbox);
      await launch.call(pane, 'resume', { textContent: '恢复' }); await relay.settled();
      assert.equal(f.calls.at(-1)[2].profile, choices.at(-1), `transcript ${engine} explicit choice ${choices.join(' → ')} must survive`);
      assert.equal(f.calls.at(-1)[2].source, 'home-b');
    }
  }
});

test('pasted resume treats the recorded CLI as a default and preserves an explicit alternative', async () => {
  const source = read('resume-paste.js');
  const start = source.indexOf('  async function here(button, profile) {');
  const end = source.indexOf('\n  return { el, typed, gate };', start);
  assert.ok(start >= 0 && end > start);
  for (const choice of ['saved', 'new-choice']) {
    const calls = [];
    const api = { resumeSession: async (id, body) => { calls.push([id, plain(body)]); return { id: 'resumed', context: 'root:/repo' }; }, resumeCheck: async () => ({ fresh: true }) };
    const sandbox = {
      cur: { check: { session: { id: 'native', engine: 'codex', source: 'home-a', profile: 'saved' } }, parsed: { rest: '' } }, busy: false, talked: false,
      app: { wsId: 'ws' }, hostID: 'self', paneWs: 'ws', onPaneScope: () => true, show: () => {},
      run: 'empty-run', pane: { ctx: 'root:/repo', key: 'empty', id: 'empty' },
      resumeProfile,
      api, hostApi: api,
      adoptTerminal: () => ({ key: 'resumed' }), revealPane: () => {}, closePane: async () => {},
    };
    const here = vm.runInNewContext(source.slice(start, end) + '\nhere', sandbox);
    await here({}, choice);
    assert.deepEqual(calls, [['native', { ws: 'ws', engine: 'codex', source: 'home-a', ...(choice === 'saved' ? {} : { profile: choice }) }]]);
  }
});

test('pasted resume keeps a removed saved launch ahead of the automatic fallback CLI', async () => {
  const source = read('resume-paste.js');
  const start = source.indexOf('  async function here(button, profile) {');
  const end = source.indexOf('\n  return { el, typed, gate };', start);
  assert.ok(start >= 0 && end > start);
  for (const c of [
    { name: 'automatic fallback', choice: 'current', want: { autoProfile: 'current' } },
    { name: 'explicit picker', choice: 'new-choice', want: { profile: 'new-choice' } },
  ]) {
    const calls = [];
    const api = { resumeSession: async (id, body) => { calls.push([id, plain(body)]); return { id: 'resumed', context: 'root:/repo' }; }, resumeCheck: async () => ({ fresh: true }) };
    const sandbox = {
      cur: { check: { session: { id: 'native', engine: 'codex', profile: '', profileMissing: 'saved' } }, parsed: { rest: '' } }, busy: false, talked: false,
      app: { wsId: 'ws' }, hostID: 'self', paneWs: 'ws', onPaneScope: () => true, show: () => {},
      run: 'empty-run', pane: { ctx: 'root:/repo', key: 'empty', id: 'empty', agent: { engine: 'codex', profile: 'current' } },
      resumeProfile,
      api, hostApi: api,
      adoptTerminal: () => ({ key: 'resumed' }), revealPane: () => {}, closePane: async () => {},
    };
    const here = vm.runInNewContext(source.slice(start, end) + '\nhere', sandbox);
    await here({}, c.choice);
    assert.deepEqual(calls, [['native', { ws: 'ws', engine: 'codex', ...c.want }]], c.name);
  }
});
