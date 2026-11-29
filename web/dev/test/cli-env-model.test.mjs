// node --test web/dev/test/ — 设置 › Agent › 「CLI 设置里的环境变量」 (web/js/cli-env-model.js).
import test from 'node:test';
import assert from 'node:assert/strict';
import { hasFindings, introText, keysText, lossText, fixNoteText, manualText, unreadText, omittedText } from '../../js/cli-env-model.js';

const user = { path: '/home/u/.claude/settings.json', tool: 'claude', scope: 'user', keys: ['PATH', 'TMPDIR'], fixable: true,
  pathLoss: { tools: ['go', 'gofmt'], missing: ['/usr/local/go/bin'] } };
const codex = { ...user, path: '/home/u/.codex/config.toml', tool: 'codex', keys: ['PATH'] };

test('findings exist only for a file with env values or an unusable file', () => {
  assert.equal(hasFindings(null), false);
  assert.equal(hasFindings({ files: [], checked: 3 }), false);
  assert.equal(hasFindings({ files: [user] }), true);
  assert.equal(hasFindings({ files: [], unread: [{ path: 'p', reason: 'r' }] }), true);
});

test('the lines name the keys, the lost tools and the missing directories — no values', () => {
  assert.match(keysText(user), /^PATH、TMPDIR 写成了 \$变量 或 ~/);
  assert.equal(lossText(user), 'PATH 被整体替换：登录 shell 的 PATH 里 /usr/local/go/bin 不在其中，go、gofmt 在 Claude 的 Bash 里找不到');
  assert.equal(lossText({ ...user, pathLoss: { tools: [], missing: [] } }), '');
  assert.equal(lossText({ keys: ['HOME'] }), '');
});

test('each CLI is named for what it does: Claude Code env, Codex shell_environment_policy.set', () => {
  assert.match(keysText(codex), /^PATH 写成了 \$变量 或 ~，Codex 不会展开，按字面值设置命令的环境变量$/);
  assert.match(keysText(user), /Claude Code 不会展开，按字面值设置进程环境$/);
  assert.equal(lossText(codex), 'PATH 被整体替换：登录 shell 的 PATH 里 /usr/local/go/bin 不在其中，go、gofmt 在 Codex 的命令里找不到');
  assert.match(fixNoteText({ tool: 'codex' }), /^只改 shell_environment_policy\.set\.PATH 这一个字符串.*备份为 config\.toml\.bak/);
  assert.match(fixNoteText({ tool: 'claude' }), /^只改 env\.PATH 这一个字符串.*备份为 settings\.json\.bak/);
  // A host older than Codex support sends no tool: its files are Claude Code's.
  const { tool, ...old } = user;
  assert.match(keysText(old), /Claude Code 不会展开/);
  assert.match(fixNoteText({}), /^只改 env\.PATH/);
});

test('the lead line names the CLIs that have findings, once each', () => {
  assert.match(introText({ files: [user] }), /^这台主机上 Claude Code 的设置文件里/);
  assert.match(introText({ files: [user, { ...user, scope: 'project' }, codex] }), /^这台主机上 Claude Code、Codex 的设置文件里/);
  assert.match(introText({ files: [], unread: [{ path: '/p/config.toml', tool: 'codex', reason: 'r' }] }), /^这台主机上 Codex 的设置文件里/);
});

test('only a fixable user file gets the preview button; others say why not', () => {
  assert.equal(manualText(user), '');
  assert.match(manualText({ scope: 'project', fixable: false }), /项目里的设置不自动改/);
  assert.match(manualText({ scope: 'user', fixable: false, whyNot: '引用了登录 shell 里没有的变量 NOPE，请手动改' }), /不能自动修复：引用了登录 shell 里没有的变量 NOPE/);
  assert.match(manualText({ scope: 'user', fixable: false }), /手动改成绝对路径/);
});

test('unreadable files and the omitted count are spelled out', () => {
  assert.equal(unreadText({ path: '/p/settings.json', reason: '不是有效的 JSON 对象，Claude Code 会整个忽略它' }), '/p/settings.json：不是有效的 JSON 对象，Claude Code 会整个忽略它');
  assert.equal(omittedText({ omitted: 3 }), '另有 3 个项目文件有同类问题，未逐个列出');
  assert.equal(omittedText({}), '');
});
