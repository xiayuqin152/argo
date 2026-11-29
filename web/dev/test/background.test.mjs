import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { backgroundProfiles, backgroundState, withBackground } from '../../js/background-model.js';
import { buildTree, rootKey } from '../../js/contexts.js';

test('sidebar stream, picker, attach and workspace transitions with in-memory adapters', () => {
  execFileSync(process.execPath, ['--experimental-vm-modules', fileURLToPath(new URL('../check-background-ui.mjs', import.meta.url))], { timeout: 10000, stdio: 'pipe' });
});

test('background CLI choices include only available, visible Claude-family profiles', () => {
  const list = [
    { name: 'Claude Code', engine: 'claude', available: true },
    { name: 'Gemini CC', engine: 'claude', available: true },
    { name: 'Codex', engine: 'codex', available: true },
    { name: 'Gemini CLI', engine: 'other', available: true },
    { name: 'Hidden CC', engine: 'claude', available: true, hidden: true },
    { name: 'Missing CC', engine: 'claude', available: false },
  ];
  assert.deepEqual(backgroundProfiles(list).map((p) => p.name), ['Claude Code', 'Gemini CC']);
  assert.deepEqual(backgroundProfiles([]), []);
});

test('Claude background lifecycle and legacy process status stay distinct', () => {
  for (const [state, expected] of Object.entries({ working: 'working', blocked: 'waiting', done: 'done', failed: 'error', stopped: 'interrupted' })) {
    assert.equal(backgroundState({ state, status: 'busy' }), expected);
  }
  for (const [status, expected] of Object.entries({ busy: 'working', waiting: 'waiting', idle: 'idle' })) {
    assert.equal(backgroundState({ status }), expected);
  }
  assert.equal(backgroundState({ state: 'future', status: 'busy' }), 'unknown');
  assert.equal(backgroundState({}), 'unknown');
});

test('cwd groups jobs by deepest context, including task children and workspace files', () => {
  const container = '/work', main = '/work/repos/a/main', wt = '/work/repos/a/worktrees/feature';
  const ws = { roots: [
    { path: container, name: '工作区文件', kind: 'folder' },
    { path: main, name: 'a', kind: 'main' },
    { path: wt, name: 'a feature', kind: 'worktree', worktree: 'feature' },
  ], tasks: [{ name: 'feature', roots: [wt] }] };
  const managed = new Map([[rootKey(main), [{ run: 'loom-run', state: 'working' }]]]);
  const snapshot = { profile: 'Gemini CC', sessions: [
    { id: 'a1', sessionId: 'native-a', cwd: main + '/src', name: '修复登录', state: 'blocked' },
    { id: 'a2', cwd: wt, name: '测试改动', state: 'working' },
    { id: 'a3', cwd: container + '/memory', state: 'working' },
    { id: 'a4', cwd: '/work-other', state: 'working' },
    { id: 'a2', cwd: wt, name: 'duplicate', state: 'working' },
  ] };
  const merged = withBackground(managed, ws, snapshot);
  assert.equal(managed.get(rootKey(main)).length, 1, 'managed list is untouched');
  assert.equal(merged.size, 3);
  const [lead, job] = merged.get(rootKey(main));
  assert.equal(lead.run, 'loom-run');
  assert.equal(job.title, '修复登录');
  assert.equal(job.profile, 'Gemini CC');
  assert.equal(job.background.id, 'a1', 'attach uses job handle');
  assert.notEqual(job.run, 'native-a', 'native session is not an Argo run');
  assert.equal(merged.get(rootKey(wt)).length, 1);
  assert.equal(merged.get(rootKey(container))[0].title, '后台会话 a3');
  const tree = buildTree(ws, { agents: merged, focus: new Set(ws.roots.map((r) => r.path)) });
  assert.equal(tree.main[0].need, true);
  assert.equal(tree.tasks[0].children[0].agents[0].background.id, 'a2');
  assert.equal(tree.main.find((x) => x.path === container).agents[0].background.id, 'a3');
});

test('plain folder jobs remain visible and active jobs bring repos out of the folded list', () => {
  const ws = { roots: Array.from({ length: 10 }, (_, i) => ({ path: '/repo/' + i, name: 'repo ' + i, kind: i === 9 ? 'folder' : 'repo' })) };
  const snapshot = { profile: 'Claude Code', sessions: [{ id: 'job', cwd: '/repo/9/src', state: 'working' }] };
  const tree = buildTree(ws, { agents: withBackground(new Map(), ws, snapshot), focus: new Set(ws.roots.map((r) => r.path)) });
  assert.equal(tree.main.length, 1);
  assert.equal(tree.main[0].path, '/repo/9');
  assert.equal(tree.more.length, 9);
  assert.equal(tree.main[0].agents[0].title, '后台会话 job');
});

test('disconnect keeps known jobs with unknown state; a successful empty push removes them', () => {
  const ws = { roots: [{ path: '/repo', name: 'repo' }] };
  const managed = new Map([[rootKey('/repo'), [{ run: 'managed', state: 'waiting' }]]]);
  const snapshot = { profile: 'Claude Code', sessions: [{ id: 'abc', cwd: '/repo', state: 'working' }] };
  const disconnected = withBackground(managed, ws, snapshot, { unknown: true });
  assert.deepEqual(disconnected.get(rootKey('/repo')).map((a) => a.state), ['waiting', 'unknown']);
  assert.equal(snapshot.sessions[0].state, 'working');
  assert.deepEqual(withBackground(managed, ws, { profile: 'Claude Code', sessions: [] }), managed);
  assert.deepEqual(withBackground(managed, ws, null), managed);
});
