import test from 'node:test';
import assert from 'node:assert/strict';
import { skillSelection, skillQuery, skillRootLabel, skillFilePath, runnableFiles, skillVersion, skillHex } from '../../js/skills-model.js';
import { fileURL } from '../../js/images-model.js';
import { SELF_HOST, setPageHost } from '../../js/host-client.js';
import { sanitizeUi } from '../../js/layout-model.js';

test('skill selection names one scope, CLI and workspace directory', () => {
  assert.deepEqual(skillSelection('builtin', 'claude', 'ws', '/repo', 'wrapper'), { scope: 'builtin', cli: '' });
  assert.deepEqual(skillSelection('global', 'codex', 'ws', '/repo', 'wrapper'), { scope: 'global', cli: 'codex', profile: 'wrapper' });
  assert.deepEqual(skillSelection('workspace', 'claude', 'ws', '/repo', 'wrapper'), { scope: 'workspace', cli: 'claude', ws: 'ws', root: '/repo' });
  assert.equal(new URLSearchParams(skillQuery(skillSelection('global', 'agents'))).has('ws'), false);
});

test('skill target display shows the real write root and a differing selected path', () => {
  const real = '/data/u/.claude/skills', chosen = '/home/u/.claude/skills';
  assert.equal(skillRootLabel({ root: real, requestedRoot: chosen }), `${real}（选择路径：${chosen}）`);
  assert.equal(skillRootLabel({ root: real, requestedRoot: real }), real);
  assert.equal(skillRootLabel({ root: real }), real);
});

test('review file URLs bind the reviewed snapshot and host instead of accepting an arbitrary disk path', () => {
  const hostID = '00000000-0000-0000-0000-000000000011';
  setPageHost(hostID);
  try {
    const skill = { review: 'abc123', file: 'scripts/run & 1.py' };
    const u = new URL(fileURL({ ws: 'ws', path: '/secret', hostID, skill }, 'download'), 'http://localhost');
    assert.equal(u.pathname, '/api/skills/reviews/abc123');
    assert.equal(u.searchParams.get('file'), 'scripts/run & 1.py');
    assert.equal(u.searchParams.has('path'), false);
    const local = new URL(skillFilePath({ target: { scope: 'workspace', cli: 'codex', root: '/chosen repo', ws: 'one' }, name: 'demo', file: 'SKILL.md' }), 'http://localhost');
    assert.equal(local.pathname, '/api/skills/show'); assert.equal(local.searchParams.get('root'), '/chosen repo');
    assert.equal(local.searchParams.get('name'), 'demo'); assert.equal(local.searchParams.get('file'), 'SKILL.md');
  } finally { setPageHost(SELF_HOST); }
});

test('executable preview includes every flagged script, binary and hook and preserves inspection reasons', () => {
  const files = [{ path: 'SKILL.md' }, { path: 'run.py', runnable: true, reason: '脚本' }, { path: 'bin/tool', runnable: true, binary: true }, { path: 'hooks/hooks.json', runnable: true }];
  assert.deepEqual(runnableFiles({ files }).map((f) => f.path), ['run.py', 'bin/tool', 'hooks/hooks.json']);
  assert.equal(runnableFiles({ files })[0].reason, '脚本');
  assert.deepEqual(runnableFiles(), []);
  assert.match(skillVersion({ version: 'sha256:1234567890', commit: 'abcdef0123456789' }), /^git abcdef012345/);
});

test('binary previews show bytes as bounded hex data', () => {
  assert.equal(skillHex(Uint8Array.of(0, 127, 255)), '00000000  00 7f ff');
  const hex = skillHex(new Uint8Array(5000));
  assert.equal(hex.split('\n').length, 256); assert.match(hex.split('\n').at(-1), /^00000ff0/);
});

test('normal pane persistence keeps review identity and selection without storing skill contents', () => {
  const skill = { review: '1234', file: 'scripts/run.py' };
  const leaf = { k: 'file', id: 'ws@/skills-preview/1234/scripts/run.py', ws: 'ws', path: '/skills-preview/1234/scripts/run.py', skill };
  const ui = sanitizeUi({ contexts: { root: { tabs: [{ id: 'tab', tree: leaf }] } } });
  assert.deepEqual(ui.contexts.root.tabs[0].tree.skill, skill);
  assert.equal(JSON.stringify(ui).includes('content'), false);
});
