// node --test web/dev/test/  — checkpoints-model.js (docs/api.md v1.31):
// the restore confirmation's index/HEAD warnings, the automatic checkpoint's
// Agent line and the 「告诉 Agent」 message.
import test from 'node:test';
import assert from 'node:assert/strict';
import { originText, sizeText, driftLines, agentMessage, stagedRefs, pruneSummary, idTime, deltaText, restoreLabel, userNote, costText, groupByDir, restorePaths, skippedDirsText, timeText, autoHintRun, untrackedText, confirmedFiles, unconfirmedReason } from '../../js/checkpoints-model.js';

const repo = (over) => ({ name: 'api', rewrite: [], delete: [], staged: [], ...over });

test('driftLines: no drift, no lines', () => {
  assert.deepEqual(driftLines({ repos: [repo()] }), []);
});

test('driftLines: HEAD ahead names the commits and the reset --soft escape hatch', () => {
  const [d] = driftLines({ repos: [repo({ head: { from: 'aaaaaaaa1111', to: 'bbbbbbbb2222', fromBranch: 'refs/heads/main', toBranch: 'refs/heads/main', branchChanged: false, ahead: 2 } })] });
  assert.equal(d.repo, 'api');
  assert.equal(d.lines.length, 1);
  assert.match(d.lines[0], /前进了 2 个提交（aaaaaaaa → bbbbbbbb）/);
  assert.match(d.lines[0], /恢复不撤销这些提交/);
  assert.match(d.lines[0], /git reset --soft aaaaaaaa/);
});

test('driftLines: branch switch and a non-forward move', () => {
  const [d] = driftLines({ repos: [repo({ head: { from: 'a1', to: 'b2', fromBranch: 'refs/heads/main', toBranch: 'HEAD', branchChanged: true, ahead: -1 } })] });
  assert.match(d.lines[0], /分支已从 main 换成 （分离 HEAD）/);
  assert.match(d.lines[1], /不是单纯前进/);
  assert.doesNotMatch(d.lines.join(''), /reset --soft/);
});

test('driftLines: carried staged entries say the next commit takes them', () => {
  const staged = [{ rel: 'a.txt', carried: true }, { rel: 'b.txt', carried: true }, { rel: 'c.txt', carried: true }, { rel: 'd.txt', carried: true }, { rel: 'e.txt', carried: false }];
  const [d] = driftLines({ repos: [repo({ staged })] });
  assert.match(d.lines[0], /暂存区有 4 个文件与检查点时不同：a\.txt、b\.txt、c\.txt 等 4 个/);
  assert.match(d.lines[0], /下一次提交会带上这些改动/);
  assert.match(d.lines[1], /另有 1 个文件.*与当前 HEAD 一致：e\.txt/);
});

test('driftLines: an unrecorded index is said plainly', () => {
  const [d] = driftLines({ repos: [repo({ indexUnknown: true })] });
  assert.match(d.lines[0], /没有记录暂存区/);
});

test('originText: only automatic records with a run', () => {
  assert.equal(originText({ trigger: 'manual' }), '');
  assert.equal(originText({ run: 'r1' }), 'Agent');
  assert.equal(originText({ run: 'r1', agent: '修 bug', turn: 3, prompt: '把登录改好' }), 'Agent「修 bug」 第 3 轮：把登录改好');
});

test('sizeText', () => {
  assert.equal(sizeText(0), '0 B');
  assert.equal(sizeText(1536), '1.5 KB');
  assert.equal(sizeText(5 * 1024 * 1024), '5.0 MB');
  assert.equal(sizeText(300 * 1024 * 1024), '300 MB');
});

test('agentMessage: lists rewritten, deleted and unstaged paths and asks to re-read', () => {
  const msg = agentMessage({ rewritten: [{ path: '/r/a.txt' }], deleted: [{ path: '/r/new.txt' }], unstaged: [{ path: '/r/a.txt' }] }, '2026/11/5 21:00:00 · 改造前');
  assert.match(msg, /恢复到检查点「2026\/11\/5 21:00:00 · 改造前」/);
  assert.match(msg, /改写（1）：\n- \/r\/a\.txt/);
  assert.match(msg, /删除（1）：\n- \/r\/new\.txt/);
  assert.match(msg, /暂存区已重置（1）：\n- \/r\/a\.txt/);
  assert.match(msg, /请重新读取/);
});

test('agentMessage: at most 30 paths in total, the rest counted', () => {
  const many = (n, p) => Array.from({ length: n }, (_, i) => ({ path: `/r/${p}${i}` }));
  const msg = agentMessage({ rewritten: many(25, 'w'), deleted: many(10, 'd') }, 'x');
  const listed = msg.split('\n').filter((l) => /^- \/r\//.test(l));
  assert.equal(listed.length, 30);
  assert.match(msg, /删除（10）：/);
  assert.match(msg, /- …另有 5 个/);
});

test('deltaText: relative to the previous checkpoint, nothing for the first', () => {
  assert.equal(deltaText({}), '');
  assert.equal(deltaText({ delta: { added: 2, modified: 5, deleted: 1 } }), '相对上一个检查点 +2 ~5 -1');
  assert.equal(deltaText({ delta: { added: 0, modified: 0, deleted: 0 } }), '相对上一个检查点无文件变化');
});

test('idTime reads the id timestamp', () => {
  assert.equal(idTime('20261105T150405.000000000Z-ab12cd34').toISOString(), '2026-11-05T15:04:05.000Z');
  assert.equal(idTime('nope'), null);
});

test('restoreLabel: target note, else its time, else the id time; never the raw id', () => {
  const target = { id: '20261105T150405.000000000Z-ab12cd34', created: '2026-11-05T15:04:05Z', note: '改造前' };
  const pre = { trigger: 'restore', restoreOf: target.id, note: `恢复前：${target.id}` };
  assert.equal(restoreLabel(pre, [target]), '恢复「改造前」之前');
  assert.equal(restoreLabel(pre, [{ ...target, note: '' }]), `恢复「${timeText('2026-11-05T15:04:05Z')}」之前`);
  assert.equal(restoreLabel(pre, []), `恢复「${timeText(new Date(Date.UTC(2026, 10, 5, 15, 4, 5)))}」之前`);
  assert.doesNotMatch(restoreLabel(pre, []), /ab12cd34/);
  assert.equal(restoreLabel({ trigger: 'manual' }, []), '');
  assert.equal(userNote(pre), '');
  assert.equal(userNote({ ...pre, note: '我的备注' }), '我的备注');
});

test('costText shows only slow or large snapshots', () => {
  assert.equal(costText([{ millis: 200, addedBytes: 1000 }]).text, '');
  assert.match(costText([{ millis: 200, addedBytes: 1000 }]).title, /0\.2 秒/);
  assert.equal(costText([{ millis: 1500, addedBytes: 0 }, { millis: 100, addedBytes: 2 * 1024 * 1024 }]).text, '快照耗时 1.6 秒，新增对象约 2.0 MB');
});

test('groupByDir keeps order per parent directory', () => {
  const g = groupByDir([{ rel: 'a.txt' }, { rel: 'sub/b' }, { rel: 'sub/c' }, { rel: 'x/y/z' }]);
  assert.deepEqual(g.map((x) => [x.dir, x.files.length]), [['', 1], ['sub', 2], ['x/y', 1]]);
});

test('restorePaths: null for everything, the selection otherwise, staged-only paths with reset', () => {
  const plan = { repos: [{ rewrite: [{ path: '/r/a' }, { path: '/r/b' }], delete: [{ path: '/r/n' }], staged: [{ path: '/r/a' }, { path: '/r/s' }] }] };
  assert.equal(restorePaths(plan, new Set(['/r/a', '/r/b', '/r/n']), true), null);
  assert.deepEqual(restorePaths(plan, new Set(['/r/b']), false), ['/r/b']);
  assert.deepEqual(restorePaths(plan, new Set(['/r/b']), true), ['/r/b', '/r/s']);
  assert.deepEqual(restorePaths(plan, new Set(), false), []);
});

test('skippedDirsText names the left-out untracked directories', () => {
  assert.equal(skippedDirsText({ repos: [{ name: 'api' }] }), '');
  assert.match(skippedDirsText({ repos: [{ name: 'api', skippedDirs: [{ dir: 'data', bytes: 600 * 1024 * 1024, files: 3 }] }] }), /api\/data\/（600 MB，3 个文件）.*\.gitignore/);
});

test('stagedRefs: the confirmed staged list names each repository top level', () => {
  const plan = { repos: [{ path: '/r/api', staged: [{ rel: 'a*' }, { rel: 'b.txt' }] }, { path: '/r/web', staged: [] }, { path: '/r/x' }] };
  assert.deepEqual(stagedRefs(plan), [{ repo: '/r/api', rel: 'a*' }, { repo: '/r/api', rel: 'b.txt' }]);
  assert.deepEqual(stagedRefs({ repos: [] }), []);
  // A narrowed selection confirms only the staged entries inside it.
  const scoped = { repos: [{ path: '/r/api', staged: [{ rel: 'a.txt', path: '/r/api/a.txt' }, { rel: 'sub/b', path: '/r/api/sub/b' }, { rel: 'sub2/c', path: '/r/api/sub2/c' }] }] };
  assert.deepEqual(stagedRefs(scoped, ['/r/api/sub']), [{ repo: '/r/api', rel: 'sub/b' }]);
  assert.deepEqual(stagedRefs(scoped, null).length, 3);
});

test('pruneSummary: counts, space, and that pre-restore checkpoints stay', () => {
  const lines = pruneSummary({ remove: [{ trigger: 'manual' }, { trigger: 'auto' }, { trigger: 'auto' }], restoreKept: 2, otherRefs: 1, bytes: 3 * 1024 * 1024 });
  assert.match(lines[0], /将删除 3 个检查点（手动 1 个，自动 2 个），约可释放 3\.0 MB/);
  assert.match(lines[1], /另外删除 1 个对比或无记录的引用/);
  assert.match(lines[2], /2 个「恢复前」检查点不会删除/);
  assert.match(pruneSummary({ remove: [], restoreKept: 0 }).at(-1), /「恢复前」检查点不会被清理/);
  assert.match(pruneSummary({ remove: [], pinnedKept: 2 }).at(-1), /2 个固定的检查点不会删除/);
});

test('autoHintRun: only once, only with auto known off, no checkpoint and an editing Agent', () => {
  const agents = [{ run: 'r0', terminal: 't0' }, { run: 'r1', terminal: 't1', edited: true }, { run: 'r2', edited: true }];
  const base = { synced: true, auto: false, answered: false, checkpoints: 0, agents };
  assert.equal(autoHintRun(base), 'r1');
  for (const over of [{ synced: false }, { auto: true }, { answered: true }, { checkpoints: 2 }, { checkpoints: null }, { agents: [{ run: 'r2', edited: true }] }]) {
    assert.equal(autoHintRun({ ...base, ...over }), '', JSON.stringify(over));
  }
});

test('untrackedText', () => {
  assert.equal(untrackedText({}), '');
  assert.equal(untrackedText({ untrackedCount: 3 }), '收录的未跟踪文件 3 个');
});

test('confirmedFiles: only ticked files, with their repository and kind', () => {
  const plan = { repos: [{ path: '/r', rewrite: [{ path: '/r/a', rel: 'a' }, { path: '/r/b', rel: 'b' }], delete: [{ path: '/r/n*', rel: 'n*' }] }, { path: '/w', rewrite: [], delete: [] }] };
  assert.deepEqual(confirmedFiles(plan, new Set(['/r/a', '/r/n*'])), [{ repo: '/r', rel: 'a', kind: 'rewrite' }, { repo: '/r', rel: 'n*', kind: 'delete' }]);
  assert.deepEqual(confirmedFiles(plan, new Set()), []);
  assert.match(unconfirmedReason({ kind: 'delete' }), /没有删除/);
  assert.match(unconfirmedReason({ kind: 'rewrite' }), /没有改写/);
});
