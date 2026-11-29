// 会话信息 · 工具与权限 / 规则文件 text rules (FT68-02, FT77-01).
import test from 'node:test';
import assert from 'node:assert/strict';
import { toolState, permissionText, ruleLine, ruleMark, readText, inWorkspace, codexRulesPrompt } from '../../js/agent-kit-model.js';

test('tool states: connected, registered but not connected, off now and off at launch only', () => {
  const t = (state, settingOn) => toolState({ name: 'argo_phone', state, settingOn });
  assert.equal(`${t('connected').label} ${t('connected').text}`, '手机 已连上');
  assert.deepEqual([t('registered').text, t('registered').off], ['未连上', false]);
  assert.deepEqual([t('off').text + t('off').extra, t('off').settingOn], ['未注册（设置里关闭）', false]);
  assert.deepEqual([t('off', true).extra, t('off', true).settingOn], ['（设置已开启，新启动的 Agent 才有）', true]);
  assert.equal(toolState({ name: 'argo_ui', state: 'connected' }).label, '界面'); // FT169-01
});

test('permission source text', () => {
  assert.equal(permissionText({ source: 'argo' }).text, 'Argo 默认（完全自主）');
  assert.equal(permissionText({ source: 'profile_low', args: '--permission-mode default' }).text, 'profile 自带（default）');
  assert.equal(permissionText({ source: 'profile_low', args: '-c sandbox_mode=read-only' }).text, 'profile 自带（-c sandbox_mode=read-only）');
  assert.match(permissionText({ source: 'profile_full', args: '--dangerously-skip-permissions' }).title, /--dangerously-skip-permissions/);
  assert.equal(permissionText({ source: 'picked', level: 'readonly' }).text, '启动时选的（只读）'); // FT8-03
  assert.equal(permissionText(undefined), null);
});

test('rule rows: kind · size · read time, and the stale marks', () => {
  const now = new Date(2026, 10, 6, 15, 0);
  const at = (d, h, m) => new Date(2026, 10, d, h, m).toISOString();
  assert.equal(ruleLine({ kind: 'Project', bytes: 7900, read: at(6, 9, 5) }, now), '项目 · 7.7 KB · 读入于 09:05');
  assert.equal(ruleLine({ kind: 'AutoMem', bytes: 0, read: at(5, 23, 59) }, now), '记忆 · 读入于 昨天 23:59');
  assert.equal(readText('0001-01-01T00:00:00Z', now), '');
  assert.equal(ruleMark({ changed: true }).text, '磁盘上已更新，Agent 用的是旧版');
  assert.equal(ruleMark({ missing: true }).text, '磁盘上已删除');
  assert.equal(ruleMark({}), null);
});

test('BG140-01: only paths under a workspace root open in the editor', () => {
  const roots = [{ path: '/w/proj' }, { path: '/w/lib/' }];
  assert.deepEqual(['/w/proj/CLAUDE.md', '/w/proj', '/w/lib/a/AGENTS.md', '/w/proj2/CLAUDE.md', '/home/u/.claude/CLAUDE.md', '/w/CLAUDE.md'].map((p) => inWorkspace(roots, p)),
    [true, true, true, false, false, false]);
  assert.equal(inWorkspace(undefined, '/w/proj/CLAUDE.md'), false);
});

test('FT77-03: the first message names every CLAUDE.md Codex would not read', () => {
  assert.equal(codexRulesPrompt(['/w/a/CLAUDE.md', '/w/a/sub/.claude/CLAUDE.md']),
    '这个仓库的规则写在 /w/a/CLAUDE.md、/w/a/sub/.claude/CLAUDE.md（CLAUDE.md，Codex 不会自动读）。先读这些文件，在这个会话里照着做。');
});
