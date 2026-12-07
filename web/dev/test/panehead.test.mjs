// node --test web/dev/test/ - terminal pane header de-duplication and hiding.
import test from 'node:test';
import assert from 'node:assert/strict';
import { paneHeadState, permissionMark, paneStateChip, paneCloseVisible } from '../../js/panehead-model.js';

const base = { paneCount: 2, rich: false, name: 'bash', label: 'bash', dir: '~/svc-api', prevDir: null };

test('a split pane repeats neither the tab label nor the previous directory', () => {
  const first = paneHeadState(base);
  assert.deepEqual(first, { hideName: true, hideDir: false, headless: false });
  // Even when de-duplication would remove both name and directory, a split pane
  // keeps a real header and brings the pane name back for the compact head.
  const next = paneHeadState({ ...base, prevDir: '~/svc-api' });
  assert.deepEqual(next, { hideName: false, hideDir: true, headless: false });
});

test('a split tab never goes headless; a lone pane still can', () => {
  // No information at all after de-duplication: the split header survives.
  assert.deepEqual(paneHeadState({ paneCount: 2, name: 'zsh', label: 'zsh' }),
    { hideName: false, hideDir: false, headless: false });
  // The same pane alone in its tab stays headless.
  assert.equal(paneHeadState({ paneCount: 1, name: 'zsh', label: 'zsh' }).headless, true);
});

test('any remaining information keeps the header', () => {
  for (const extra of [{ dir: '~/svc-web' }, { status: true }, { tag: true }, { remote: true }, { usage: true }, { check: true }, { change: true }, { members: true }, { gitOp: true }, { badge: true }]) {
    const state = paneHeadState({ ...base, prevDir: '~/svc-api', ...extra });
    assert.equal(state.headless, false, JSON.stringify(extra));
  }
});

test('a different program name or directory is not de-duplicated', () => {
  assert.equal(paneHeadState({ ...base, name: 'claude' }).hideName, false);
  assert.equal(paneHeadState({ ...base, dir: '~/svc-web', prevDir: '~/svc-api' }).hideDir, false);
});

test('a lone rich pane keeps its header; a lone plain shell hides it', () => {
  assert.equal(paneHeadState({ ...base, paneCount: 1 }).headless, true);
  assert.equal(paneHeadState({ ...base, paneCount: 1, rich: true }).headless, false);
  assert.equal(paneHeadState({ ...base, paneCount: 1, rich: true, status: false }).hideName, false);
  // FT30-01: a lone shell whose repository is mid-rebase shows its badge.
  assert.equal(paneHeadState({ ...base, paneCount: 1, gitOp: true }).headless, false);
  // A lone plain shell with an active or collapsed browser/Mac badge keeps its header visible.
  assert.equal(paneHeadState({ ...base, paneCount: 1, badge: true }).headless, false);
  assert.equal(paneHeadState({ paneCount: 1, badge: true }).headless, false);
});

// FT160-01: during a broadcast a split plain shell keeps its header for the 参与/排除 switch.
test('a broadcast switch in the header is information', () => {
  // A split pane keeps its compact header even without the broadcast switch.
  assert.equal(paneHeadState({ paneCount: 2, name: 'zsh', label: 'zsh' }).headless, false);
  assert.equal(paneHeadState({ paneCount: 2, name: 'zsh', label: 'zsh', bcast: true }).headless, false);
});

// The pane close ✕: only inside a split tab, never for a lone pane (the tab
// strip closes it) and never inside the floating terminal window.
test('the close ✕ shows only for two or more panes and never in the floating window', () => {
  assert.equal(paneCloseVisible({ paneCount: 1 }), false);
  assert.equal(paneCloseVisible({ paneCount: 2 }), true);
  assert.equal(paneCloseVisible({ paneCount: 3 }), true);
  assert.equal(paneCloseVisible({ paneCount: 2, floating: true }), false);
  assert.equal(paneCloseVisible({ paneCount: 1, floating: true }), false);
  assert.equal(paneCloseVisible(), false);
});

// FT4-04: only a launch without full permission is marked, with its arguments.
test('a pane head marks 需确认 and 只读, never full permission', () => {
  assert.equal(permissionMark({ permission: 'full', permissionArgs: ['--dangerously-skip-permissions'] }), null);
  assert.equal(permissionMark({}), null);
  assert.equal(permissionMark(null), null);
  const edits = permissionMark({ permission: 'edits', permissionArgs: ['--permission-mode', 'acceptEdits'] });
  assert.equal(edits.text, '需确认');
  assert.match(edits.title, /启动参数：--permission-mode acceptEdits/);
  const ro = permissionMark({ permission: 'readonly', permissionArgs: ['--sandbox', 'read-only'] });
  assert.deepEqual([ro.level, ro.text], ['readonly', '只读']);
  assert.ok(!permissionMark({ permission: 'readonly' }).title.includes('启动参数'));
  // BG56-01/02: a limited launch lists what it allows; a picked level says so.
  const lim = permissionMark({ permission: 'limited', permissionArgs: ['--permission-mode', 'dontAsk'], permissionAllowed: ['Edit', 'Bash(git:*)'] });
  assert.equal(lim.text, '受限');
  assert.match(lim.title, /放行：Edit、Bash\(git:\*\)/);
  assert.match(permissionMark({ permission: 'readonly', permissionArgs: ['--sandbox', 'read-only'], permissionFrom: 'launch' }).title, /启动时选的权限档/);
});

// WOW-06: the header chip says why the Agent needs the user, and only then.
test('the pane state chip names an error, a question or an unexpected end', () => {
  const at = new Date().toISOString();
  const cases = [
    [{ state: 'error', stateText: '上游出错', stateStartedAt: at, error: '529 overloaded' }, true, { kind: 'error', text: '上游出错', title: '上游出错：529 overloaded' }],
    [{ state: 'error', stateText: '模型不可用', failNote: '模型不可用：x-1', error: 'raw' }, true, { kind: 'error', text: '模型不可用', title: '模型不可用：x-1' }],
    [{ state: 'waiting', stateText: '等你回答', ask: { text: '继续吗？' } }, true, { kind: 'waiting', text: '等你回答', title: '等你回答：继续吗？' }],
    [{ state: 'waiting' }, true, { kind: 'waiting', text: '等你回答', title: '等你回答' }],
    [{ state: 'working', stateText: '运行中' }, true, null],
    [{ state: 'done', stateStartedAt: at }, true, null],
    [{ state: 'error', endReason: 'exit', exitCode: 3 }, false, { kind: 'ended', text: '退出码 3', title: 'Agent 自己退出（退出码 3）' }],
    [{ state: 'working', endReason: 'oom' }, false, { kind: 'ended', text: '内存不足', title: '内存不足，被系统结束（信号 9）' }],
    [{ state: 'error', endReason: 'exit', exitCode: 0 }, false, null],
    [{ state: 'done', endReason: 'user_close' }, false, null],
    [{ state: 'waiting' }, false, null],
    [null, true, null],
  ];
  for (const [card, alive, want] of cases) assert.deepEqual(paneStateChip(card, alive), want, JSON.stringify([card, alive]));
});
