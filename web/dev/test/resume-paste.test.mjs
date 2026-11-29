// FT89-02: recognising a pasted resume command, and the line it gets.
import test from 'node:test';
import assert from 'node:assert/strict';
import { parseResumePaste, resumeOffer, resumeProfile, canHandOff } from '../../js/resume-paste-model.js';

const C = '2cb0342d-7aee-4d06-83fb-498b67687da2';
const X = '01a1867a-84e4-74c1-9fd7-44d10942cbc6';

test('resume commands as users paste them', () => {
  const cases = [
    // Shapes copied from this host's real transcripts (Claude 2.1.289, Codex 0.163).
    [`接着这个继续做 Resume this session with:\nclaude --resume ${C}`, 'claude', C, '接着这个继续做'],
    [`To continue this session, run:\n  codex resume ${X}\nOr run codex resume and select Continue prior Orca work. 读这个 接着做`, 'codex', X, '读这个 接着做'],
    [`claude --resume ${C}接着这个继续看`, 'claude', C, '接着这个继续看'],
    [`看看这个吧 esume this session with:\nclaude --resume ${C} 接着做`, 'claude', C, '看看这个吧\n接着做'],
    [`claude -r ${C}`, 'claude', C, ''],
    [`claude --resume=${C.toUpperCase()}`, 'claude', C, ''],
    [`先看 claude --resume ${C}，再说一遍 claude --resume ${C}`, 'claude', C, '先看 ，再说一遍'],
  ];
  for (const [text, engine, id, rest] of cases) assert.deepEqual(parseResumePaste(text), { engine, id, rest }, text);
});

test('no guess without exactly one session id after a resume command', () => {
  for (const text of [
    'resume', '继续', 'claude --resume', 'codex resume', `会话 ${C}`,
    `xclaude --resume ${C}`, `claude --resume ${C}ab`, `codex fork ${X}`,
    `claude --resume ${C} codex resume ${X}`,
    `claude -r ${C} claude -r ${C.replace('2cb', '3cb')}`,
  ]) assert.equal(parseResumePaste(text), null, text);
});

test('the line above the composer', () => {
  const now = new Date('2026-11-06T12:00:00');
  const session = { engine: 'codex', id: X, title: '登录排查', updated: '2026-11-06T09:30:00', cwd: '/work/repos/api/src' };
  assert.equal(resumeOffer({ fresh: false, found: true, session }, now), null);
  assert.equal(resumeOffer(null, now), null);
  assert.deepEqual(resumeOffer({ fresh: true, found: false }, now), { missing: true, text: '这台主机上没有这个会话' });
  assert.deepEqual(resumeOffer({ fresh: true, found: true, session }, now),
    { text: '这是「登录排查」（Codex · 09:30 · …/api/src）的续接命令', refusal: '', terminal: '' });
  assert.deepEqual(resumeOffer({ fresh: true, found: true, session, refusal: '这个会话的工作目录不在当前工作区', terminal: 't1' }, now),
    { text: '这是「登录排查」（Codex · 09:30 · …/api/src）的续接命令', refusal: '这个会话的工作目录不在当前工作区', terminal: 't1' });
});

test('which CLI 在这里接着 starts', () => {
  const dscc = { engine: 'claude', profile: 'dscc' };
  // The CLI the session belongs to wins (cli_gaps origin), on either engine.
  assert.equal(resumeProfile({ engine: 'claude', profile: 'Claude Code' }, dscc), 'Claude Code');
  assert.equal(resumeProfile({ engine: 'codex', profile: 'codex' }, dscc), 'codex');
  // Undecided on this Agent's engine: this Agent's own CLI is the pick.
  assert.equal(resumeProfile({ engine: 'claude', profile: '' }, dscc), 'dscc');
  assert.equal(resumeProfile({ engine: 'claude', profileMissing: 'mycc' }, dscc), 'dscc');
  // Undecided on another engine: the user picks.
  assert.equal(resumeProfile({ engine: 'codex', profile: '' }, dscc), '');
});

test('交给这个 Agent 接手 only across CLIs, for a session of this workspace', () => {
  const claude = { engine: 'claude', profile: 'dscc' };
  assert.equal(canHandOff({ engine: 'codex', context: 'root:/w' }, claude), true);
  assert.equal(canHandOff({ engine: 'claude', context: 'root:/w' }, claude), false); // same CLI: resume
  assert.equal(canHandOff({ engine: 'codex', context: '' }, claude), false); // another workspace
  assert.equal(canHandOff(null, claude), false);
});
