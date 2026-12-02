// node --test web/dev/test/ — multisend-model.js: composer targets (FT6-02),
// sent history (FT6-03) and ; snippets (FT6-01).
import test from 'node:test';
import assert from 'node:assert/strict';
import {
  candidates, sendTargets, deliverEach, sendSummary, afterSend, sendLabel, messageSuggestions, messageDraft, HISTORY_TIMES, mapPath, retargetDrops, codeRefFor, refForms, loadHistory, recordSent, saveHistory, recallList, recallKey,
  semiQuery, matchSnippets, applySnippet, historyKey, historyHost, HISTORY_PER_AGENT, HISTORY_RUNS, HISTORY_TEXT_MAX,
} from '../../js/multisend-model.js';
import { refPath } from '../../js/linkage.js';
import { deliverableAgents, targetKey } from '../../js/manual-agents.js';

test('candidates: same task (task context or its worktree) first; self, ended and gone terminals left out', () => {
  const ws = { roots: [{ path: '/r/a' }, { path: '/wt/a-x' }, { path: '/wt/b-x' }], tasks: [{ name: 'x', roots: ['/wt/a-x', '/wt/b-x'] }] };
  const terms = new Map(['t1', 't2', 't3', 't4', 't5', 't6'].map((t) => [t, { alive: t !== 't5' }]));
  const agents = [
    { run: 'me', terminal: 't1', context: 'root:/wt/a-x' },
    { run: 'trunk', terminal: 't2', context: 'root:/r/a' },
    { run: 'mate', terminal: 't3', context: 'task:x' },
    { run: 'mate2', terminal: 't4', cwd: '/wt/b-x/sub' },
    { run: 'dead', terminal: 't5', context: 'task:x' },
    { run: 'ended', terminal: 't6', context: 'task:x', exitCode: 0 },
    { run: 'closed', terminal: 't9', context: 'task:x' },
  ];
  const c = candidates({ ws, agents, terms, run: 'me' });
  assert.equal(c.task, 'x');
  assert.deepEqual(c.sameTask.map((a) => a.run), ['mate', 'mate2']);
  assert.deepEqual(c.others.map((a) => a.run), ['trunk']);
  const plain = candidates({ ws, agents, terms, run: 'trunk' });
  assert.equal(plain.task, null);
  assert.deepEqual(plain.others.map((a) => a.run), ['me', 'mate', 'mate2']);
});

test('candidates: hand-started CLIs are targets too, by the same task / workspace rules (U12)', () => {
  const ws = { roots: [{ path: '/r/a' }, { path: '/wt/a-x' }], tasks: [{ name: 'x', roots: ['/wt/a-x'] }] };
  const terms = new Map([
    ['t1', { id: 't1', ws: 'w', alive: true }],
    ['t2', { id: 't2', ws: 'w', alive: true, unmanaged: { engine: 'codex', name: 'trae-codex', cwd: '/wt/a-x', state: 'working', stateText: '运行中' } }],
    ['t3', { id: 't3', ws: 'w', alive: true, unmanaged: { engine: 'claude', name: 'trae-claude', cwd: '/r/a' } }],
    ['t4', { id: 't4', ws: 'w', alive: false, unmanaged: { engine: 'codex' } }],
  ]);
  const managed = [{ run: 'me', terminal: 't1', context: 'root:/wt/a-x' }];
  const c = candidates({ ws, agents: deliverableAgents(terms, managed, 'w'), terms, run: 'me' });
  assert.equal(c.task, 'x');
  assert.deepEqual(c.sameTask.map(targetKey), ['terminal:t2'], 'a manual CLI in the task worktree is a same-task target');
  assert.deepEqual(c.others.map(targetKey), ['terminal:t3']);
  // Without them (the old source) the menu offered nobody.
  const old = candidates({ ws, agents: managed, terms, run: 'me' });
  assert.deepEqual([...old.sameTask, ...old.others], []);
});

test('candidates: multiple tasks index roots with first-match semantics matching taskOf', () => {
  const ws = {
    roots: [{ path: '/r/a' }, { path: '/wt/t1' }, { path: '/wt/t2' }, { path: '/wt/shared' }, { path: '/wt/nameless' }],
    tasks: [
      { name: '', roots: ['/wt/nameless'] },
      { name: 'alpha', roots: ['/wt/t1', '/wt/shared'] },
      { name: 'beta', roots: ['/wt/t2', '/wt/shared', '/wt/nameless'] },
    ],
  };
  const terms = new Map(['t1', 't2', 't3', 't4', 't5', 't6'].map((t) => [t, { alive: true }]));
  const agents = [
    { run: 'a1', terminal: 't1', context: 'root:/wt/t1' },
    { run: 'a2', terminal: 't2', context: 'root:/wt/shared' },
    { run: 'a3', terminal: 't3', context: 'task:alpha' },
    { run: 'b1', terminal: 't4', context: 'root:/wt/t2' },
    { run: 'b2', terminal: 't5', context: 'task:beta' },
    { run: 'n1', terminal: 't6', cwd: '/wt/nameless/sub' },
  ];
  const fromAlpha = candidates({ ws, agents, terms, run: 'a1' });
  assert.equal(fromAlpha.task, 'alpha');
  assert.deepEqual(fromAlpha.sameTask.map((a) => a.run), ['a2', 'a3'], 'shared root belongs to first matching task alpha');
  assert.deepEqual(fromAlpha.others.map((a) => a.run), ['b1', 'b2', 'n1']);
  const fromBeta = candidates({ ws, agents, terms, run: 'b1' });
  assert.equal(fromBeta.task, 'beta');
  assert.deepEqual(fromBeta.sameTask.map((a) => a.run), ['b2'], 'shared and nameless-first roots do not match beta');
  assert.deepEqual(fromBeta.others.map((a) => a.run), ['a1', 'a2', 'a3', 'n1']);
  const fromNameless = candidates({ ws, agents, terms, run: 'n1' });
  assert.equal(fromNameless.task, null, 'first-match task with empty name resolves to null');
  assert.deepEqual(fromNameless.sameTask, []);
  assert.deepEqual(fromNameless.others.map((a) => a.run), ['a1', 'a2', 'a3', 'b1', 'b2']);
});

test('sendTargets: own Agent and a hand-started CLI by terminal, other Agents by run', () => {
  assert.deepEqual(sendTargets(['me', 'r2', 'terminal:t7'], { run: 'me', terminal: 't1' }), [
    { key: 'me', terminal: 't1' }, { key: 'r2', run: 'r2' }, { key: 'terminal:t7', terminal: 't7' },
  ]);
  assert.deepEqual(sendTargets([], { run: 'me', terminal: 't1' }), []);
});

test('a multi-send that includes a hand-started CLI summarises and groups it by its key', async () => {
  const targets = sendTargets(['me', 'r2', 'terminal:t7'], { run: 'me', terminal: 't1' });
  const sent = [];
  // deliver() of a run-less target returns run: null and delivered: true.
  const all = await deliverEach(new Map(), targets, async (t) => {
    sent.push(t.terminal || t.run);
    return t.terminal === 't7' ? { ok: true, delivered: true, queued: false, terminal: 't7', run: null } : { ok: true, delivered: true, run: t.run || 'me' };
  });
  assert.deepEqual(sent, ['t1', 'r2', 't7']);
  const name = (k) => ({ me: '我', r2: 'B', 'terminal:t7': 'Codex 手动' })[k];
  const sum = sendSummary(all, name);
  assert.equal(sum.state, '已发给 3 个');
  assert.deepEqual(sum.rows.map((r) => [r.run, r.name, r.kind]), [['me', '我', 'delivered'], ['r2', 'B', 'delivered'], ['terminal:t7', 'Codex 手动', 'delivered']]);
  assert.deepEqual(afterSend('me', all), { picked: null, group: ['me', 'r2', 'terminal:t7'] });
  assert.equal(sendLabel(new Set(['terminal:t7']), 'me', name), '发送给 Codex 手动');
});

test('deliverEach: a failed target is retried alone; the ones that took it are not sent twice', async () => {
  const calls = [];
  let failB = true;
  const send = async (t) => {
    calls.push(t.key);
    if (t.key === 'b' && failB) return { ok: false, notSent: true, error: '发送前已取消' };
    if (t.key === 'c') throw Object.assign(new Error('boom'), { notSent: true });
    return { ok: true, delivered: true, run: t.key };
  };
  const done = new Map();
  const targets = [{ key: 'a', terminal: 'ta' }, { key: 'b', run: 'b' }, { key: 'c', run: 'c' }];
  const first = await deliverEach(done, targets, send);
  assert.deepEqual(first.map((x) => [x.key, x.r.ok]), [['a', true], ['b', false], ['c', false]]);
  assert.equal(first[0].terminal, 'ta', 'targets keep their address');
  assert.equal(first[2].r.error, 'boom');
  failB = false;
  const second = await deliverEach(done, targets, send);
  assert.deepEqual(second.map((x) => [x.key, x.r.ok]), [['a', true], ['b', true], ['c', false]]);
  assert.deepEqual(calls, ['a', 'b', 'c', 'b', 'c']);
});

test('sendSummary: counts, the question hold, one row per target, the retry names who', () => {
  const name = (r) => ({ a: 'A', b: 'B', c: 'C', d: 'D' })[r];
  const all = [
    { key: 'a', r: { ok: true, delivered: true } },
    { key: 'b', run: 'b', r: { ok: true, delivered: false, queue: { state: 'waiting', hold: 'Agent 在等你回答' } } },
    { key: 'c', run: 'c', r: { ok: true, delivered: false, queue: { state: 'working', hold: 'Agent 正在工作' } } },
    { key: 'd', run: 'd', r: { ok: false, notSent: true, error: 'Agent 已退出' } },
  ];
  const sum = sendSummary(all, name);
  assert.deepEqual({ ...sum, rows: undefined }, {
    kind: 'failed', state: '已发给 3 个，2 个排队（1 个在等你回答），1 个失败', multi: true, rows: undefined,
    title: 'A：已送达\nB：已排队（Agent 在等你回答）\nC：已排队（Agent 正在工作）\nD：发送失败：Agent 已退出',
    retry: '重试 1 个（D）', queued: ['b', 'c'],
  });
  // FT102-02: the same per-target result as rows the page shows (not only a title).
  assert.deepEqual(sum.rows.map((r) => [r.run, r.kind, r.text]), [
    ['a', 'delivered', 'A：已送达'], ['b', 'queued', 'B：已排队（Agent 在等你回答）'], ['c', 'queued', 'C：已排队（Agent 正在工作）'], ['d', 'failed', 'D：发送失败：Agent 已退出']]);
  assert.equal(sendSummary([all[3], { ...all[3], key: 'b', run: 'b' }, { ...all[3], key: 'c', run: 'c' }], name).retry, '重试 3 个（D、B 等）');
  assert.equal(sendSummary(all.slice(0, 2), name).kind, 'queued');
  assert.equal(sendSummary(all.slice(0, 1).concat(all[0]), name).state, '已发给 2 个');
  assert.equal(sendSummary([all[3], all[3]], name).state, '2 个都没发出');
});

test('afterSend (FT102-01): a multi-send that reached anyone resets to this Agent and offers the group once', () => {
  const ok = (key) => ({ key, run: key, r: { ok: true, delivered: true } });
  const bad = (key) => ({ key, run: key, r: { ok: false, notSent: true, error: 'x' } });
  assert.deepEqual(afterSend('me', [ok('me'), ok('b'), bad('c')]), { picked: null, group: ['me', 'b', 'c'] });
  assert.deepEqual(afterSend('me', [ok('b'), ok('c')]), { picked: null, group: ['b', 'c'] }, 'own Agent left out stays left out of the group');
  assert.deepEqual(afterSend('me', [bad('me'), bad('b')]), { picked: 'keep', group: null }, 'nothing reached anyone: the choice stays for the retry');
  assert.deepEqual(afterSend('me', [ok('me')]), { picked: 'keep', group: null }, 'a single send changes nothing');
});

test('sendLabel: the send button says who gets it when it is not just this Agent', () => {
  const name = (r) => ({ me: '我', b: 'B' })[r];
  assert.equal(sendLabel(new Set(['me']), 'me', name), '');
  assert.equal(sendLabel(new Set(['me', 'b', 'c']), 'me', name), '发送给 3 个');
  assert.equal(sendLabel(new Set(['b']), 'me', name), '发送给 B');
  assert.equal(sendLabel(new Set(), 'me', name), '未选发送对象');
});

const KEY = historyKey('dev-a');
function memory(initial) {
  const m = new Map(initial ? [[KEY, initial]] : []);
  return { getItem: (k) => m.get(k) ?? null, setItem: (k, v) => m.set(k, v), m };
}

test('history: per-Agent cap, Agent cap, long text skipped, same text moves to newest, labels only', () => {
  const hist = new Map();
  for (let i = 0; i < HISTORY_PER_AGENT + 5; i++) recordSent(hist, ['a'], { text: 'm' + i, at: i });
  assert.equal(hist.get('a').length, HISTORY_PER_AGENT);
  assert.equal(hist.get('a')[0].text, 'm5');
  recordSent(hist, ['a', 'b'], { text: 'm10', ref: 'src/x.go:1-9', at: 100 });
  assert.deepEqual(hist.get('a').at(-1), { at: 100, text: 'm10', ref: 'src/x.go:1-9', times: [10, 100] }, 'a resend keeps when it was sent (FT137-04)');
  assert.deepEqual(hist.get('b').at(-1), { at: 100, text: 'm10', ref: 'src/x.go:1-9', times: [100] });
  assert.equal(hist.get('a').filter((e) => e.text === 'm10').length, 1);
  assert.equal(recordSent(hist, ['a'], { text: 'x'.repeat(HISTORY_TEXT_MAX + 1), at: 1 }), false);
  assert.equal(recordSent(hist, ['a'], { text: '  ', at: 1 }), false);
  for (let i = 0; i < HISTORY_RUNS + 3; i++) recordSent(hist, ['r' + i], { text: 'x', at: 200 + i });
  assert.equal(hist.size, HISTORY_RUNS);
  assert.ok(!hist.has('a') && hist.has('r' + (HISTORY_RUNS + 2)), 'least recently used Agents go first');

  const storage = memory();
  assert.equal(saveHistory(storage, KEY, hist), true);
  assert.deepEqual(loadHistory(storage, KEY), hist);
  assert.equal(saveHistory({ setItem() { throw new Error('quota'); } }, KEY, hist), false);
  assert.deepEqual(loadHistory(memory('{"a":[{"text":"ok","at":1},{"text":5},null],"b":"x","":[]}'), KEY), new Map([['a', [{ text: 'ok', at: 1 }]]]));
  assert.deepEqual(loadHistory(memory('{broken'), KEY), new Map());
});

test('history is kept per host: another host behind the same origin sees none of it (BG22-01)', () => {
  // The Mac shell's host id wins; a plain browser uses the dev machine's name.
  assert.equal(historyHost({ shell: 'h-1', server: 'devbox' }), 'h-1');
  assert.equal(historyHost({ shell: undefined, server: 'devbox' }), 'devbox');
  for (const bad of [{}, { shell: '', server: '' }, { shell: 5, server: null }, { server: 'a\nb' }, { server: 'x'.repeat(201) }]) assert.equal(historyHost(bad), null, JSON.stringify(bad));
  const a = historyKey('h-1'), b = historyKey('devbox');
  assert.ok(a && b && a !== b);
  assert.equal(historyKey(null), null);
  const storage = memory();
  const hist = new Map();
  recordSent(hist, ['run1'], { text: '发给 A 的原文', at: 1 });
  assert.equal(saveHistory(storage, a, hist), true);
  assert.deepEqual(loadHistory(storage, b), new Map(), 'host B reads nothing of host A');
  assert.deepEqual(loadHistory(storage, a), hist);
  assert.equal(saveHistory(storage, null, hist), false, 'an unknown host writes nothing');
  assert.deepEqual(loadHistory(storage, null), new Map());
  assert.deepEqual([...storage.m.keys()], [a]);
});

test('recallList: own newest first; all Agents merged, one row per text', () => {
  const hist = new Map([['a', [{ at: 1, text: 'one' }, { at: 3, text: 'three' }]], ['b', [{ at: 2, text: 'two' }, { at: 4, text: 'three' }]]]);
  assert.deepEqual(recallList(hist, 'a').map((e) => e.text), ['three', 'one']);
  assert.deepEqual(recallList(hist, 'a', true).map((e) => [e.text, e.at]), [['three', 4], ['two', 2], ['one', 1]]);
  assert.deepEqual(recallList(hist, 'none'), []);
});

test('recallKey: ↑ from empty, ↑ again only at the start of an untouched recall, ↓ back to empty, ⌥ switches lists', () => {
  const own = [{ text: '新' }, { text: '旧\n两行' }];
  const all = [{ text: '别处' }, ...own];
  const lists = (a) => (a ? all : own);
  const up = (value, start, nav, alt = false, end = start) => recallKey({ key: 'ArrowUp', alt, value, start, end }, nav, lists);
  const down = (value, start, nav) => recallKey({ key: 'ArrowDown', value, start, end: start }, nav, lists);
  const r1 = up('', 0, null);
  assert.deepEqual([r1.value, r1.caret, r1.nav.index], ['新', 0, 0]);
  const r2 = up('新', 0, r1.nav);
  assert.equal(r2.value, '旧\n两行');
  assert.equal(up('旧\n两行', 0, r2.nav), null, 'nothing older');
  assert.equal(up('新', 1, r1.nav), null, 'caret inside: the textarea moves the caret');
  assert.equal(up('新', 0, r1.nav, false, 1), null, 'a selection is the user\'s');
  assert.equal(up('改过', 0, { ...r2.nav }), null, 'an edited recall is a draft');
  assert.equal(up('有字', 0, null), null);
  const d1 = down('旧\n两行', '旧\n两行'.length, r2.nav);
  assert.deepEqual([d1.value, d1.caret], ['新', 1]);
  const d0 = down('新', 1, d1.nav);
  assert.deepEqual([d0.value, d0.nav], ['', null]);
  assert.equal(down('新', 0, d1.nav), null, 'caret not at the end');
  assert.equal(up('', 0, null, true).value, '别处');
  assert.equal(up('新', 0, r1.nav, true).value, '别处', '⌥↑ starts the all-Agent list');
  assert.equal(recallKey({ key: 'ArrowUp', value: '', start: 0, end: 0 }, null, () => []), null);
});

test('semiQuery / applySnippet / matchSnippets: where ; starts a lookup, multi-byte and wildcard text', () => {
  for (const [value, caret, want] of [
    [';', 1, { start: 0, q: '' }],
    [';单测', 3, { start: 0, q: '单测' }],
    ['先看 ;自检', 6, { start: 3, q: '自检' }],
    ['第一行\n;p7', 7, { start: 4, q: 'p7' }],
    ['a;b', 3, null],
    ['; x', 3, null],
    [';;', 2, null],
    [';ab cd', 3, { start: 0, q: 'ab' }],
  ]) assert.deepEqual(semiQuery(value, caret), want, JSON.stringify(value));
  assert.deepEqual(applySnippet('先看 ;自检 后面', 3, 6, '按 P7 自检\n再汇报'), { value: '先看 按 P7 自检\n再汇报 后面', caret: 14 });
  const items = [{ name: '跑单测*[?', kind: 'message', text: '先跑相关单测' }, { name: 'P7 自检', kind: 'message', text: '按 CLAUDE.md 的 P7 自检后再汇报' }];
  assert.deepEqual(matchSnippets(items, '*[').map((x) => x.name), ['跑单测*[?']);
  assert.deepEqual(matchSnippets(items, 'CLAUDE').map((x) => x.name), ['P7 自检'], 'the text matches when the name does not');
  assert.equal(matchSnippets(items, '').length, 2);
  assert.deepEqual(matchSnippets(null, 'x'), []);
});

// ---------- FT136-01: references read from each target's own directory ----------
const ROOTS = [
  { path: '/w/ad_api/main', repo: 'ad_api', kind: 'main' },
  { path: '/w/ad_api/wt/fix-card', repo: 'ad_api', kind: 'worktree' },
  { path: '/w/pack/wt/fix-card', repo: 'pack', kind: 'worktree' },
  { path: '/w/notes', repo: '', kind: 'folder' },
];
const SKIP = '/w/ad_api/wt/fix-card/internal/card/skip.go';

test('mapPath + refPath: same directory, the same repository elsewhere, another repository', () => {
  for (const [cwd, want] of [
    ['/w/ad_api/wt/fix-card', 'internal/card/skip.go'], // the sender's own place
    ['/w/ad_api/wt/fix-card/internal', 'card/skip.go'],
    ['/w/ad_api/main', 'internal/card/skip.go'], // another worktree of ad_api: its own copy
    ['/w/ad_api/main/cmd', '/w/ad_api/main/internal/card/skip.go'], // its own copy, not under cwd
    ['/w/pack/wt/fix-card', SKIP], // another repository: the sender's file, absolute
    ['/w/notes', SKIP], // a plain folder has no repository
    ['/tmp/ad_api', SKIP], // a symlinked spelling no root matches: absolute, still a real path
    ['', SKIP],
  ]) {
    assert.equal(refPath(mapPath(SKIP, cwd, ROOTS), cwd), want, cwd || '(no cwd)');
  }
  assert.equal(mapPath('/state/uploads/x.png', '/w/ad_api/main', ROOTS), '/state/uploads/x.png', 'a path in no root stays');
  assert.equal(mapPath('/w/ad_api/wt/fix-cardX/a.go', '/w/ad_api/main', ROOTS), '/w/ad_api/wt/fix-cardX/a.go', 'a root is matched on a directory boundary');
});

test('retargetDrops: each dropped @path the draft still holds is rewritten for the target; edited ones are left alone', () => {
  const odd = '/w/ad_api/wt/fix-card/a b/c*[?].go';
  const drops = [{ abs: SKIP, word: '@internal/card/skip.go' }, { abs: odd, word: '@"a b/c*[?].go"' }, { abs: '/w/ad_api/wt/fix-card/gone.go', word: '@gone.go' }];
  const draft = '看 @internal/card/skip.go 和 @"a b/c*[?].go"，@internal/card/skip.go 两边一致；@internal/card/skip.go.bak 不算';
  assert.equal(retargetDrops(draft, drops, '/w/pack/wt/fix-card', ROOTS),
    `看 @${SKIP} 和 @"${odd}"，@${SKIP} 两边一致；@internal/card/skip.go.bak 不算`);
  assert.equal(retargetDrops(draft, drops, '/w/ad_api/main', ROOTS), draft, 'another worktree of the same repository reads the same relative paths');
  assert.equal(retargetDrops(draft, [], '/w/pack/wt/fix-card', ROOTS), draft);
});

test('codeRefFor: a ⌘L reference names the target\'s copy or the absolute file', () => {
  const snap = { path: SKIP, mode: 'selection', startLine: 40, endLine: 60, dirty: false };
  assert.equal(codeRefFor(snap, '/w/ad_api/wt/fix-card', ROOTS), '@internal/card/skip.go#40-60');
  assert.equal(codeRefFor(snap, '/w/ad_api/main', ROOTS), '@internal/card/skip.go#40-60');
  assert.equal(codeRefFor(snap, '/w/pack/wt/fix-card', ROOTS), `@${SKIP}#40-60`);
  assert.equal(codeRefFor({ ...snap, dirty: true }, '/w/pack/wt/fix-card', ROOTS, '/s/uploads/skip.go'), `@${SKIP}#40-60（未保存快照：@/s/uploads/skip.go#40-60）`);
  // A CLI that cannot open the file (Codex) gets the code too (merge of FT136-01 with the composer's needsCodeText).
  assert.match(codeRefFor(snap, '/w/pack/wt/fix-card', ROOTS, undefined, 'return skip'), /^@\S+#40-60[\s\S]*return skip/);
});

test('refForms: what one target will read for each reference, for the 按各自目录换算 hover', () => {
  const refs = { drops: [{ abs: SKIP, word: '@internal/card/skip.go' }], code: { path: SKIP, startLine: 40, endLine: 60 } };
  assert.deepEqual(refForms(refs, '/w/ad_api/main', ROOTS), ['@internal/card/skip.go', '@internal/card/skip.go#40-60']);
  assert.deepEqual(refForms(refs, '/w/pack/wt/fix-card', ROOTS), [`@${SKIP}`, `@${SKIP}#40-60`]);
  assert.deepEqual(refForms({ drops: [], code: null }, '/w/pack', ROOTS), []);
});

// FT137-04: a sentence sent again and again becomes a 「存为常用话术」 suggestion.
test('messageSuggestions: ≥2 Agents, ≥5 sends in 7 days, ≤500 characters, not saved yet', () => {
  const DAY = 86400e3, now = Date.parse('2026-11-06T12:00:00Z');
  const hist = new Map();
  const send = (runs, text, daysAgo) => recordSent(hist, runs, { text, at: now - daysAgo * DAY });
  const often = '先跑相关单测，贴出结果再下结论';
  for (const d of [1, 2, 3]) send(['a'], often, d);
  for (const d of [1, 2]) send(['b'], often, d);
  for (const d of [1, 2, 3, 4, 5, 6]) send(['a'], 'only one Agent', d); // one Agent only
  for (const d of [1, 2]) send(['a', 'b'], 'four times', d); // 4 sends
  for (const d of [1, 2, 3]) send(['a', 'b'], 'old', d + 6); // 2 of 6 in the window
  send(['a', 'b'], '按 P7 自检 *[?]', 1); send(['a', 'b'], '按 P7 自检 *[?]', 2); send(['c'], '按 P7 自检 *[?]', 1);
  for (const d of [1, 2, 3]) send(['a', 'b'], 'x'.repeat(501), d);
  for (const d of [1, 2, 3]) send(['a', 'b'], '已经存过', d);
  const got = messageSuggestions(hist, { now, existing: [{ kind: 'message', text: ' 已经存过 ' }, { kind: 'shell', command: often }] });
  assert.deepEqual(got.map((s) => [s.text, s.count, s.agents]), [['按 P7 自检 *[?]', 5, 3], [often, 5, 2]]);
  assert.deepEqual(messageSuggestions(new Map(), { now }), []);
  // A text sent more than HISTORY_TIMES times keeps only its latest times.
  for (let i = 0; i < HISTORY_TIMES + 4; i++) send(['z'], 'many', 0);
  assert.equal(hist.get('z').at(-1).times.length, HISTORY_TIMES);
});

test('messageDraft: the form opens with the text as sent and a one-line name of at most 20 code points', () => {
  const text = '一二三四五六七八九十\n一二三四五六七八😀😀尾';
  assert.deepEqual(messageDraft(text), { kind: 'message', name: '一二三四五六七八九十 一二三四五六七八…', text, target: 'current', cwd: { kind: 'project' } });
  assert.equal(messageDraft('一二三四五六七八九十一二三四五六七八😀😀尾').name, '一二三四五六七八九十一二三四五六七八😀…', 'an emoji at the cut is kept whole');
  assert.equal(messageDraft('短句').name, '短句');
});
