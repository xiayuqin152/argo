import { beginNavigation } from '../../js/navigation.js';
// node --test web/dev/test/  — fork dialog and fork nesting rules (docs/api.md v1.20)
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import vm from 'node:vm';
import { storageSlot } from '../../js/host-storage.js';
import * as model from '../../js/fork-model.js';
import { engineOf, forkMode, modeLabel, groupProfiles, defaultTarget, otherTarget, contextChoices, slimWorthy, handoffOptions, previewQuery, previewSummary, handedText, pushRecent, forkBody, forkLabel, nestForks, forksOf, pushAsked, retryBody, ASKED_MAX, CONTEXT_NOTE, RECENT_MAX } from '../../js/fork-model.js';

// what /api/agents/profiles returns once CLIs are discovered (f-clis)
const PROFILES = [
  { name: 'Codex', engine: 'codex', command: 'codex', available: true },
  { name: 'Claude Code', engine: 'claude', command: 'claude', available: true },
  { name: 'Gemini CC', engine: 'claude', command: 'gemcc', available: true },
  { name: 'Kiro CC', engine: 'claude', command: 'mycc', available: true },
  { name: 'DeepSeek CC', engine: 'claude', command: 'dscc', available: true },
  { name: 'Doubao CC', engine: 'claude', command: 'altcc', available: false },
  { name: 'traexcc', engine: 'claude', command: '/home/u/.local/bin/traexcc', available: true, source: 'discovered' },
  { name: 'codex-alt', engine: 'codex', command: 'codex-alt', available: true, source: 'discovered' },
  { name: 'traex', engine: 'other', command: 'traex', available: true, source: 'discovered' },
  { name: 'gemini', engine: 'other', command: 'gemini', available: true, source: 'discovered' },
  { name: 'old', engine: 'claude', command: 'old', available: true, hidden: true },
];
const names = (g) => g.items.map((i) => i.profile.name);

test('engine family and mode: same family is native, everything else a handoff', () => {
  assert.equal(engineOf({ engine: 'claude' }), 'claude');
  assert.equal(engineOf({ engine: 'codex' }), 'codex');
  for (const e of ['other', 'gemini', '', undefined]) assert.equal(engineOf({ engine: e }), 'other');
  assert.equal(forkMode('claude', { engine: 'claude' }), 'native');
  assert.equal(forkMode('codex', { engine: 'codex' }), 'native');
  assert.equal(forkMode('claude', { engine: 'codex' }), 'handoff');
  assert.equal(forkMode('codex', { engine: 'claude' }), 'handoff');
  assert.equal(forkMode('other', { engine: 'other' }), 'handoff', 'other engines never fork natively');
  assert.equal(forkMode('claude', { engine: 'other' }), 'handoff');
  assert.equal(modeLabel('native'), '原生上下文');
  assert.equal(modeLabel('handoff'), '交接文本');
  assert.equal(CONTEXT_NOTE, '上下文截至最近一条完成的消息');
});

test('choices: every CLI grouped Claude 系 / Codex 系 / 其他, hidden left out', () => {
  const g = groupProfiles(PROFILES, { sourceEngine: 'claude' });
  assert.deepEqual(g.map((x) => x.label), ['Claude 系', 'Codex 系', '其他']);
  assert.deepEqual(names(g[0]), ['Claude Code', 'Gemini CC', 'Kiro CC', 'DeepSeek CC', 'Doubao CC', 'traexcc']);
  assert.deepEqual(names(g[1]), ['Codex', 'codex-alt']);
  assert.deepEqual(names(g[2]), ['traex', 'gemini']);
  assert.ok(g[0].items.every((i) => i.mode === 'native') && g[1].items.every((i) => i.mode === 'handoff') && g[2].items.every((i) => i.mode === 'handoff'));
  assert.equal(g[0].items.find((i) => i.profile.name === 'Doubao CC').available, false);
  assert.ok(!g.flatMap(names).includes('old'));
  // from a Codex agent its own family comes first and is the native one
  const c = groupProfiles(PROFILES, { sourceEngine: 'codex' });
  assert.deepEqual(c.map((x) => x.label), ['Codex 系', 'Claude 系', '其他']);
  assert.ok(c[0].items.every((i) => i.mode === 'native') && c[1].items.every((i) => i.mode === 'handoff'));
});

test('choices: most recently used first, inside groups and across them', () => {
  const g = groupProfiles(PROFILES, { sourceEngine: 'claude', recent: ['traex', 'Kiro CC', 'codex-alt'] });
  assert.deepEqual(g.map((x) => x.label), ['其他', 'Claude 系', 'Codex 系']);
  assert.deepEqual(names(g[0]), ['traex', 'gemini']);
  assert.deepEqual(names(g[1]).slice(0, 2), ['Kiro CC', 'Claude Code']);
  assert.deepEqual(names(g[2]), ['codex-alt', 'Codex']);
});

test('default target is the source CLI, else the first available', () => {
  const g = groupProfiles(PROFILES, { sourceEngine: 'claude' });
  assert.equal(defaultTarget(g, 'Kiro CC'), 'Kiro CC');
  assert.equal(defaultTarget(g, 'Doubao CC'), 'Claude Code', 'an unavailable source CLI is not preselected');
  assert.equal(defaultTarget(g, 'gone'), 'Claude Code');
  assert.equal(defaultTarget([], 'x'), '');
});

test('recent list: newest first, unique, bounded', () => {
  let r = [];
  for (const n of ['a', 'b', 'a', 'c']) r = pushRecent(r, n);
  assert.deepEqual(r, ['c', 'a', 'b']);
  for (let i = 0; i < 20; i++) r = pushRecent(r, 'x' + i);
  assert.equal(r.length, RECENT_MAX);
  assert.deepEqual(pushRecent('junk', 'a'), ['a']);
});

test('request body', () => {
  assert.deepEqual(forkBody({ prompt: '  看下日志 ', cli: 'Kiro CC', placement: 'down', readonly: 1 }), { prompt: '看下日志', cli: 'Kiro CC', placement: 'down', readonly: true });
  assert.deepEqual(forkBody({ prompt: '   ' }), { placement: 'right', readonly: false }, 'an empty instruction is left out');
  assert.throws(() => forkBody({ placement: 'left' }), /位置/);
  assert.throws(() => forkBody({ prompt: 'x'.repeat(64 * 1024 + 1) }), /太长/);
  assert.throws(() => forkBody({ prompt: 3 }), /文本/);
});

test('nesting: forks right under their source, any depth, orphans and cycles at the top', () => {
  const list = [
    { run: 'a', title: 'A' }, { run: 'b', title: 'B' },
    { run: 'a1', fork: { run: 'a', title: 'A' } }, { run: 'a11', fork: { run: 'a1', title: 'a1' } },
    { run: 'b1', fork: { run: 'b', title: 'B' } }, { run: 'o', fork: { run: 'gone', title: 'G' } },
    { run: 'x', fork: { run: 'y' } }, { run: 'y', fork: { run: 'x' } },
  ];
  const out = nestForks(list).map(({ a, depth }) => `${a.run}:${depth}`);
  assert.deepEqual(out, ['a:0', 'a1:1', 'a11:2', 'b:0', 'b1:1', 'o:0', 'x:0', 'y:1']);
  assert.equal(new Set(out).size, list.length);
  assert.deepEqual(forksOf(list, 'a').map((x) => x.run), ['a1']);
  assert.equal(forkLabel('修复登录'), '分叉自 修复登录');
  assert.equal(forkLabel(''), '分叉自 另一个 Agent');
});

test('FT36-02: the same engine offers the whole context or the summary; mode handoff goes in the body only when chosen', () => {
  assert.deepEqual(contextChoices('claude', { engine: 'claude' }).map((c) => c.value), ['native', 'handoff']);
  for (const [src, target] of [['claude', { engine: 'codex' }], ['other', { engine: 'other' }]]) assert.deepEqual(contextChoices(src, target), []);
  assert.equal(forkBody({ cli: 'Kiro CC', mode: 'handoff' }).mode, 'handoff');
  for (const mode of ['', 'native']) assert.equal('mode' in forkBody({ cli: 'Kiro CC', mode }), false);
});

test('精简重开 is offered over 60% context with at least two compactions; unknowns never count', () => {
  const cases = [[{ percent: 61, compactions: 2 }, true], [{ percent: 60, compactions: 5 }, false], [{ percent: 90, compactions: 1 }, false], [{ percent: -1, compactions: 9 }, false], [{ percent: 90 }, false], [undefined, false]];
  for (const [u, want] of cases) assert.equal(slimWorthy(u), want, JSON.stringify(u));
});

test('换 CLI 接着做 on a history session defaults to an available CLI of another engine', () => {
  assert.equal(otherTarget(groupProfiles(PROFILES, { sourceEngine: 'claude' })), 'Codex');
  const onlyClaude = PROFILES.filter((p) => p.engine === 'claude');
  assert.equal(otherTarget(groupProfiles(onlyClaude, { sourceEngine: 'claude' })), 'Claude Code', 'no other engine: the first available');
  assert.equal(otherTarget(groupProfiles([{ name: 'x', engine: 'codex', available: false }], { sourceEngine: 'claude' })), '');
});

test('FT34-03: the preview choices go to argo as options, unchanged ones not at all', () => {
  assert.deepEqual(handoffOptions({ omit: ['terminal', 'task', 'files'], from: 3 }), { omit: ['files', 'terminal'], from: 3 }, 'only optional sections, in argo order');
  assert.deepEqual(handoffOptions({ omit: [], from: 1 }), {});
  assert.equal(previewQuery({ omit: ['terminal'], from: 2 }), 'omit=terminal&from=2');
  assert.equal(previewQuery({}), '');
  assert.deepEqual(handoffOptions({ context: 'focused' }), {}, 'focused is the default');
  assert.deepEqual(handoffOptions({ context: 'full' }), { context: 'full' });
  assert.equal(previewQuery({ context: 'full' }), 'context=full');
  assert.deepEqual(forkBody({ cli: 'codex', mode: 'handoff', handoff: { context: 'full' } }).handoff, { context: 'full' }, 'the selected reading mode is also submitted');
  assert.equal(previewSummary(18234), '交接内容（约 18,234 字）· 预览');
  assert.deepEqual(forkBody({ cli: 'codex', handoff: { omit: ['files'] } }).handoff, { omit: ['files'] });
  assert.equal('handoff' in forkBody({ cli: 'claude', mode: 'native', handoff: { omit: ['files'] } }), false, 'a native fork carries no handoff options');
});

test('FT34-04: only a writable handoff fork marks its source', () => {
  assert.equal(forkBody({ cli: 'codex', handOff: true }).handOff, true);
  for (const b of [{ cli: 'codex', handOff: true, readonly: true }, { cli: 'claude', mode: 'native', handOff: true }, { cli: 'codex' }]) assert.equal('handOff' in forkBody(b), false, JSON.stringify(b));
  assert.equal(handedText({ run: 'r', name: 'Codex' }), '已交接给 Codex');
});

test('UD-09 retry: the failed fork\'s own request, else the same CLI without an instruction', () => {
  const body = { prompt: '查登录', cli: 'Codex', placement: 'down', readonly: true };
  let list = pushAsked([], 'f1', body);
  list = pushAsked(list, 'f2', { cli: 'Claude Code', placement: 'right', readonly: false });
  assert.deepEqual(retryBody(list, { run: 'f1', profile: 'Codex' }), { body, saved: true });
  assert.deepEqual(retryBody(list, { run: 'elsewhere', profile: 'Codex' }), { body: { placement: 'right', readonly: false, cli: 'Codex' }, saved: false });
  assert.deepEqual(retryBody({ bad: 1 }, { run: 'f1', profile: 'Codex' }).saved, false);
  // newest first, one entry per run, bounded
  list = pushAsked(list, 'f1', { cli: 'Codex' });
  assert.deepEqual(list.map((x) => x.run), ['f1', 'f2']);
  for (let i = 0; i < ASKED_MAX + 5; i++) list = pushAsked(list, 'r' + i, { cli: 'Codex' });
  assert.equal(list.length, ASKED_MAX);
  assert.equal(pushAsked(list, '', body), list); // a reply without a run records nothing
});

// fork.js needs a DOM, so its dialog and request paths run from the module
// source with the page around them stubbed. host is the focused host; each
// fork reply is held until the test has switched hosts.
test('a fork reply after a host switch files UD-09 and the recent CLIs under the host the fork began on', async () => {
  const src = fs.readFileSync(new URL('../../js/fork.js', import.meta.url), 'utf8');
  const part = (start, end) => { const a = src.indexOf(start), b = src.indexOf(end, a); assert.ok(a >= 0 && b > a, start); return src.slice(a, b); };
  const code = [part('const RECENT_KEY', '// The agent to fork:'), part('export async function openForkDialog', '// The fork runs;'),
    part('let open = false;', '// FT21-02:'), part('let retrying = false;', "bus.on('fork-retry'")].join('\n').replace(/^export /gm, '');
  const data = new Map(), els = {};
  let host = 'host-a', dialog = null, closeDialog = null, reply = null, adopted = 0;
  const sent = [];
  const page = {
    ...model, beginNavigation, storageSlot, activeSlot: (p, id) => storageSlot(p, host, id), activeHostID: () => host,
    store: { get: (k, d) => (data.has(k) ? JSON.parse(data.get(k)) : d), set: (k, v) => { data.set(k, JSON.stringify(v)); return true; } },
    app: { wsId: 'w1', profiles: [{ name: 'Codex', engine: 'codex', command: 'codex' }], agents: new Map([['src', { run: 'src', terminal: 't-src', profile: 'Codex', engine: 'codex' }]]) },
    focusRef: () => ({ hostID: host, wsID: 'w1' }), stillFocused: (ref) => ref.hostID === host && ref.wsID === 'w1',
    apiFor: (hostID) => ({ forkAgent: (run, body) => { sent.push({ hostID, run, body }); return new Promise((r) => { reply = r; }); } }),
    h: (tag, props) => { const el = { value: '', checked: false, hidden: false, dataset: {}, append() {}, replaceChildren() {}, addEventListener() {} }; if (props?.id) els[props.id] = el; return el; },
    modal: (opts) => { dialog = opts; return new Promise((r) => { closeDialog = r; }); },
    createImeGuard: () => ({}), bindImeGuard() {}, debounce: (fn) => fn, searchSuffix: () => '', modKey: '⌘', isMac: true,
    placedAll: { bound: () => new Set() }, term: { paneOf: () => null, adoptTerminal: () => { adopted++; } },
    ensureStylesheet: () => {}, asset: (p) => p,
    toast() {}, toastError: (_, e) => { throw e; }, showError: (_, e) => { throw e; }, cliLabel: (x) => x, bus: { emit() {} },
  };
  const f = vm.runInNewContext(`${code}\n({ openForkDialog, retryFork })`, page);
  const slot = (prefix, hostID) => JSON.parse(data.get(storageSlot(prefix, hostID)) ?? 'null');

  const opened = f.openForkDialog('src');
  els['fork-prompt'].value = '查登录';
  const submitted = dialog.buttons.find((b) => b.primary).onClick();
  host = 'host-b';
  reply({ id: 't-f1', agent: { run: 'f1' } });
  assert.equal(await submitted, true);
  closeDialog(null);
  await opened;
  host = 'host-a';
  const retried = f.retryFork({ run: 'f1', fork: { run: 'src' }, ws: 'w1', terminal: 't-f1', profile: 'Codex' });
  host = 'host-b';
  reply({ id: 't-f2', agent: { run: 'f2' } });
  await retried;

  const body = sent[0].body;
  assert.equal(body.prompt, '查登录');
  assert.deepEqual(sent.map((x) => x.hostID), ['host-a', 'host-a']);
  assert.deepEqual(sent[1].body, body, 'the retry on host A found the first fork\'s request');
  assert.deepEqual(slot('loom.fork.asked', 'host-a'), [{ run: 'f2', body }, { run: 'f1', body }]);
  assert.deepEqual(slot('loom.fork.recent', 'host-a'), ['Codex']);
  assert.equal(slot('loom.fork.asked', 'host-b'), null, 'the host focused when the replies landed gets nothing');
  assert.equal(slot('loom.fork.recent', 'host-b'), null);
  assert.equal(adopted, 0, 'neither reply is placed on host B\'s page');
});

function retryPage({ forkError = null, close = async () => true } = {}) {
  const src = fs.readFileSync(new URL('../../js/fork.js', import.meta.url), 'utf8');
  const start = src.indexOf('let retrying = false;'), end = src.indexOf("bus.on('fork-retry'", start);
  assert.ok(start >= 0 && end > start);
  const calls = [], notices = [], errors = [];
  const card = { run: 'failed', terminal: 't-failed', ws: 'w1', profile: 'Codex', fork: { run: 'source' }, earlyEnd: { seconds: 0 }, endReason: 'exit' };
  const page = {
    app: { wsId: 'w1' }, focusRef: () => ({ hostID: 'host-a', wsID: page.app.wsId }),
    stillFocused: (ref) => ref.hostID === page.host && ref.wsID === page.app.wsId, host: 'host-a',
    apiFor: (hostID) => ({
      forkAgent: async (run, body) => { calls.push(['fork', hostID, run, body]); if (forkError) throw forkError; return { id: 't-new', agent: { run: 'new', profile: 'Codex' } }; },
      deleteTerminal: async (id) => { calls.push(['unverified-delete', hostID, id]); },
    }),
    store: { get: () => [] }, ASKED_KEY: (host) => host, retryBody: () => ({ body: { cli: 'Codex', prompt: '查登录超时' }, saved: true }),
    remember: (...args) => calls.push(['remember', ...args]), placedAll: { bound: () => new Set() },
    term: {
      paneOf: () => ({ id: 't-failed' }), adoptTerminal: (...args) => calls.push(['adopt', ...args]),
      closeTerminal: (...args) => { calls.push(['unverified-close', ...args]); return true; },
      endTerminal: async (...args) => { calls.push(['end', ...args]); return close(...args); },
    },
    cliLabel: (x) => x, bus: { emit: (name) => calls.push(['emit', name]) },
    toast: (...args) => notices.push(args), toastError: (...args) => errors.push(args),
  };
  const retry = vm.runInNewContext(src.slice(start, end).replace(/^export /gm, '') + '\nretryFork', page);
  return { page, card, calls, notices, errors, retry };
}

test('UD-09 retry waits for the exact failed terminal cleanup after creating one new fork', async () => {
  let finish;
  const h = retryPage({ close: () => new Promise((resolve) => { finish = resolve; }) });
  const button = { disabled: false, textContent: '重试' };
  const pending = h.retry(h.card, button);
  await new Promise(setImmediate); // allow the VM's fork reply to cross realms
  assert.equal(h.calls.filter((x) => x[0] === 'fork').length, 1);
  const end = h.calls.find((x) => x[0] === 'end');
  assert.ok(end, 'retry uses the awaited terminal-close operation');
  assert.equal(end[1], 't-failed');
  assert.equal(end[2].hostID, 'host-a');
  assert.equal(end[2].failedFork.run, 'failed');
  assert.equal(end[2].failedFork.ws, 'w1');
  assert.equal(h.notices.length, 0, 'no success before cleanup finishes');
  assert.equal(button.disabled, true);
  await h.retry(h.card);
  assert.equal(h.calls.filter((x) => x[0] === 'fork').length, 1, 'a second click does not create another run');
  finish(true); await pending;
  assert.equal(button.disabled, false);
  assert.match(h.notices[0][0], /已重新分叉/);
  assert.equal(h.calls.some((x) => x[0].startsWith('unverified-')), false);
});

test('UD-09 retry preserves the old terminal on fork failure and names cleanup as a partial failure', async (t) => {
  await t.test('fork failure retains the original row and enables retry', async () => {
    const h = retryPage({ forkError: new Error('source closed') });
    const button = { disabled: false, textContent: '重试' };
    await h.retry(h.card, button);
    assert.equal(h.calls.some((x) => ['end', 'adopt', 'unverified-close', 'unverified-delete'].includes(x[0])), false);
    assert.match(h.errors[0][0], /重试分叉失败/);
    assert.equal(button.disabled, false);
    assert.equal(button.textContent, '重试');
  });
  await t.test('a live or changed old terminal is retained with an explicit notice', async () => {
    const h = retryPage({ close: async () => false });
    await h.retry(h.card);
    assert.match(h.notices[0][0], /已重新分叉.*旧终端.*未自动关闭/);
    assert.equal(h.notices[0][1], 'warn');
    assert.equal(h.calls.some((x) => x[0].startsWith('unverified-')), false);
  });
  await t.test('a cleanup error does not say that the new fork failed', async () => {
    const h = retryPage({ close: async () => { throw new Error('read failed'); } });
    await h.retry(h.card);
    assert.match(h.errors[0]?.[0] || '', /已重新分叉.*关闭旧终端失败/);
    assert.doesNotMatch(h.errors[0][0], /重试分叉失败/);
    assert.equal(h.calls.filter((x) => x[0] === 'fork').length, 1);
  });
  await t.test('switching host during cleanup does not notify the new page', async () => {
    const h = retryPage({ close: async () => { h.page.host = 'host-b'; return false; } });
    await h.retry(h.card);
    assert.equal(h.notices.length, 0);
    assert.equal(h.errors.length, 0);
    assert.equal(h.calls.some((x) => x[0] === 'emit'), false);
  });
});
